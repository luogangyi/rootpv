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
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"

	"gitcode.com/openFuyao/rootpv/internal/rootfsstate"
)

const BaseMetadataFormatV1 = "flat-overlay-lowerdirs-v1"

var errRecoveredLeaseReleased = errors.New("recovered lease is already released")

const (
	LeaseMetadataFormatV1   = "flat-overlay-lease-v1"
	LeasePhaseAcquired      = "acquired"
	LeasePhaseMounted       = "mounted"
	LeasePhaseCreating      = "creating"
	LeasePhaseCreated       = "created"
	LeasePhaseReleased      = "released"
	AttemptStatusPending    = "pending"
	AttemptStatusRegistered = "registered"
	AttemptStatusRevoked    = "revoked"

	// releasedLeaseHistoryLimit 限制进程内释放幂等记录的数量，避免长期运行的
	// rootfsd 因每个随机租约 ID 都永久保留而持续占用内存。
	releasedLeaseHistoryLimit = 1024
)

type BaseMetadata struct {
	FormatVersion   string `json:"formatVersion"`
	Snapshotter     string `json:"snapshotter"`
	RootfsChainID   string `json:"rootfsChainID"`
	BaseImagePolicy string `json:"baseImagePolicy"`
}

type LeaseAcquireRequest struct {
	Wrapper         rootfsstate.ProcessIdentity
	RootPath        string
	ContainerID     string
	Namespace       string
	PodName         string
	PodUID          string
	ContainerName   string
	Snapshotter     string
	RootfsChainID   string
	BaseImagePolicy string
}

type Lease struct {
	LeaseID  string
	RootPath string
}

type LeaseMetadata struct {
	FormatVersion     string    `json:"formatVersion"`
	LeaseID           string    `json:"leaseID"`
	ContainerID       string    `json:"containerID"`
	Namespace         string    `json:"namespace,omitempty"`
	PodName           string    `json:"podName,omitempty"`
	PodUID            string    `json:"podUID,omitempty"`
	ContainerName     string    `json:"containerName,omitempty"`
	NodeName          string    `json:"nodeName,omitempty"`
	Phase             string    `json:"phase"`
	RuntimeStatePath  string    `json:"runtimeStatePath,omitempty"`
	AttemptStatus     string    `json:"attemptStatus,omitempty"`
	AttemptToken      string    `json:"attemptToken,omitempty"`
	WrapperPID        int       `json:"wrapperPID,omitempty"`
	WrapperStartTime  uint64    `json:"wrapperStartTime,omitempty"`
	DelegatePID       int       `json:"delegatePID,omitempty"`
	DelegateStartTime uint64    `json:"delegateStartTime,omitempty"`
	AcquiredAt        time.Time `json:"acquiredAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

type heldLease struct {
	file     *os.File
	rootPath string
	metadata LeaseMetadata
}

type releasedLeaseRecord struct {
	leaseID  string
	sequence uint64
}

type LeaseManager struct {
	nodeName       string
	now            func() time.Time
	processAlive   func(rootfsstate.ProcessIdentity) (bool, error)
	cleanupRecords *LeaseCleanupStore
	writeLease     func(string, LeaseMetadata) error

	// runtimeRoot 由 Reconcile 注入，用于定位 runtime state 以判定 lease.json 是否
	// 属于“取租约后、运行态落盘前退出”留下的孤立租约。它单独用读写锁保护，避免
	// 与 m.mu 形成锁顺序依赖。
	runtimeRootMu sync.RWMutex
	runtimeRoot   string

	mu              sync.Mutex
	held            map[string]*heldLease
	released        map[string]uint64
	releasedOrder   []releasedLeaseRecord
	releaseSequence uint64
	// admissionBlocked 在无法确认某个持久写层的所有权时阻断所有新租约。
	// 恢复阶段仍可重取已有租约（Recover），只有新增写者会被拒绝。
	admissionBlocked bool
	admissionReason  string
	// unpersistedEvidence 保存尚未成功落盘的阻断证据。标记因磁盘故障写入失败时，
	// 内存闸门不能作为唯一保障：后续协调必须据此重试持久化，不能因为坏文件与
	// 标记都不存在就自动放开准入。
	unpersistedEvidence *recoveryIncompleteMarker
}

// NewLeaseManager 管理进程内持有的 flock 及其磁盘元数据；flock 是同一持久写层的单写者约束。
func NewLeaseManager(nodeName string, now func() time.Time) *LeaseManager {
	if now == nil {
		now = time.Now
	}
	return &LeaseManager{
		nodeName:   nodeName,
		writeLease: writeLeaseMetadata,
		now:        now,
		held:       map[string]*heldLease{},
		released:   map[string]uint64{},
	}
}

// setRuntimeRoot 记录 runtime state 的根目录，供孤立租约回收时定位运行态证据。
// 生产路径由 Reconcile 在开始服务前注入；未注入时回收保持 fail-closed。
func (m *LeaseManager) setRuntimeRoot(root string) {
	m.runtimeRootMu.Lock()
	defer m.runtimeRootMu.Unlock()
	m.runtimeRoot = root
}

func (m *LeaseManager) runtimeRootPath() string {
	m.runtimeRootMu.RLock()
	defer m.runtimeRootMu.RUnlock()
	return m.runtimeRoot
}

// BlockAdmission 在持久写层所有权确认前拒绝所有新租约。reason 会被写入
// 返回给调用方的错误，便于定位需要人工处理的损坏状态。
func (m *LeaseManager) BlockAdmission(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.admissionBlocked = true
	m.admissionReason = reason
}

// AllowAdmission 在人工确认写层不再被使用后恢复新租约。
func (m *LeaseManager) AllowAdmission() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.admissionBlocked = false
	m.admissionReason = ""
}

// blockAdmissionWithUnpersistedEvidence 阻断新租约，并保留尚未成功落盘的
// 阻断证据，供后续协调重试持久化。
func (m *LeaseManager) blockAdmissionWithUnpersistedEvidence(marker recoveryIncompleteMarker, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.admissionBlocked = true
	m.admissionReason = reason
	pending := marker
	m.unpersistedEvidence = &pending
}

// unpersistedAdmissionEvidence 返回仍未成功落盘的阻断证据。
func (m *LeaseManager) unpersistedAdmissionEvidence() (recoveryIncompleteMarker, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unpersistedEvidence == nil {
		return recoveryIncompleteMarker{}, false
	}
	return *m.unpersistedEvidence, true
}

// markAdmissionEvidencePersisted 在标记成功落盘后清除待落盘证据；准入仍保持
// 阻断，直到人工删除标记确认写层无人使用。
func (m *LeaseManager) markAdmissionEvidencePersisted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unpersistedEvidence = nil
}

func (m *LeaseManager) admissionErr() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.admissionBlocked {
		return nil
	}
	reason := m.admissionReason
	if reason == "" {
		reason = "unknown"
	}
	return fmt.Errorf("recovery_incomplete: %s", reason)
}

// Acquire 创建并持有 upperdir 的非阻塞独占 flock，同时原子写入可恢复的 lease 元数据。
// 恢复期存在无法确认所有权的损坏状态时，此处会在触碰写层前直接拒绝新租约。
func (m *LeaseManager) Acquire(ctx context.Context, req LeaseAcquireRequest) (lease Lease, returnErr error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	if err := m.admissionErr(); err != nil {
		return Lease{}, err
	}
	if req.RootPath == "" || req.ContainerID == "" {
		return Lease{}, fmt.Errorf("lease request requires root path and container ID")
	}
	for _, name := range []string{"upper", "work", "meta"} {
		if err := os.MkdirAll(filepath.Join(req.RootPath, name), 0o755); err != nil {
			return Lease{}, fmt.Errorf("create rootfs %s directory: %w", name, err)
		}
	}
	lockPath := filepath.Join(req.RootPath, "meta", "lease.lock")
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return Lease{}, fmt.Errorf("open lease lock: %w", err)
	}
	// 成功加入 held 后，文件描述符的关闭责任转移给 Release；其他路径由此 defer 关闭。
	defer func() {
		if file == nil {
			return
		}
		if err := file.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close lease lock: %w", err))
		}
	}()
	if err := m.lockRootfs(file, req.RootPath); err != nil {
		return Lease{}, err
	}
	locked := true
	defer func() {
		if locked {
			if err := unix.Flock(int(file.Fd()), unix.LOCK_UN); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("unlock rootfs lease: %w", err))
			}
		}
	}()
	// base.json 将持久写层绑定到确定的镜像 chain ID，阻止跨镜像错误复用。
	// 在触碰 base/work 之前先确认磁盘上没有未释放的活动租约：这是重启后仍可
	// 依赖的持久证据，避免恢复标记落盘失败时新租约覆盖原写层。回收前核对旧租约的
	// 清理记录或初始化状态。
	record, err := m.ensureNoConflictingLease(ctx, req.RootPath)
	if err != nil {
		return Lease{}, err
	}
	if err := ensureBaseMetadata(req.RootPath, req.Snapshotter, req.RootfsChainID, req.BaseImagePolicy); err != nil {
		return Lease{}, err
	}
	// Only discard the previous mount evidence after proving its lease reusable.
	if err := os.Remove(rootfsstate.MountIntentPath(filepath.Join(req.RootPath, "meta"))); err != nil && !os.IsNotExist(err) {
		return Lease{}, fmt.Errorf("reset rootfs mount intent: %w", err)
	}
	if err := cleanDir(filepath.Join(req.RootPath, "work")); err != nil {
		return Lease{}, fmt.Errorf("clean persistent workdir: %w", err)
	}
	leaseID, err := randomID()
	if err != nil {
		return Lease{}, fmt.Errorf("generate lease ID: %w", err)
	}
	now := m.now().UTC()
	metadata := LeaseMetadata{
		WrapperPID:       req.Wrapper.PID,
		WrapperStartTime: req.Wrapper.StartTime,
		FormatVersion:    LeaseMetadataFormatV1,
		LeaseID:          leaseID,
		ContainerID:      req.ContainerID,
		Namespace:        req.Namespace,
		PodName:          req.PodName,
		PodUID:           req.PodUID,
		ContainerName:    req.ContainerName,
		NodeName:         m.nodeName,
		Phase:            LeasePhaseAcquired,
		AcquiredAt:       now,
		UpdatedAt:        now,
	}
	// 周期 Reconcile 与 create 并发运行，可能在入口检查之后才置位准入阻断。
	// 在真正写入新的 lease.json 前持锁再校验一次，避免阻断生效后仍落下新租约。
	//
	// 取舍说明：这里在持有全局 m.mu 期间完成 writeJSONAtomic（磁盘写入与 fsync）。
	// 这是有意为之——把“复检 admissionBlocked”和“落盘 lease.json、登记 held”
	// 放在同一临界区，才能关闭二者之间的 TOCTOU 窗口（否则阻断可能在复检通过、
	// 落盘之前插入，让已被阻断的写层仍被覆盖）。代价是写盘期间串行化、牺牲部分
	// 吞吐；该路径只在容器创建时触发，频率低，故以吞吐换 TOCTOU 安全。
	m.mu.Lock()
	if m.admissionBlocked {
		reason := m.admissionReason
		if reason == "" {
			reason = "unknown"
		}
		m.mu.Unlock()
		return Lease{}, fmt.Errorf("recovery_incomplete: %s", reason)
	}
	writeErr := m.writeLease(req.RootPath, metadata)
	if writeErr == nil {
		m.held[leaseID] = &heldLease{file: file, rootPath: req.RootPath, metadata: metadata}
		m.forgetReleasedLocked(leaseID)
	}
	m.mu.Unlock()
	if writeErr != nil {
		return Lease{}, fmt.Errorf("write lease metadata: %w", writeErr)
	}
	locked = false
	file = nil
	if record != nil {
		m.cleanupRecords.consume(*record)
	}
	return Lease{LeaseID: leaseID, RootPath: req.RootPath}, nil
}

// Recover 在守护进程重启后重新取得 lease.lock，并核验 state 与磁盘元数据的一致性。
// 返回 released=true 表示租约已完成释放，只需要由协调器删除残留 runtime state。
func (m *LeaseManager) Recover(ctx context.Context, state rootfsstate.State) (bool, error) {
	if err := validateRecoveryState(ctx, state); err != nil {
		return false, err
	}
	if m.isHeld(state.LeaseID) {
		return false, nil
	}
	lock, err := acquireRecoveryLock(state)
	if err != nil {
		return false, err
	}
	metadata, err := loadRecoveryMetadata(state)
	if err != nil {
		if errors.Is(err, errRecoveredLeaseReleased) {
			return true, finishRecovery(lock, nil)
		}
		return false, finishRecovery(lock, err)
	}
	return false, finishRecovery(lock, m.recordRecoveredLease(state, metadata, lock))
}

func finishRecovery(lock *recoveryLock, result error) error {
	if releaseErr := lock.release(); releaseErr != nil {
		return errors.Join(result, releaseErr)
	}
	return result
}

type recoveryLock struct {
	file   *os.File
	locked bool
}

func validateRecoveryState(ctx context.Context, state rootfsstate.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if state.LeaseID == "" || state.MetaDir == "" || state.ContainerID == "" {
		return fmt.Errorf("lease recovery state is incomplete")
	}
	return nil
}

func (m *LeaseManager) isHeld(leaseID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.held[leaseID] != nil
}

func (m *LeaseManager) isReleased(leaseID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, released := m.released[leaseID]
	return released
}

func acquireRecoveryLock(state rootfsstate.State) (*recoveryLock, error) {
	file, err := os.OpenFile(filepath.Join(state.MetaDir, "lease.lock"), os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open recovered lease lock: %w", err)
	}
	fileClosed := false
	defer func() {
		if fileClosed {
			return
		}
		if err := file.Close(); err != nil {
			return
		}
	}()
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		closeErr := file.Close()
		fileClosed = true
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, errors.Join(fmt.Errorf("persistent_upper_in_use: recover lease %q: %w", state.LeaseID, err), closeErr)
		}
		return nil, errors.Join(fmt.Errorf("recover rootfs flock: %w", err), closeErr)
	}
	fileClosed = true
	return &recoveryLock{file: file, locked: true}, nil
}

func (l *recoveryLock) release() error {
	if l.file == nil {
		return nil
	}
	var releaseErr error
	if l.locked {
		if err := unix.Flock(int(l.file.Fd()), unix.LOCK_UN); err != nil {
			releaseErr = errors.Join(releaseErr, err)
		}
	}
	if err := l.file.Close(); err != nil {
		releaseErr = errors.Join(releaseErr, err)
	}
	l.file = nil
	l.locked = false
	return releaseErr
}

func writeLeaseMetadata(rootPath string, metadata LeaseMetadata) error {
	return writeJSONAtomic(filepath.Join(rootPath, "meta", "lease.json"), metadata)
}

// readLeaseMetadataFile 读取并反序列化指定路径的 lease.json，供恢复与冲突检查共用，
// 避免多处重复实现读取与解码逻辑而逐渐分叉。仅负责读取与解码，语义判断由调用方完成。
func readLeaseMetadataFile(path string) (LeaseMetadata, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return LeaseMetadata{}, err
	}
	var metadata LeaseMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		// 保留“解码失败”语义，便于调用方在读取成功但内容损坏时区分诊断。
		return LeaseMetadata{}, fmt.Errorf("decode lease metadata: %w", err)
	}
	return metadata, nil
}

func loadRecoveryMetadata(state rootfsstate.State) (LeaseMetadata, error) {
	metadata, err := readLeaseMetadataFile(filepath.Join(state.MetaDir, "lease.json"))
	if err != nil {
		return LeaseMetadata{}, fmt.Errorf("read recovered lease metadata: %w", err)
	}
	if metadata.FormatVersion != LeaseMetadataFormatV1 || metadata.LeaseID != state.LeaseID || metadata.ContainerID != state.ContainerID {
		return LeaseMetadata{}, fmt.Errorf("recovered lease metadata mismatch")
	}
	if metadata.Phase == LeasePhaseReleased {
		return LeaseMetadata{}, fmt.Errorf("%w: %q", errRecoveredLeaseReleased, state.LeaseID)
	}
	return metadata, nil
}

func (m *LeaseManager) recordRecoveredLease(state rootfsstate.State, metadata LeaseMetadata, lock *recoveryLock) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.held[state.LeaseID] != nil {
		return fmt.Errorf("lease %q is already recovered", state.LeaseID)
	}
	m.held[state.LeaseID] = &heldLease{file: lock.file, rootPath: filepath.Dir(state.MetaDir), metadata: metadata}
	m.forgetReleasedLocked(state.LeaseID)
	lock.file = nil
	lock.locked = false
	return nil
}

// MarkMounted 记录 Overlay 已挂载，后续创建只能从该阶段开始。
func (m *LeaseManager) MarkMounted(ctx context.Context, leaseID, runtimeStatePath string) error {
	return m.update(ctx, leaseID, func(lease *heldLease) error {
		if lease.metadata.Phase != LeasePhaseAcquired {
			return fmt.Errorf("lease_phase_invalid: expected acquired, got %q", lease.metadata.Phase)
		}
		if runtimeStatePath == "" {
			return fmt.Errorf("runtime state path is required")
		}
		lease.metadata.Phase = LeasePhaseMounted
		lease.metadata.RuntimeStatePath = runtimeStatePath
		return nil
	})
}

// BeginCreate 生成一次性 attempt token，并绑定 wrapper 的 PID/starttime 以防 PID 重用。
func (m *LeaseManager) BeginCreate(ctx context.Context, leaseID, containerID string, wrapper rootfsstate.ProcessIdentity) (string, error) {
	var token string
	err := m.update(ctx, leaseID, func(lease *heldLease) error {
		if lease.metadata.Phase != LeasePhaseMounted {
			return fmt.Errorf("lease_not_mounted: phase is %q", lease.metadata.Phase)
		}
		if containerID == "" || containerID != lease.metadata.ContainerID || !wrapper.Valid() {
			return fmt.Errorf("create attempt identity is invalid")
		}
		var err error
		token, err = randomID()
		if err != nil {
			return err
		}
		lease.metadata.Phase = LeasePhaseCreating
		lease.metadata.AttemptStatus = AttemptStatusPending
		lease.metadata.AttemptToken = token
		lease.metadata.WrapperPID = wrapper.PID
		lease.metadata.WrapperStartTime = wrapper.StartTime
		return nil
	})
	return token, err
}

// RegisterDelegate 仅接受当前 attempt 的首次登记；创建提交必须由已登记的 delegate 驱动。
func (m *LeaseManager) RegisterDelegate(ctx context.Context, leaseID, token string, delegate rootfsstate.ProcessIdentity) error {
	return m.update(ctx, leaseID, func(lease *heldLease) error {
		if lease.metadata.AttemptStatus == AttemptStatusRevoked {
			return fmt.Errorf("create_attempt_revoked")
		}
		if lease.metadata.Phase != LeasePhaseCreating || token == "" || token != lease.metadata.AttemptToken {
			return fmt.Errorf("create_attempt_token_invalid")
		}
		if lease.metadata.AttemptStatus != AttemptStatusPending || !delegate.Valid() {
			return fmt.Errorf("delegate registration is invalid")
		}
		lease.metadata.AttemptStatus = AttemptStatusRegistered
		lease.metadata.DelegatePID = delegate.PID
		lease.metadata.DelegateStartTime = delegate.StartTime
		return nil
	})
}

// CommitCreate 将已登记的创建尝试固化为 created，拒绝跳过身份登记的提交。
func (m *LeaseManager) CommitCreate(ctx context.Context, leaseID, token string) error {
	return m.update(ctx, leaseID, func(lease *heldLease) error {
		if lease.metadata.Phase != LeasePhaseCreating || lease.metadata.AttemptStatus != AttemptStatusRegistered || token == "" || token != lease.metadata.AttemptToken {
			return fmt.Errorf("create_attempt_token_invalid")
		}
		lease.metadata.Phase = LeasePhaseCreated
		return nil
	})
}

func (m *LeaseManager) RevokeCreate(ctx context.Context, leaseID, token string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lease := m.held[leaseID]
	if lease == nil {
		return fmt.Errorf("lease_not_found: %q", leaseID)
	}
	if lease.metadata.Phase != LeasePhaseCreating || token == "" || token != lease.metadata.AttemptToken {
		return fmt.Errorf("create_attempt_token_invalid")
	}
	// 清理可能在撤销状态已落盘后失败；重试时必须允许同一 token 再次撤销，
	// 才能继续清理并释放租约。其他状态仍保持 fail-closed。
	if lease.metadata.AttemptStatus == AttemptStatusRevoked {
		return nil
	}
	if lease.metadata.AttemptStatus != AttemptStatusPending {
		return fmt.Errorf("create_attempt_token_invalid")
	}
	before := lease.metadata
	lease.metadata.AttemptStatus = AttemptStatusRevoked
	lease.metadata.UpdatedAt = m.now().UTC()
	if err := m.writeLease(lease.rootPath, lease.metadata); err != nil {
		lease.metadata = before
		return fmt.Errorf("write lease metadata: %w", err)
	}
	return nil
}

// Release 先持久化 released 状态再解锁文件；重复释放保持幂等，便于 delete/recovery 重试。
func (m *LeaseManager) Release(ctx context.Context, leaseID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.released[leaseID]; ok {
		return true, nil
	}
	lease := m.held[leaseID]
	if lease == nil {
		return false, fmt.Errorf("lease_not_found: %q", leaseID)
	}
	before := lease.metadata
	lease.metadata.Phase = LeasePhaseReleased
	lease.metadata.UpdatedAt = m.now().UTC()
	if err := m.writeLease(lease.rootPath, lease.metadata); err != nil {
		lease.metadata = before
		return false, fmt.Errorf("write released lease metadata: %w", err)
	}
	// 即使显式解锁失败也必须关闭文件描述符。Close 会释放内核持有的 flock，
	// 并避免守护进程长期运行时泄漏 fd；两个错误一起返回以保留诊断信息。
	releaseErr := releaseLeaseFile(lease.file)
	delete(m.held, leaseID)
	m.rememberReleasedLocked(leaseID)
	if releaseErr != nil {
		return false, releaseErr
	}
	return true, nil
}

// dropCleanedLease closes the old fd only after cleanup evidence is durable
// outside the missing or read-only PVC mount.
func (m *LeaseManager) dropCleanedLease(leaseID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease := m.held[leaseID]
	if lease == nil {
		return nil
	}
	err := releaseLeaseFile(lease.file)
	delete(m.held, leaseID)
	m.rememberReleasedLocked(leaseID)
	return err
}

func releaseLeaseFile(file *os.File) error {
	return releaseLeaseResources(
		func() error { return unix.Flock(int(file.Fd()), unix.LOCK_UN) },
		file.Close,
	)
}

// releaseLeaseResources 无论解锁是否报错都执行关闭操作，保证 fd 的生命周期不被
// 前一个错误截断。拆出该函数也使异常分支可以在不依赖内核 flock 故障注入的情况下测试。
func releaseLeaseResources(unlock, closeFile func() error) error {
	var releaseErr error
	if err := unlock(); err != nil {
		releaseErr = errors.Join(releaseErr, fmt.Errorf("unlock rootfs lease: %w", err))
	}
	if err := closeFile(); err != nil {
		releaseErr = errors.Join(releaseErr, fmt.Errorf("close rootfs lease: %w", err))
	}
	return releaseErr
}

// rememberReleasedLocked 保存最近的释放结果以支持短期重复请求。队列项带序号，
// 因而租约 ID 极小概率重用时，旧队列项也不会误删新的幂等记录。
func (m *LeaseManager) rememberReleasedLocked(leaseID string) {
	if _, exists := m.released[leaseID]; exists {
		return
	}
	m.releaseSequence++
	record := releasedLeaseRecord{leaseID: leaseID, sequence: m.releaseSequence}
	m.released[leaseID] = record.sequence
	m.releasedOrder = append(m.releasedOrder, record)
	if len(m.releasedOrder) <= releasedLeaseHistoryLimit {
		return
	}
	expired := m.releasedOrder[0]
	m.releasedOrder = m.releasedOrder[1:]
	if m.released[expired.leaseID] == expired.sequence {
		delete(m.released, expired.leaseID)
	}
}

func (m *LeaseManager) forgetReleasedLocked(leaseID string) {
	delete(m.released, leaseID)
}

// update 在进程锁内完成状态转换，并以原子文件替换落盘；写失败时恢复内存中的旧状态。
func (m *LeaseManager) update(ctx context.Context, leaseID string, mutate func(*heldLease) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lease := m.held[leaseID]
	if lease == nil {
		return fmt.Errorf("lease_not_found: %q", leaseID)
	}
	before := lease.metadata
	if err := mutate(lease); err != nil {
		return err
	}
	lease.metadata.UpdatedAt = m.now().UTC()
	if err := m.writeLease(lease.rootPath, lease.metadata); err != nil {
		lease.metadata = before
		return fmt.Errorf("write lease metadata: %w", err)
	}
	return nil
}

func randomID() (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", data[:]), nil
}

// lockRootfs 为持久写层获取独占 flock。若锁已被本进程持有的旧 fd 占用，先尝试
// 回收“取租约后、运行态落盘前退出”留下的孤立租约，再重试一次；否则如实返回
// persistent_upper_in_use，保持原有单写者语义。
func (m *LeaseManager) lockRootfs(file *os.File, rootPath string) error {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return nil
	}
	if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
		return fmt.Errorf("acquire rootfs flock: %w", err)
	}
	reclaimed, reclaimErr := m.reclaimOrphanHeld(rootPath)
	if reclaimErr != nil {
		return errors.Join(fmt.Errorf("persistent_upper_in_use: %w", err), reclaimErr)
	}
	if !reclaimed {
		return fmt.Errorf("persistent_upper_in_use: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return fmt.Errorf("persistent_upper_in_use: %w", err)
		}
		return fmt.Errorf("acquire rootfs flock: %w", err)
	}
	return nil
}

// reclaimOrphanHeld 只回收已确认创建者退出、尚未开始挂载且没有运行态的 acquired 租约。
// 旧客户端未记录创建者身份时保持 fail-closed；不能仅凭目录缺失推断其已退出。
func (m *LeaseManager) reclaimOrphanHeld(rootPath string) (bool, error) {
	// 取舍说明：整个回收（含 writeJSONAtomic 与 releaseLeaseFile 关 fd）都在 m.mu
	// 下串行执行，是有意为之——回收需要读改写 m.held 并落盘 lease.json，必须与
	// Acquire 的登记/复检互斥，否则并发 create 可能观察到中间态而覆盖写层，形成
	// TOCTOU。代价是锁内发生磁盘 IO、牺牲部分吞吐；回收仅在 create 遇到疑似孤立
	// 租约时触发，频率低，故以吞吐换 TOCTOU 安全。
	m.mu.Lock()
	defer m.mu.Unlock()
	for leaseID, lease := range m.held {
		if lease.rootPath != rootPath || lease.metadata.Phase != LeasePhaseAcquired {
			continue
		}
		orphan, err := m.leaseUnreferenced(lease.rootPath, lease.metadata)
		if err != nil {
			return false, fmt.Errorf("inspect orphan lease %q: %w", leaseID, err)
		}
		if !orphan {
			continue
		}
		before := lease.metadata
		lease.metadata.Phase = LeasePhaseReleased
		lease.metadata.UpdatedAt = m.now().UTC()
		if err := m.writeLease(lease.rootPath, lease.metadata); err != nil {
			lease.metadata = before
			return false, fmt.Errorf("release orphan lease %q: %w", leaseID, err)
		}
		releaseErr := releaseLeaseFile(lease.file)
		delete(m.held, leaseID)
		m.rememberReleasedLocked(leaseID)
		if releaseErr != nil {
			return false, releaseErr
		}
		return true, nil
	}
	return false, nil
}

// leaseUnreferenced distinguishes interrupted initialization from lost runtime state.
// A dead recorded owner and absent mount intent prove the write layer was never
// used, even if Save left an empty directory or temporary file. Unknown owners,
// surviving state, mount intent and inspection errors all keep the lease blocked.
func (m *LeaseManager) leaseUnreferenced(rootPath string, metadata LeaseMetadata) (bool, error) {
	runtimeRoot := m.runtimeRootPath()
	owner := rootfsstate.ProcessIdentity{PID: metadata.WrapperPID, StartTime: metadata.WrapperStartTime}
	if runtimeRoot == "" || metadata.ContainerID == "" || metadata.LeaseID == "" || !owner.Valid() {
		// 无法确认运行态位置时保持 fail-closed。
		return false, nil
	}
	if metadata.NodeName == "" || metadata.NodeName != m.nodeName {
		return false, nil // Local /proc cannot prove that a creator on another node exited.
	}
	check := m.processAlive
	if check == nil {
		check = processIdentityAlive
	}
	if alive, err := check(owner); alive || err != nil {
		return false, err
	}
	// The durable intent survives removal of the entire runtime directory.
	return pathsAbsent(rootfsstate.MountIntentPath(filepath.Join(rootPath, "meta")),
		rootfsstate.Path(runtimeRoot, metadata.ContainerID))
}

func pathsAbsent(paths ...string) (bool, error) {
	for _, path := range paths {
		if _, err := os.Lstat(path); err == nil {
			return false, nil
		} else if !os.IsNotExist(err) {
			return false, fmt.Errorf("inspect recovery evidence %s: %w", path, err)
		}
	}
	return true, nil
}

// ensureNoConflictingLease 拒绝覆盖磁盘上尚未释放的活动租约。租约释放会先持久化
// released 状态再解锁，因此 lease.json 是重启后仍可靠的持久证据；它不依赖可能
// 因磁盘故障而未落盘的恢复标记。
//
// 初始化中断仅在创建者已退出、运行态与挂载意图均不存在时允许回收。
// 已完成运行态清理但未能在 PVC 标记 released 时，必须核对旧租约的清理记录。
func (m *LeaseManager) ensureNoConflictingLease(ctx context.Context, rootPath string) (*leaseCleanupRecord, error) {
	metaDir := filepath.Join(rootPath, "meta")
	metadata, err := readLeaseMetadataFile(filepath.Join(metaDir, "lease.json"))
	if os.IsNotExist(err) {
		absent, inspectErr := pathsAbsent(rootfsstate.MountIntentPath(metaDir))
		if inspectErr != nil || !absent {
			return nil, fmt.Errorf("persistent_upper_in_use: mount intent without lease metadata (inspection: %v)", inspectErr)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("persistent_upper_in_use: read existing lease metadata: %w", err)
	}
	var record *leaseCleanupRecord
	if m.cleanupRecords != nil && metadata.FormatVersion == LeaseMetadataFormatV1 {
		candidate := leaseCleanupRecord{
			LeaseID: metadata.LeaseID, ContainerID: metadata.ContainerID, NodeName: metadata.NodeName,
		}
		if candidate.valid() {
			record = &candidate
		}
	}
	if metadata.Phase == LeasePhaseReleased {
		return record, nil
	}
	if metadata.Phase == LeasePhaseAcquired {
		orphan, err := m.leaseUnreferenced(rootPath, metadata)
		if err != nil {
			return nil, fmt.Errorf("persistent_upper_in_use: %w", err)
		}
		if orphan {
			return record, nil
		}
	}
	if record != nil {
		found, err := m.cleanupRecords.Contains(ctx, *record)
		if err != nil {
			return nil, fmt.Errorf("persistent_upper_in_use: verify cleanup record: %w", err)
		}
		if found {
			return record, nil
		}
	}
	return nil, fmt.Errorf(
		"persistent_upper_in_use: previous lease %q for container %q is not released (phase %q)",
		metadata.LeaseID, metadata.ContainerID, metadata.Phase,
	)
}

func ensureBaseMetadata(rootPath, snapshotter, rootfsChainID, policy string) error {
	if policy != "Strict" {
		return fmt.Errorf("base_policy_unsupported: %q", policy)
	}
	if snapshotter == "" {
		return fmt.Errorf("base_metadata_invalid: snapshotter is required")
	}
	if _, err := digest.Parse(rootfsChainID); err != nil {
		return fmt.Errorf("base_metadata_invalid: rootfs chain ID %q: %w", rootfsChainID, err)
	}
	upperDir := filepath.Join(rootPath, "upper")
	metaDir := filepath.Join(rootPath, "meta")
	if err := os.MkdirAll(upperDir, 0o755); err != nil {
		return fmt.Errorf("create upperdir: %w", err)
	}
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return fmt.Errorf("create metadata dir: %w", err)
	}
	path := filepath.Join(metaDir, "base.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		entries, readErr := os.ReadDir(upperDir)
		if readErr != nil {
			return fmt.Errorf("read upperdir: %w", readErr)
		}
		if len(entries) != 0 {
			return fmt.Errorf("legacy_upper_without_metadata: upperdir contains %d entries", len(entries))
		}
		return writeJSONAtomic(path, BaseMetadata{
			FormatVersion:   BaseMetadataFormatV1,
			Snapshotter:     snapshotter,
			RootfsChainID:   rootfsChainID,
			BaseImagePolicy: policy,
		})
	}
	if err != nil {
		return fmt.Errorf("read base metadata: %w", err)
	}
	var base BaseMetadata
	if err := json.Unmarshal(data, &base); err != nil {
		return fmt.Errorf("base_metadata_invalid: %w", err)
	}
	if base.FormatVersion == "" || base.Snapshotter == "" || base.RootfsChainID == "" || base.BaseImagePolicy == "" {
		return fmt.Errorf("base_metadata_invalid: required field is empty")
	}
	if base.FormatVersion != BaseMetadataFormatV1 {
		return fmt.Errorf("base_metadata_version_unsupported: %q", base.FormatVersion)
	}
	if base.BaseImagePolicy != "Strict" {
		return fmt.Errorf("base_policy_unsupported: %q", base.BaseImagePolicy)
	}
	if base.Snapshotter != snapshotter || base.RootfsChainID != rootfsChainID {
		return fmt.Errorf("base_image_mismatch: stored snapshotter=%q chain=%q, requested snapshotter=%q chain=%q", base.Snapshotter, base.RootfsChainID, snapshotter, rootfsChainID)
	}
	return nil
}
