/*
 * Copyright (c) 2026 OpenFuyao Contributors.
 * RootPV is licensed under Mulan PSL v2.
 * You can use this software according to the terms and conditions of the Mulan PSL v2.
 * You may obtain a copy of Mulan PSL v2 at:
 * http://license.coscl.org.cn/MulanPSL2
 * THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
 * EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
 * MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
 * See the Mulan PSL v2 for more details.
 */

package rootfsd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/containerd"
	"github.com/containerd/errdefs"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/crio"
	"gitcode.com/openFuyao/rootpv/internal/rootfsstate"
	"gitcode.com/openFuyao/rootpv/internal/runtimeargs"
)

type ProcessChecker interface {
	Alive(rootfsstate.ProcessIdentity) bool
}

type RecoveryCleaner interface {
	Cleanup(context.Context, rootfsstate.State) error
}

// RuntimeStateChecker checks whether containerd still owns the task, including
// stopped tasks whose shim has yet to finish kill/delete and needs routing state.
type RuntimeStateChecker interface {
	Present(context.Context, rootfsstate.State) (bool, error)
}

type Reconciler struct {
	RuntimeRoot string
	Leases      *LeaseManager
	Processes   ProcessChecker
	Runtime     RuntimeStateChecker
	Cleaner     RecoveryCleaner
	removeAll   func(string) error
	// writeMarker 是标记落盘的注入点，便于测试磁盘故障（如 ENOSPC）下的行为。
	writeMarker func(string, recoveryIncompleteMarker) error
}

// RecoveryRetryError reports per-container work that remains on disk for a
// later reconciliation. The daemon can continue serving while it retries.
type RecoveryRetryError struct{ cause error }

func (e *RecoveryRetryError) Error() string { return e.cause.Error() }

// Unwrap exposes the individual causes for error inspection.
func (e *RecoveryRetryError) Unwrap() error { return e.cause }

type recoveryResult struct {
	recoveredStates map[string]struct{}
	releasedStates  map[string]struct{}
	missingLeases   map[string]struct{}
	err             error
	retryErr        error
}

// recoveredStateCleaner 汇集恢复清理所需的依赖和本轮恢复结果。
// 使用该结构避免在清理函数间传递过多参数。
type recoveredStateCleaner struct {
	reconciler Reconciler
	processes  ProcessChecker
	runtime    RuntimeStateChecker
	cleaner    RecoveryCleaner
	recovery   recoveryResult
}

func (r Reconciler) Reconcile(ctx context.Context) error {
	if r.RuntimeRoot == "" || r.Leases == nil {
		return fmt.Errorf("reconciler runtime root and lease manager are required")
	}
	states, corruptStates, err := scanRuntimeStates(r.RuntimeRoot)
	if err != nil {
		return err
	}
	// 损坏/版本不兼容的 state 无法证明其写层没有活动租约。此时先固化准入
	// 阻断，再继续恢复其余健康状态，避免守护进程既 CrashLoop 又放开新写者。
	r.enforceRecoveryAdmission(corruptStates)
	recovery := r.recoverStates(ctx, states)
	retryErr := errors.Join(recovery.retryErr, r.cleanupRecoveredStates(ctx, states, recovery))
	if err := errors.Join(recovery.err, r.cleanupCRIORouting(ctx)); err != nil {
		return errors.Join(err, retryErr)
	}
	if retryErr != nil {
		return &RecoveryRetryError{cause: retryErr}
	}
	return nil
}

const recoveryIncompleteMarkerName = ".recovery-incomplete"

type recoveryIncompleteMarker struct {
	FormatVersion string    `json:"formatVersion"`
	CorruptStates []string  `json:"corruptStates"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// enforceRecoveryAdmission 根据损坏状态与持久标记决定是否允许新租约：
//   - 检测到损坏状态：先阻断并保留待落盘证据，再尝试持久化标记；
//   - 无损坏状态但存在尚未落盘的阻断证据：重试持久化，失败则保持阻断；
//   - 无损坏状态但标记仍在：保持阻断，等待人工确认后删除标记；
//   - 既无损坏状态、无待落盘证据、也无标记：恢复正常准入。
//
// 标记必须持久化：仅在内存中阻断无法覆盖“下一轮坏文件被删”或进程重启后的场景。
// 落盘失败时也不能放开准入，必须保留证据并在后续协调中重试。
func (r Reconciler) enforceRecoveryAdmission(corruptStates []string) {
	markerPath := filepath.Join(r.RuntimeRoot, recoveryIncompleteMarkerName)
	if len(corruptStates) > 0 {
		reason := "unconfirmed write layer ownership for corrupt runtime state(s): " + strings.Join(corruptStates, ", ")
		marker := newRecoveryIncompleteMarker(corruptStates)
		// 先阻断并保留证据，再落盘；即便落盘失败也不会丢失阻断。
		r.Leases.blockAdmissionWithUnpersistedEvidence(marker, reason)
		if err := r.persistRecoveryMarker(markerPath, marker); err != nil {
			log.Printf(
				"rootfsd: cannot persist recovery-incomplete marker %s: %v; keeping new leases blocked and will retry",
				markerPath, err,
			)
			return
		}
		r.Leases.markAdmissionEvidencePersisted()
		log.Printf("rootfsd: block new leases until write layer ownership is confirmed: %s", reason)
		return
	}
	// 没有新检出的损坏状态，但上一轮标记可能仍未成功落盘：必须重试持久化，
	// 不能因为坏文件与标记都不存在就自动放开准入。
	if marker, pending := r.Leases.unpersistedAdmissionEvidence(); pending {
		if err := r.persistRecoveryMarker(markerPath, marker); err != nil {
			r.Leases.BlockAdmission("cannot persist recovery-incomplete marker: " + err.Error())
			log.Printf("rootfsd: cannot persist recovery-incomplete marker %s: %v; keeping new leases blocked", markerPath, err)
			return
		}
		r.Leases.markAdmissionEvidencePersisted()
		log.Printf("rootfsd: recovery-incomplete marker persisted on retry: %s", markerPath)
	}
	if _, err := os.Stat(markerPath); err == nil {
		r.Leases.BlockAdmission("recovery-incomplete marker present: " + markerPath)
		log.Printf("rootfsd: new leases blocked by %s; remove it only after confirming the write layer is unused", markerPath)
		return
	} else if !os.IsNotExist(err) {
		r.Leases.BlockAdmission("cannot inspect recovery-incomplete marker: " + err.Error())
		log.Printf("rootfsd: cannot inspect recovery marker %s: %v", markerPath, err)
		return
	}
	r.Leases.AllowAdmission()
}

func (r Reconciler) persistRecoveryMarker(path string, marker recoveryIncompleteMarker) error {
	if r.writeMarker != nil {
		return r.writeMarker(path, marker)
	}
	return writeRecoveryIncompleteMarker(path, marker)
}

func newRecoveryIncompleteMarker(corruptStates []string) recoveryIncompleteMarker {
	return recoveryIncompleteMarker{
		FormatVersion: "recovery-incomplete-v1",
		CorruptStates: corruptStates,
		UpdatedAt:     time.Now().UTC(),
	}
}

func writeRecoveryIncompleteMarker(path string, marker recoveryIncompleteMarker) error {
	return writeJSONAtomic(path, marker)
}

// recoverStates 尝试恢复每个状态的租约。单个状态损坏时保留错误并继续，
// 使已释放租约的残留 runtime state 仍可以在本轮清理。
func (r Reconciler) recoverStates(ctx context.Context, states []rootfsstate.State) recoveryResult {
	result := recoveryResult{
		recoveredStates: make(map[string]struct{}),
		releasedStates:  make(map[string]struct{}),
		missingLeases:   make(map[string]struct{}),
	}
	for _, state := range states {
		released, err := r.Leases.Recover(ctx, state)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// kubelet may have removed only the mount path. Clean the
				// runtime and retain release evidence outside that path.
				result.recoveredStates[state.ContainerID] = struct{}{}
				result.missingLeases[state.ContainerID] = struct{}{}
				continue
			}
			recoverErr := fmt.Errorf("recover lease for %s: %w", state.ContainerID, err)
			if recoverableStorageError(err) {
				result.retryErr = errors.Join(result.retryErr, recoverErr)
				continue
			}
			result.err = errors.Join(result.err, recoverErr)
			continue
		}
		result.recoveredStates[state.ContainerID] = struct{}{}
		if released {
			result.releasedStates[state.LeaseID] = struct{}{}
		}
	}
	return result
}

// Runtime state has already been loaded from the host. A transient error
// accessing this particular lease on its PVC can be retried in a later pass.
func recoverableStorageError(err error) bool {
	return errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.ESTALE) || errors.Is(err, syscall.ETIMEDOUT)
}

func (r Reconciler) cleanupRecoveredStates(
	ctx context.Context,
	states []rootfsstate.State,
	recovery recoveryResult,
) error {
	processes := r.Processes
	if processes == nil {
		processes = ProcProcessChecker{}
	}
	runtime := r.Runtime
	if runtime == nil {
		runtime = ContainerdRuntimeStateChecker{}
	}
	cleaner := r.Cleaner
	if cleaner == nil {
		cleaner = FailClosedRecoveryCleaner{}
	}
	var cleanupErr error
	stateCleaner := recoveredStateCleaner{
		reconciler: r,
		processes:  processes,
		runtime:    runtime,
		cleaner:    cleaner,
		recovery:   recovery,
	}
	for _, state := range states {
		if _, recovered := recovery.recoveredStates[state.ContainerID]; !recovered {
			continue
		}
		if err := stateCleaner.cleanup(ctx, state); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func (c recoveredStateCleaner) cleanup(ctx context.Context, state rootfsstate.State) error {
	// Release 已成功时，前一轮已经完成了外部资源清理；此处只重试删除
	// runtime state，避免再次撤销或清理已释放的租约。
	if _, released := c.recovery.releasedStates[state.LeaseID]; released {
		if err := c.reconciler.finishRecoveredState(ctx, state); err != nil {
			return fmt.Errorf("remove released runtime state for %s: %w", state.ContainerID, err)
		}
		return nil
	}
	retained, err := retainRecoveredState(ctx, state, c.processes, c.runtime)
	if err != nil {
		return fmt.Errorf("inspect recovered runtime state for %s: %w", state.ContainerID, err)
	}
	if retained {
		return nil
	}
	// The shim may have released the lease while the task lookup was in flight.
	// Its namespace can already be gone; only the stale state remains to remove.
	if c.reconciler.Leases.isReleased(state.LeaseID) {
		return c.reconciler.finishRecoveredState(ctx, state)
	}
	if state.Phase == rootfsstate.PhaseCreatingPending && state.AttemptStatus == rootfsstate.AttemptPending {
		if err := c.reconciler.Leases.RevokeCreate(ctx, state.LeaseID, state.AttemptToken); err != nil {
			return fmt.Errorf("revoke dead create attempt for %s: %w", state.ContainerID, err)
		}
	}
	if err := c.cleaner.Cleanup(ctx, state); err != nil {
		return fmt.Errorf("cleanup recovered state for %s: %w", state.ContainerID, err)
	}
	if err := c.releaseRecoveredLease(ctx, state); err != nil {
		return fmt.Errorf("release recovered lease for %s: %w", state.ContainerID, err)
	}
	if err := c.reconciler.finishRecoveredState(ctx, state); err != nil {
		return fmt.Errorf("remove recovered state for %s: %w", state.ContainerID, err)
	}
	return nil
}

func (c recoveredStateCleaner) releaseRecoveredLease(ctx context.Context, state rootfsstate.State) error {
	leases := c.reconciler.Leases
	if _, missing := c.recovery.missingLeases[state.ContainerID]; !missing {
		_, err := leases.Release(ctx, state.LeaseID)
		// A held lock can pin a read-only PVC mount and prevent kubelet from
		// removing its path. Use the same verified cleanup record before
		// closing the fd. Without a store, retain the lock and retry.
		readOnly := errors.Is(err, syscall.EROFS) && leases.cleanupRecords != nil
		if !errors.Is(err, os.ErrNotExist) && !readOnly {
			return err
		}
	}
	// The volume may still contain the old lease. Keep local state until the
	// cleanup proof has been stored.
	if leases.cleanupRecords == nil {
		return fmt.Errorf("lease path missing and no cleanup record store is configured")
	}
	present, err := c.runtime.Present(ctx, state)
	if err != nil {
		return fmt.Errorf("verify old runtime task is gone: %w", err)
	}
	if present {
		return fmt.Errorf("old runtime still owns task %s", state.ContainerID)
	}
	record := leaseCleanupRecord{LeaseID: state.LeaseID, ContainerID: state.ContainerID, NodeName: leases.nodeName}
	if err := leases.cleanupRecords.Record(ctx, record); err != nil {
		return fmt.Errorf("persist cleanup record: %w", err)
	}
	return leases.dropCleanedLease(state.LeaseID)
}

func (r Reconciler) removeRuntimeState(containerID string) error {
	removeAll := r.removeAll
	if removeAll == nil {
		removeAll = os.RemoveAll
	}
	return removeAll(filepath.Join(r.RuntimeRoot, containerID))
}

func retainRecoveredState(
	ctx context.Context,
	state rootfsstate.State,
	processes ProcessChecker,
	runtime RuntimeStateChecker,
) (bool, error) {
	// The delegate can exit before the wrapper commits create and hands the
	// task back to the shim. Absence from containerd is not an orphan yet.
	sameBoot := true
	if state.RuntimeProvider == crio.Provider {
		var err error
		sameBoot, err = sameCRIOBoot(state)
		if err != nil {
			return false, err
		}
	}
	if sameBoot && processes.Alive(state.Wrapper) {
		return true, nil
	}
	if state.FormatVersion == rootfsstate.FormatShimV1 {
		// Kata/virtiofs may still hold a write layer even after a task exits.
		// Only the shim Delete path releases it while either owner is alive.
		return sameBoot && processes.Alive(state.Shim), nil
	}
	// A containerd shim still owns create after the wrapper exits and before
	// its task is published. NotFound (or an older scanned phase) cannot prove
	// abandonment while this PID/start-time identity lives. CRI-O uses its own
	// runtime ownership check; its wrapper parent is not a containerd shim.
	if state.RuntimeProvider != crio.Provider && processes.Alive(state.Shim) {
		return true, nil
	}
	if state.FormatVersion == rootfsstate.FormatDelegationV1 && state.RootfsEnabled {
		return runtime.Present(ctx, state)
	}
	switch state.Phase {
	case rootfsstate.PhaseCreated:
		if state.RuntimeProvider == crio.Provider {
			return crioRuntimePresent(ctx, state)
		}
		return true, nil
	case rootfsstate.PhaseCreatingRegistered:
		return sameBoot && state.Delegate.Valid() && processes.Alive(state.Delegate), nil
	default:
		return false, nil
	}
}

// scanRuntimeStates 返回可恢复状态和被跳过的损坏状态路径。损坏状态虽然不能
// 阻断整轮恢复，但必须交给调用方固化准入阻断，否则其写层可能被新租约覆盖。
func scanRuntimeStates(runtimeRoot string) ([]rootfsstate.State, []string, error) {
	entries, err := os.ReadDir(runtimeRoot)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(runtimeRoot, 0o755); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	states := make([]rootfsstate.State, 0, len(entries))
	var corruptStates []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		state, err := rootfsstate.Load(runtimeRoot, entry.Name())
		// Normal delete can remove the file after ReadDir. Check the read itself,
		// rather than a preceding Stat that leaves a second disappearance window.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			// 单个 state 文件损坏或版本不兼容时不应中断整个节点的恢复与清理：
			// 否则 Reconcile 会直接返回错误，使 rootfsd 在启动阶段进入 CrashLoop，
			// 并连带跳过其余状态和 CRI-O 路由的清理，导致坏文件无法被移除。
			// 这里仅跳过解码/校验失败（内容损坏或版本不兼容）；读取、权限等底层
			// I/O 错误仍返回，避免掩盖运行时目录异常。坏文件留待人工或后续版本处理。
			// 用 rootfsstate.ErrCorruptState 区分损坏与 I/O 错误，避免依赖跨包错误文案。
			if !errors.Is(err, rootfsstate.ErrCorruptState) {
				return nil, nil, fmt.Errorf("load runtime state %s: %w", entry.Name(), err)
			}
			path := filepath.Join(runtimeRoot, entry.Name())
			log.Printf("rootfsd: skip corrupt runtime state %s: %v", path, err)
			corruptStates = append(corruptStates, path)
			continue
		}
		if state.FormatVersion == rootfsstate.FormatShimV1 || state.FormatVersion == rootfsstate.FormatFlatV1 || recoverableDelegationState(state) {
			states = append(states, state)
		}
	}
	return states, corruptStates, nil
}

// recoverableDelegationState 仅恢复实际创建了持久化根文件系统的委托状态。
// 沙箱和普通 runtime 的路由状态不持有 PVC 租约，不能参与 RootPV 的回收流程。
func recoverableDelegationState(state rootfsstate.State) bool {
	return state.FormatVersion == rootfsstate.FormatDelegationV1 && state.RootfsEnabled &&
		state.LeaseID != "" && state.MetaDir != "" && state.MergedDir != ""
}

// ContainerdRuntimeStateChecker uses task ownership, not process liveness.
// A stopped task still belongs to the shim until its Delete completes.
type ContainerdRuntimeStateChecker struct{}

// Present retains delegation evidence until containerd no longer has the task.
func (ContainerdRuntimeStateChecker) Present(ctx context.Context, state rootfsstate.State) (bool, error) {
	if state.RuntimeProvider == crio.Provider {
		return crioRuntimePresent(ctx, state)
	}
	namespace := state.RuntimeNamespace
	if namespace == "" {
		namespace = "k8s.io"
	}
	client, err := containerd.New("/run/containerd/containerd.sock", containerd.WithDefaultNamespace(namespace))
	if err != nil {
		return false, fmt.Errorf("connect containerd: %w", err)
	}
	defer client.Close()
	container, err := client.LoadContainer(ctx, state.ContainerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("load containerd container: %w", err)
	}
	_, err = container.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("load containerd task: %w", err)
	}
	return true, nil
}

type ProcProcessChecker struct{}

func (ProcProcessChecker) Alive(identity rootfsstate.ProcessIdentity) bool {
	alive, err := processIdentityAlive(identity)
	if err != nil {
		return false
	}
	return alive
}

// Orphan acquisition needs errors as well as liveness: unreadable process
// evidence must never be interpreted as proof that the creator has exited.
func processIdentityAlive(identity rootfsstate.ProcessIdentity) (bool, error) {
	if !identity.Valid() {
		return false, nil
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", identity.PID))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closeParen := strings.LastIndexByte(string(data), ')')
	if closeParen < 0 {
		return false, fmt.Errorf("invalid process stat for %d", identity.PID)
	}
	fields := strings.Fields(string(data[closeParen+1:]))
	if len(fields) <= 19 {
		return false, fmt.Errorf("incomplete process stat for %d", identity.PID)
	}
	startTime, err := strconv.ParseUint(fields[19], 10, 64)
	return err == nil && startTime == identity.StartTime, err
}

type FailClosedRecoveryCleaner struct{}

func (FailClosedRecoveryCleaner) Cleanup(_ context.Context, state rootfsstate.State) error {
	return fmt.Errorf("recovery_cleanup_required: phase=%s merged=%s", state.Phase, state.MergedDir)
}

type NamespaceRecoveryCleaner struct {
	ProcRoot string
	Nsenter  string
}

func (c NamespaceRecoveryCleaner) Cleanup(ctx context.Context, state rootfsstate.State) error {
	if state.RuntimeProvider == crio.Provider {
		same, err := sameCRIOBoot(state)
		if err != nil {
			return err
		}
		if same {
			if err := c.cleanupNamespace(ctx, state); err != nil {
				return err
			}
		}
		return crioStorage(state).Release(ctx, state.ContainerID)
	}
	return c.cleanupNamespace(ctx, state)
}

func (c NamespaceRecoveryCleaner) cleanupNamespace(ctx context.Context, state rootfsstate.State) error {
	if state.MountNamespace == 0 {
		return fmt.Errorf("mount_namespace_unknown: container=%s", state.ContainerID)
	}
	procRoot := c.ProcRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	holder, err := findMountNamespaceHolder(procRoot, state.MountNamespace)
	if err != nil {
		return err
	}
	if state.RuntimeType == config.RunscRuntimeType {
		// Without the original namespace, runtime root visibility cannot be proven.
		if holder == 0 {
			return fmt.Errorf("runsc recovery requires the original mount namespace; manual cleanup required")
		}
		if err := c.deleteRecoveredDelegate(ctx, state, holder); err != nil {
			return err
		}
		holder, err = findMountNamespaceHolder(procRoot, state.MountNamespace)
		if err != nil {
			return err
		}
	}
	if holder != 0 {
		if err := c.unmountRecoveredRoot(ctx, procRoot, state.MergedDir, holder); err != nil {
			return err
		}
	}
	// A propagated host mount can survive the original namespace or its
	// unmount. Do not report cleanup complete while it still holds the upper.
	present, err := processMountPresent(procRoot, 1, state.MergedDir)
	if err != nil {
		return fmt.Errorf("inspect recovered host mount: %w", err)
	}
	if present {
		return fmt.Errorf("recovered host mount still present: %q", state.MergedDir)
	}
	if holder == 0 || state.RuntimeType == config.RunscRuntimeType {
		return nil
	}
	return c.deleteRecoveredDelegate(ctx, state, holder)
}

func (c NamespaceRecoveryCleaner) unmountRecoveredRoot(ctx context.Context, procRoot, merged string, holder int) error {
	present, err := processMountPresent(procRoot, holder, merged)
	if err != nil || !present {
		return err
	}
	command := c.Nsenter
	if command == "" {
		command = "nsenter"
	}
	output, err := exec.CommandContext(ctx, command, "-t", strconv.Itoa(holder), "-m", "--", "umount", merged).CombinedOutput()
	if err != nil {
		return fmt.Errorf("normal unmount in recovered namespace: %w: %s", err, strings.TrimSpace(string(output)))
	}
	present, err = processMountPresent(procRoot, holder, merged)
	if err != nil {
		return err
	}
	if present {
		return fmt.Errorf("mount_still_present: %q", merged)
	}
	return nil
}

func (c NamespaceRecoveryCleaner) deleteRecoveredDelegate(ctx context.Context, state rootfsstate.State, holder int) error {
	if state.FormatVersion == rootfsstate.FormatShimV1 || !shouldDeleteRecoveredRuntime(state) {
		return nil
	}
	if state.DelegateBinary == "" {
		return fmt.Errorf("delegate binary is unavailable for recovered cleanup")
	}
	global := runtimeGlobalArgs(state.DelegateArgs)
	if state.RuntimeType == config.RunscRuntimeType {
		var err error
		var root string
		global, root, err = runtimeargs.RunscSavedGlobal(state.DelegateArgs, state.DeleteArgs)
		if err != nil {
			return err
		}
		if root == "" {
			return fmt.Errorf("runsc recovery requires saved absolute --root for %q; manual cleanup required", state.ContainerID)
		}
	}
	// The original task directory may already be gone. Keep runtime routing
	// flags (notably --root) and let recovery capture diagnostics on stderr.
	global, err := runtimeargs.WithoutLog(global)
	if err != nil {
		return err
	}
	args := []string{"-t", strconv.Itoa(holder), "-m", "--", state.DelegateBinary}
	args = append(args, global...)
	args = append(args, "delete", "--force", state.ContainerID)
	command := c.Nsenter
	if command == "" {
		command = "nsenter"
	}
	if output, err := exec.CommandContext(ctx, command, args...).CombinedOutput(); err != nil {
		message := strings.ToLower(string(output))
		if !strings.Contains(message, "does not exist") && !strings.Contains(message, "not found") {
			return fmt.Errorf("delete recovered runtime: %w: %s", err, strings.TrimSpace(string(output)))
		}
	}
	return nil
}

func shouldDeleteRecoveredRuntime(state rootfsstate.State) bool {
	return state.Phase == rootfsstate.PhaseCreatingRegistered ||
		state.Phase == rootfsstate.PhaseDeleting || recoverableDelegationState(state)
}

func findMountNamespaceHolder(procRoot string, inode uint64) (int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		info, err := os.Stat(filepath.Join(procRoot, entry.Name(), "ns", "mnt"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("inspect mount namespace for pid %d: %w", pid, err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok && stat.Ino == inode {
			return pid, nil
		}
	}
	return 0, nil
}

func processMountPresent(procRoot string, pid int, target string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "mountinfo"))
	if err != nil {
		return false, err
	}
	target = filepath.Clean(target)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mountPoint, err := decodeMountInfoPath(fields[4])
		if err != nil {
			return false, err
		}
		if filepath.Clean(mountPoint) == target {
			return true, nil
		}
	}
	return false, nil
}

func runtimeGlobalArgs(args []string) []string { return runtimeargs.Global(args) }
