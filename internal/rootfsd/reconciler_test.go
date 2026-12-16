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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfsstate"
)

func TestReconcilerReacquiresCreatedLeaseBeforeSuccess(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	old := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, old, rootPath, "container-id")
	writeRecoveryState(t, recoveryStateInput{runtimeRoot: runtimeRoot, lease: lease, rootPath: rootPath, phase: rootfsstate.PhaseCreated})
	abandonLease(t, old, lease.LeaseID)

	recovered := NewLeaseManager("node-1", nil)
	reconciler := Reconciler{RuntimeRoot: runtimeRoot, Leases: recovered, Processes: fakeProcessChecker{}, Cleaner: &fakeRecoveryCleaner{}}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	competitor := NewLeaseManager("node-1", nil)
	_, err := competitor.Acquire(context.Background(), recoveryAcquireRequest(rootPath, "other-container"))
	if err == nil || !containsError(err, "persistent_upper_in_use") {
		t.Fatalf("expected recovered flock to remain held, got %v", err)
	}
}

func TestReconcilerCleansUntrackedDelegatedRootfs(t *testing.T) {
	runtimeRoot, old, state := prepareDelegatedRecoveryState(t)
	abandonLease(t, old, state.LeaseID)

	cleaner := reconcileDelegatedState(t, runtimeRoot, fakeRuntimeStateChecker{})
	assertDelegatedStateCleaned(t, runtimeRoot, state, cleaner)
}

func TestReconcilerRetainsTrackedDelegatedRootfs(t *testing.T) {
	runtimeRoot, old, state := prepareDelegatedRecoveryState(t)
	abandonLease(t, old, state.LeaseID)

	cleaner := reconcileDelegatedState(t, runtimeRoot, fakeRuntimeStateChecker{present: true})
	if cleaner.calls != 0 {
		t.Fatalf("tracked delegated rootfs was cleaned")
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, state.ContainerID)); err != nil {
		t.Fatalf("tracked delegated state was removed: %v", err)
	}
}

func TestReconcilerCleansDelegatedStateWhenLeaseMetadataIsGone(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	state := delegatedRecoveryState(runtimeRoot, t.TempDir(), "missing-lease")
	if err := rootfsstate.Save(runtimeRoot, state.ContainerID, state); err != nil {
		t.Fatal(err)
	}

	cleaner := reconcileDelegatedState(t, runtimeRoot, fakeRuntimeStateChecker{})
	assertDelegatedStateCleaned(t, runtimeRoot, state, cleaner)
}

func TestReconcilerCleansDeadOwnerOnlyAfterAllLeasesRecovered(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	old := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, old, rootPath, "container-id")
	owner := rootfsstate.ProcessIdentity{PID: 101, StartTime: 202}
	writeRecoveryState(t, recoveryStateInput{runtimeRoot: runtimeRoot, lease: lease, rootPath: rootPath, phase: rootfsstate.PhaseAcquired, owner: owner})
	abandonLease(t, old, lease.LeaseID)

	var order []string
	cleaner := &fakeRecoveryCleaner{order: &order}
	reconciler := Reconciler{RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil), Processes: fakeProcessChecker{}, Cleaner: cleaner}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !reflect.DeepEqual(order, []string{"cleanup"}) {
		t.Fatalf("unexpected cleanup order: %v", order)
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, "container-id")); !os.IsNotExist(err) {
		t.Fatalf("reconciled state was not removed: %v", err)
	}
	if _, err := NewLeaseManager("node-1", nil).Acquire(context.Background(), recoveryAcquireRequest(rootPath, "new-container")); err != nil {
		t.Fatalf("released flock was not reusable: %v", err)
	}
}

func TestReconcilerRetainsLeaseForLiveOwner(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	old := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, old, rootPath, "container-id")
	owner := rootfsstate.ProcessIdentity{PID: 101, StartTime: 202}
	writeRecoveryState(t, recoveryStateInput{runtimeRoot: runtimeRoot, lease: lease, rootPath: rootPath, phase: rootfsstate.PhaseMounted, owner: owner})
	abandonLease(t, old, lease.LeaseID)

	cleaner := &fakeRecoveryCleaner{}
	reconciler := Reconciler{RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil), Processes: fakeProcessChecker{alive: map[rootfsstate.ProcessIdentity]bool{owner: true}}, Cleaner: cleaner}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if cleaner.calls != 0 {
		t.Fatalf("live owner was cleaned")
	}
}

func TestReconcilerCleanupFailureKeepsBarrierClosed(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	old := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, old, rootPath, "container-id")
	writeRecoveryState(t, recoveryStateInput{runtimeRoot: runtimeRoot, lease: lease, rootPath: rootPath, phase: rootfsstate.PhaseDeleting})
	abandonLease(t, old, lease.LeaseID)

	reconciler := Reconciler{RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil), Processes: fakeProcessChecker{}, Cleaner: &fakeRecoveryCleaner{err: errors.New("mount state uncertain")}}
	if err := reconciler.Reconcile(context.Background()); err == nil {
		t.Fatal("expected reconciliation barrier failure")
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, "container-id")); err != nil {
		t.Fatalf("uncertain state should remain: %v", err)
	}
}

func TestReconcilerSkipsLeaseReleasedDuringTaskLookup(t *testing.T) {
	runtimeRoot, leases, state := prepareDelegatedRecoveryState(t)
	cleaner := &fakeRecoveryCleaner{err: errors.New("original namespace is gone")}
	reconciler := Reconciler{
		RuntimeRoot: runtimeRoot, Leases: leases, Cleaner: cleaner,
		Runtime: fakeRuntimeStateChecker{check: func() {
			// The shim completes delete after the recovery snapshot was read.
			if _, err := leases.Release(context.Background(), state.LeaseID); err != nil {
				t.Fatal(err)
			}
		}},
	}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("completed delete caused recovery failure: %v", err)
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, state.ContainerID)); !os.IsNotExist(err) {
		t.Fatalf("completed state remains: %v", err)
	}
	if cleaner.calls != 0 {
		t.Fatal("cleaned a runtime whose lease was already released")
	}
}

func TestReconcilerRetriesCleanupAfterCreateAttemptWasRevoked(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	old := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, old, rootPath, "container-id")
	if err := old.MarkMounted(context.Background(), lease.LeaseID, "/run/rootpv/state.json"); err != nil {
		t.Fatal(err)
	}
	token, err := old.BeginCreate(context.Background(), lease.LeaseID, "container-id", rootfsstate.ProcessIdentity{PID: 101, StartTime: 202})
	if err != nil {
		t.Fatal(err)
	}
	writeRecoveryState(t, recoveryStateInput{
		runtimeRoot: runtimeRoot, lease: lease, rootPath: rootPath, phase: rootfsstate.PhaseCreatingPending,
		owner: rootfsstate.ProcessIdentity{PID: 101, StartTime: 202}, attemptStatus: rootfsstate.AttemptPending, attemptToken: token,
	})
	abandonLease(t, old, lease.LeaseID)

	cleaner := &fakeRecoveryCleaner{err: errors.New("mount state uncertain")}
	reconciler := Reconciler{RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil), Processes: fakeProcessChecker{}, Cleaner: cleaner}
	if err := reconciler.Reconcile(context.Background()); err == nil {
		t.Fatal("expected first reconciliation to preserve uncertain state")
	}
	cleaner.err = nil
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile after cleanup recovery: %v", err)
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, "container-id")); !os.IsNotExist(err) {
		t.Fatalf("recovered state was not removed: %v", err)
	}
}

func TestReconcilerCleansDeadRegisteredDelegate(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	old := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, old, rootPath, "container-id")
	wrapper := rootfsstate.ProcessIdentity{PID: 101, StartTime: 202}
	delegate := rootfsstate.ProcessIdentity{PID: 102, StartTime: 203}
	if err := old.MarkMounted(context.Background(), lease.LeaseID, "/run/rootpv/state.json"); err != nil {
		t.Fatal(err)
	}
	token, err := old.BeginCreate(context.Background(), lease.LeaseID, "container-id", wrapper)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.RegisterDelegate(context.Background(), lease.LeaseID, token, delegate); err != nil {
		t.Fatal(err)
	}
	writeRecoveryState(t, recoveryStateInput{
		runtimeRoot: runtimeRoot, lease: lease, rootPath: rootPath, phase: rootfsstate.PhaseCreatingRegistered,
		owner: wrapper, delegate: delegate, attemptStatus: rootfsstate.AttemptRegistered, attemptToken: token,
	})
	abandonLease(t, old, lease.LeaseID)

	cleaner := &fakeRecoveryCleaner{}
	reconciler := Reconciler{RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil), Processes: fakeProcessChecker{}, Cleaner: cleaner}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if cleaner.calls != 1 {
		t.Fatalf("expected one cleanup for dead delegate, got %d", cleaner.calls)
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, "container-id")); !os.IsNotExist(err) {
		t.Fatalf("reconciled state was not removed: %v", err)
	}
}

func TestReconcilerRetriesStateRemovalAfterLeaseReleased(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	old := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, old, rootPath, "container-id")
	writeRecoveryState(t, recoveryStateInput{runtimeRoot: runtimeRoot, lease: lease, rootPath: rootPath, phase: rootfsstate.PhaseDeleting})
	abandonLease(t, old, lease.LeaseID)

	removeFailed := false
	cleaner := &fakeRecoveryCleaner{}
	reconciler := Reconciler{
		RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil), Processes: fakeProcessChecker{}, Cleaner: cleaner,
		removeAll: func(path string) error {
			if !removeFailed {
				removeFailed = true
				return errors.New("runtime state directory is busy")
			}
			return os.RemoveAll(path)
		},
	}
	if err := reconciler.Reconcile(context.Background()); err == nil {
		t.Fatal("expected first state removal to fail")
	}
	if cleaner.calls != 1 {
		t.Fatalf("expected cleanup before first release, got %d calls", cleaner.calls)
	}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile after state removal recovery: %v", err)
	}
	if cleaner.calls != 1 {
		t.Fatalf("released state should not be cleaned twice, got %d calls", cleaner.calls)
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, "container-id")); !os.IsNotExist(err) {
		t.Fatalf("released runtime state was not removed: %v", err)
	}
}

func TestReconcilerCleansReleasedStateDespiteOtherRecoveryFailure(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	releasedRoot := filepath.Join(t.TempDir(), "released")
	brokenRoot := filepath.Join(t.TempDir(), "broken")
	old := NewLeaseManager("node-1", nil)
	releasedLease := acquireRecoveryLease(t, old, releasedRoot, "released-container")
	writeRecoveryState(t, recoveryStateInput{
		runtimeRoot: runtimeRoot, containerID: "released-container", lease: releasedLease, rootPath: releasedRoot, phase: rootfsstate.PhaseDeleting,
	})
	if _, err := old.Release(context.Background(), releasedLease.LeaseID); err != nil {
		t.Fatal(err)
	}

	brokenLease := acquireRecoveryLease(t, old, brokenRoot, "broken-container")
	writeRecoveryState(t, recoveryStateInput{
		runtimeRoot: runtimeRoot, containerID: "broken-container", lease: brokenLease, rootPath: brokenRoot, phase: rootfsstate.PhaseDeleting,
	})
	if err := os.WriteFile(filepath.Join(brokenRoot, "meta", "lease.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	abandonLease(t, old, brokenLease.LeaseID)

	reconciler := Reconciler{RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil), Processes: fakeProcessChecker{}, Cleaner: &fakeRecoveryCleaner{}}
	err := reconciler.Reconcile(context.Background())
	if err == nil || !containsError(err, "recover lease for broken-container") {
		t.Fatalf("expected broken lease recovery error, got %v", err)
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, "released-container")); !os.IsNotExist(err) {
		t.Fatalf("released state was blocked by unrelated recovery failure: %v", err)
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, "broken-container")); err != nil {
		t.Fatalf("broken state should remain for later recovery: %v", err)
	}
}

type fakeProcessChecker struct {
	alive map[rootfsstate.ProcessIdentity]bool
}

type fakeRuntimeStateChecker struct {
	present bool
	err     error
	check   func()
}

func (c fakeRuntimeStateChecker) Present(context.Context, rootfsstate.State) (bool, error) {
	if c.check != nil {
		c.check()
	}
	return c.present, c.err
}

func (c fakeProcessChecker) Alive(identity rootfsstate.ProcessIdentity) bool {
	return c.alive[identity]
}

type fakeRecoveryCleaner struct {
	order *[]string
	calls int
	err   error
}

func (c *fakeRecoveryCleaner) Cleanup(context.Context, rootfsstate.State) error {
	c.calls++
	if c.order != nil {
		*c.order = append(*c.order, "cleanup")
	}
	return c.err
}

func prepareDelegatedRecoveryState(t *testing.T) (string, *LeaseManager, rootfsstate.State) {
	t.Helper()
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	manager := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, manager, rootPath, "container-id")
	state := delegatedRecoveryState(runtimeRoot, rootPath, lease.LeaseID)
	if err := rootfsstate.Save(runtimeRoot, state.ContainerID, state); err != nil {
		t.Fatalf("Save delegated state: %v", err)
	}
	return runtimeRoot, manager, state
}

func delegatedRecoveryState(runtimeRoot, rootPath, leaseID string) rootfsstate.State {
	return rootfsstate.State{
		FormatVersion:        rootfsstate.FormatDelegationV1,
		ContainerID:          "container-id",
		LeaseID:              leaseID,
		Phase:                rootfsstate.PhaseCreated,
		MetaDir:              filepath.Join(rootPath, "meta"),
		MergedDir:            filepath.Join(runtimeRoot, "container-id", "merged"),
		RootfsEnabled:        true,
		DelegateBinary:       "/delegate/runc",
		RuntimeAdapterID:     "runc-v2",
		RuntimeAdapterMode:   "Explicit",
		RootfsHandler:        "persistent-rootfs-runc-v2",
		RuntimeType:          "io.containerd.runc.v2",
		ClusterAdapterDigest: "sha256:cluster",
		NodeResolvedDigest:   "sha256:node",
	}
}

func reconcileDelegatedState(
	t *testing.T,
	runtimeRoot string,
	runtime RuntimeStateChecker,
) *fakeRecoveryCleaner {
	t.Helper()
	cleaner := &fakeRecoveryCleaner{}
	reconciler := Reconciler{
		RuntimeRoot: runtimeRoot,
		Leases:      NewLeaseManager("node-1", nil),
		Processes:   fakeProcessChecker{},
		Runtime:     runtime,
		Cleaner:     cleaner,
	}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return cleaner
}

func assertDelegatedStateCleaned(
	t *testing.T,
	runtimeRoot string,
	state rootfsstate.State,
	cleaner *fakeRecoveryCleaner,
) {
	t.Helper()
	if cleaner.calls != 1 {
		t.Fatalf("expected delegated rootfs cleanup, got %d calls", cleaner.calls)
	}
	if _, err := os.Stat(rootfsstate.Path(runtimeRoot, state.ContainerID)); !os.IsNotExist(err) {
		t.Fatalf("delegated state was not removed: %v", err)
	}
}

func acquireRecoveryLease(t *testing.T, manager *LeaseManager, rootPath, containerID string) Lease {
	t.Helper()
	lease, err := manager.Acquire(context.Background(), recoveryAcquireRequest(rootPath, containerID))
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	return lease
}

func recoveryAcquireRequest(rootPath, containerID string) LeaseAcquireRequest {
	return LeaseAcquireRequest{
		RootPath: rootPath, ContainerID: containerID, Snapshotter: "overlayfs",
		RootfsChainID: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", BaseImagePolicy: "Strict",
	}
}

func abandonLease(t *testing.T, manager *LeaseManager, leaseID string) {
	t.Helper()
	manager.mu.Lock()
	lease := manager.held[leaseID]
	delete(manager.held, leaseID)
	manager.mu.Unlock()
	if lease == nil {
		t.Fatal("lease is not held")
	}
	if err := unix.Flock(int(lease.file.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := lease.file.Close(); err != nil {
		t.Fatal(err)
	}
}

type recoveryStateInput struct {
	runtimeRoot   string
	containerID   string
	lease         Lease
	rootPath      string
	phase         string
	owner         rootfsstate.ProcessIdentity
	delegate      rootfsstate.ProcessIdentity
	attemptStatus string
	attemptToken  string
}

func writeRecoveryState(t *testing.T, input recoveryStateInput) {
	t.Helper()
	containerID := input.containerID
	if containerID == "" {
		containerID = "container-id"
	}
	state := rootfsstate.State{
		FormatVersion: rootfsstate.FormatFlatV1, ContainerID: containerID, LeaseID: input.lease.LeaseID, Phase: input.phase,
		Snapshotter: "overlayfs", RootfsChainID: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		MetaDir: filepath.Join(input.rootPath, "meta"), MergedDir: filepath.Join(input.runtimeRoot, containerID, "merged"), Wrapper: input.owner,
		Delegate: input.delegate, AttemptStatus: input.attemptStatus, AttemptToken: input.attemptToken,
	}
	if err := rootfsstate.Save(input.runtimeRoot, state.ContainerID, state); err != nil {
		t.Fatalf("Save state: %v", err)
	}
}

func containsError(err error, text string) bool {
	return err != nil && strings.Contains(err.Error(), text)
}

// assertAdmissionRejected 断言新租约因指定原因被拒绝，避免重复展开 Acquire 模板。
func assertAdmissionRejected(t *testing.T, leases *LeaseManager, rootPath, containerID, reason string) {
	t.Helper()
	if _, err := leases.Acquire(
		context.Background(), recoveryAcquireRequest(rootPath, containerID),
	); !containsError(err, reason) {
		t.Fatalf("expected admission blocked by %q, got %v", reason, err)
	}
}

func TestKataRecoveryRetainsLeaseWhileEitherShimOwnerLives(t *testing.T) {
	state := rootfsstate.State{FormatVersion: rootfsstate.FormatShimV1, Phase: rootfsstate.PhaseDeleting, Wrapper: rootfsstate.ProcessIdentity{PID: 1, StartTime: 11}, Shim: rootfsstate.ProcessIdentity{PID: 2, StartTime: 22}}
	for _, owner := range []rootfsstate.ProcessIdentity{state.Wrapper, state.Shim} {
		retained, err := retainRecoveredState(context.Background(), state, fakeProcessChecker{alive: map[rootfsstate.ProcessIdentity]bool{owner: true}}, fakeRuntimeStateChecker{})
		if err != nil || !retained {
			t.Fatalf("live Kata owner lease lost: %v %v", retained, err)
		}
	}
	retained, err := retainRecoveredState(context.Background(), state, fakeProcessChecker{}, fakeRuntimeStateChecker{})
	if err != nil || retained {
		t.Fatalf("dead Kata owners retained forever: %v %v", retained, err)
	}
}

func TestRecoveryRetainsCreateWrapperDuringHandoff(t *testing.T) {
	owner := rootfsstate.ProcessIdentity{PID: 1, StartTime: 11}
	states := []rootfsstate.State{
		{FormatVersion: rootfsstate.FormatFlatV1, Phase: rootfsstate.PhaseCreatingRegistered, Wrapper: owner},
		{FormatVersion: rootfsstate.FormatDelegationV1, Phase: rootfsstate.PhaseCreated, Wrapper: owner, RootfsEnabled: true},
	}
	for _, state := range states {
		processes := fakeProcessChecker{alive: map[rootfsstate.ProcessIdentity]bool{owner: true}}
		retained, err := retainRecoveredState(context.Background(), state, processes, fakeRuntimeStateChecker{})
		if err != nil || !retained {
			t.Fatalf("active create wrapper lost its %s state: %v", state.Phase, err)
		}
	}
}

func TestRecoveryRetainsCreateShimDuringHandoff(t *testing.T) {
	shim := rootfsstate.ProcessIdentity{PID: 2, StartTime: 22}
	states := []rootfsstate.State{
		// A recovery scan can also hold an older phase while create advances.
		{FormatVersion: rootfsstate.FormatFlatV1, Phase: rootfsstate.PhaseMounted},
		{FormatVersion: rootfsstate.FormatFlatV1, Phase: rootfsstate.PhaseCreatingPending},
		{FormatVersion: rootfsstate.FormatFlatV1, Phase: rootfsstate.PhaseCreatingRegistered},
		{FormatVersion: rootfsstate.FormatDelegationV1, Phase: rootfsstate.PhaseCreated, RootfsEnabled: true},
	}
	for _, state := range states {
		t.Run(state.Phase, func(t *testing.T) {
			state.Shim = shim
			processes := fakeProcessChecker{alive: map[rootfsstate.ProcessIdentity]bool{shim: true}}
			// Wrapper and delegate have exited; task publication is still pending.
			retained, err := retainRecoveredState(context.Background(), state, processes, fakeRuntimeStateChecker{})
			if err != nil || !retained {
				t.Fatalf("live create shim lost its rootfs before task publication: retained=%v err=%v", retained, err)
			}
		})
	}
}

func TestReconcilerRetainsShimLeaseUntilTaskPublicationOrOwnerExit(t *testing.T) {
	runtimeRoot, old, state := prepareDelegatedRecoveryState(t)
	state.RuntimeProvider = "containerd"
	state.Shim = rootfsstate.ProcessIdentity{PID: 2, StartTime: 22}
	if err := rootfsstate.Save(runtimeRoot, state.ContainerID, state); err != nil {
		t.Fatal(err)
	}
	abandonLease(t, old, state.LeaseID)

	processes := fakeProcessChecker{alive: map[rootfsstate.ProcessIdentity]bool{state.Shim: true}}
	cleaner := &fakeRecoveryCleaner{}
	reconciler := Reconciler{
		RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil),
		Processes: processes, Runtime: fakeRuntimeStateChecker{}, Cleaner: cleaner,
	}
	rootPath := filepath.Dir(state.MetaDir)
	competitor := NewLeaseManager("node-1", nil)
	assertRetained := func() {
		t.Helper()
		if err := reconciler.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
		if cleaner.calls != 0 {
			t.Fatal("create handoff triggered destructive recovery cleanup")
		}
		if _, err := rootfsstate.Load(runtimeRoot, state.ContainerID); err != nil {
			t.Fatalf("create state lost: %v", err)
		}
		if _, err := competitor.Acquire(context.Background(), recoveryAcquireRequest(rootPath, "other-container")); !containsError(err, "persistent_upper_in_use") {
			t.Fatalf("create lease no longer excludes another writer: %v", err)
		}
	}

	// Keep task publication paused across recovery, including daemon restart.
	assertRetained()
	abandonLease(t, reconciler.Leases, state.LeaseID)
	reconciler.Leases = NewLeaseManager("node-1", nil)
	assertRetained()

	// Once published, a task is still retained if its original shim exits.
	delete(processes.alive, state.Shim)
	processes.alive[rootfsstate.ProcessIdentity{PID: state.Shim.PID, StartTime: state.Shim.StartTime + 1}] = true
	reconciler.Runtime = fakeRuntimeStateChecker{present: true}
	assertRetained()

	// No task and no matching owner is a real orphan, even with PID reuse.
	reconciler.Runtime = fakeRuntimeStateChecker{}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertDelegatedStateCleaned(t, runtimeRoot, state, cleaner)
	lease := acquireRecoveryLease(t, competitor, rootPath, "other-container")
	if _, err := competitor.Release(context.Background(), lease.LeaseID); err != nil {
		t.Fatal(err)
	}
}

type runscRecoveryFixture struct {
	proc, ns, nsenter, log string
	state                  rootfsstate.State
}

func newRunscRecoveryFixture(t *testing.T, deleteAction, hostMount string) runscRecoveryFixture {
	t.Helper()
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	ns := filepath.Join(proc, "123/ns")
	if err := os.MkdirAll(ns, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proc, "1"), 0o755); err != nil {
		t.Fatal(err)
	}
	mnt := filepath.Join(ns, "mnt")
	if err := os.WriteFile(mnt, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mnt)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing inode")
	}
	mountinfo := filepath.Join(proc, "123/mountinfo")
	if err := os.WriteFile(mountinfo, []byte("1 0 0:1 / /merged rw - overlay overlay rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "1/mountinfo"), []byte(hostMount), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "order")
	script := `#!/bin/sh
case "$*" in
*umount*) echo unmount >> '` + log + `'; : > '` + mountinfo + `';;
*) printf '%s\n' "$@" > '` + log + `.args'; echo delete >> '` + log + `'; ` + strings.ReplaceAll(deleteAction, "NAMESPACE", ns) + `;;
esac
`
	nsenter := filepath.Join(root, "nsenter")
	if err := os.WriteFile(nsenter, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	state := rootfsstate.State{ContainerID: "container", FormatVersion: rootfsstate.FormatDelegationV1, RuntimeType: config.RunscRuntimeType, Phase: rootfsstate.PhaseDeleting, MountNamespace: stat.Ino, MergedDir: "/merged", DelegateBinary: "/opt/gvisor/runsc", DelegateArgs: []string{"--root=/run/runsc", "create", "container"}}
	return runscRecoveryFixture{proc: proc, ns: ns, nsenter: nsenter, log: log, state: state}
}

func TestRunscRecoveryClosesGoferBeforeUnmount(t *testing.T) {
	for _, tc := range []struct {
		name, action, host, order string
		failed                    bool
	}{
		{"normal", "true", "", "delete\nunmount\n", false},
		{"delete failure", "echo gofer-busy >&2; exit 1", "", "delete\n", true},
		{"namespace exits", "rm -rf 'NAMESPACE'", "", "delete\n", false},
		{"propagated host mount", "rm -rf 'NAMESPACE'", "1 0 0:1 / /merged rw - overlay overlay rw\n", "delete\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunscRecoveryFixture(t, tc.action, tc.host)
			f.state.DeleteArgs = []string{"--root=/run/runsc", "--debug", "delete", "container"}
			err := (NamespaceRecoveryCleaner{ProcRoot: f.proc, Nsenter: f.nsenter}).Cleanup(context.Background(), f.state)
			if (err != nil) != tc.failed {
				t.Fatalf("cleanup error: %v", err)
			}
			order, err := os.ReadFile(f.log)
			if err != nil || string(order) != tc.order {
				t.Fatalf("order=%q error=%v", order, err)
			}
			args, err := os.ReadFile(f.log + ".args")
			want := "-t\n123\n-m\n--\n/opt/gvisor/runsc\n--root=/run/runsc\n--debug\ndelete\n--force\ncontainer\n"
			if err != nil || string(args) != want {
				t.Fatalf("delegate arguments=%q error=%v", args, err)
			}
		})
	}
}

func TestRunscRecoveryMissingNamespaceFailsClosed(t *testing.T) {
	f := newRunscRecoveryFixture(t, "true", "")
	if err := os.RemoveAll(f.ns); err != nil {
		t.Fatal(err)
	}
	if err := (NamespaceRecoveryCleaner{ProcRoot: f.proc, Nsenter: f.nsenter}).Cleanup(context.Background(), f.state); err == nil {
		t.Fatal("unverified namespace fallback accepted")
	}
	if _, err := os.Stat(f.log); !os.IsNotExist(err) {
		t.Fatalf("delegate was invoked: %v", err)
	}
}

// TestScanRuntimeStatesSkipsCorruptState 验证单个损坏的 state.json 不会中断
// 整个节点的扫描：坏文件被跳过，其余有效状态仍被返回，从而避免 rootfsd
// 在启动阶段因 Reconcile 硬失败而进入 CrashLoop。
func TestScanRuntimeStatesSkipsCorruptState(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	valid := rootfsstate.State{
		FormatVersion: rootfsstate.FormatFlatV1, ContainerID: "valid", LeaseID: "lease", Phase: rootfsstate.PhaseCreated,
		Snapshotter: "overlayfs", RootfsChainID: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		MetaDir: "/tmp/meta", MergedDir: filepath.Join(runtimeRoot, "valid", "merged"),
	}
	if err := rootfsstate.Save(runtimeRoot, valid.ContainerID, valid); err != nil {
		t.Fatalf("Save valid state: %v", err)
	}
	corruptDir := filepath.Join(runtimeRoot, "corrupt")
	if err := os.MkdirAll(corruptDir, testDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "state.json"), []byte("{"), testFileMode); err != nil {
		t.Fatal(err)
	}

	states, corrupt, err := scanRuntimeStates(runtimeRoot)
	if err != nil {
		t.Fatalf("scanRuntimeStates returned error for corrupt state: %v", err)
	}
	if len(states) != 1 || states[0].ContainerID != "valid" {
		t.Fatalf("states = %+v, want only valid", states)
	}
	if len(corrupt) != 1 || corrupt[0] != filepath.Join(runtimeRoot, "corrupt") {
		t.Fatalf("corrupt = %v, want corrupt runtime state path", corrupt)
	}
}

// TestScanRuntimeStatesSkipsIncompatibleVersion 验证版本/字段不合法（JSON 合法但
// Validate 失败）的 state.json 同样被跳过，覆盖与解码失败不同的 validate 分支。
func TestScanRuntimeStatesSkipsIncompatibleVersion(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	valid := rootfsstate.State{
		FormatVersion: rootfsstate.FormatFlatV1, ContainerID: "valid", LeaseID: "lease", Phase: rootfsstate.PhaseCreated,
		Snapshotter: "overlayfs", RootfsChainID: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		MetaDir: "/tmp/meta", MergedDir: filepath.Join(runtimeRoot, "valid", "merged"),
	}
	if err := rootfsstate.Save(runtimeRoot, valid.ContainerID, valid); err != nil {
		t.Fatalf("Save valid state: %v", err)
	}
	incompatibleDir := filepath.Join(runtimeRoot, "incompatible")
	if err := os.MkdirAll(incompatibleDir, testDirMode); err != nil {
		t.Fatal(err)
	}
	// 合法 JSON，但 format_version 不受支持，命中 Validate 分支。
	payload := []byte(`{"format_version":"unsupported-runtime-v9","container_id":"incompatible"}`)
	if err := os.WriteFile(filepath.Join(incompatibleDir, "state.json"), payload, testFileMode); err != nil {
		t.Fatal(err)
	}

	states, corrupt, err := scanRuntimeStates(runtimeRoot)
	if err != nil {
		t.Fatalf("scanRuntimeStates returned error for incompatible state: %v", err)
	}
	if len(states) != 1 || states[0].ContainerID != "valid" {
		t.Fatalf("states = %+v, want only valid", states)
	}
	if len(corrupt) != 1 || corrupt[0] != filepath.Join(runtimeRoot, "incompatible") {
		t.Fatalf("corrupt = %v, want incompatible runtime state path", corrupt)
	}
}

// TestScanRuntimeStatesReturnsReadError 验证底层 I/O 错误不会被当作损坏状态
// 静默跳过，避免掩盖运行时目录的权限或磁盘异常。
func TestScanRuntimeStatesReturnsReadError(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(filepath.Join(runtimeRoot, "broken", "state.json"), testDirMode); err != nil {
		t.Fatal(err)
	}

	if _, _, err := scanRuntimeStates(runtimeRoot); err == nil {
		t.Fatal("scanRuntimeStates swallowed runtime state read error")
	}
}

// TestReconcileBlocksAdmissionUntilMarkerRemoved 验证准入阻断：恢复阶段遇到无法
// 判定所属写层的损坏状态时，必须拒绝新租约，即使坏文件事后被删除也不能放开，
// 直到人工删除 .recovery-incomplete 标记确认写层无人使用。
func TestReconcileBlocksAdmissionUntilMarkerRemoved(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	rootPath := filepath.Join(t.TempDir(), "persistent")
	old := NewLeaseManager("node-1", nil)
	lease := acquireRecoveryLease(t, old, rootPath, "container-id")
	writeRecoveryState(t, recoveryStateInput{runtimeRoot: runtimeRoot, lease: lease, rootPath: rootPath, phase: rootfsstate.PhaseCreated})
	abandonLease(t, old, lease.LeaseID)

	leasePath := filepath.Join(rootPath, "meta", "lease.json")
	originalLease, err := os.ReadFile(leasePath)
	if err != nil {
		t.Fatalf("read lease.json: %v", err)
	}
	statePath := rootfsstate.Path(runtimeRoot, "container-id")
	if err := os.WriteFile(statePath, []byte("{"), testFileMode); err != nil {
		t.Fatalf("corrupt state: %v", err)
	}

	markerPath := filepath.Join(runtimeRoot, recoveryIncompleteMarkerName)
	reconciler := Reconciler{RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil), Processes: fakeProcessChecker{}, Cleaner: &fakeRecoveryCleaner{}}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile with corrupt state: %v", err)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("recovery-incomplete marker not written: %v", err)
	}
	// 真实守护进程只有一个租约管理器，准入阻断对同一实例的所有新写者生效。
	competitor := reconciler.Leases
	assertAdmissionRejected(t, competitor, rootPath, "other-container", "recovery_incomplete")
	if after, err := os.ReadFile(leasePath); err != nil || string(after) != string(originalLease) {
		t.Fatalf("lease.json overwritten under blocked admission: %v %s", err, after)
	}

	// 坏文件被删除但标记仍在：仍要阻断，避免以“文件消失”绕过所有权确认。
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("remove corrupt state: %v", err)
	}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile after removing corrupt state: %v", err)
	}
	assertAdmissionRejected(t, competitor, rootPath, "other-container", "recovery_incomplete")

	// 人工确认写层无人使用后移除标记，准入恢复。用全新 rootPath 验证闸门已放开；
	// 原 rootPath 仍保留未释放的 lease.json，由持久证据继续拒绝覆盖。
	if err := os.Remove(markerPath); err != nil {
		t.Fatalf("remove marker: %v", err)
	}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile after removing marker: %v", err)
	}
	freshRootPath := filepath.Join(t.TempDir(), "persistent-fresh")
	if _, err := competitor.Acquire(
		context.Background(), recoveryAcquireRequest(freshRootPath, "fresh-container"),
	); err != nil {
		t.Fatalf("expected admission to resume after marker removal, got %v", err)
	}
	assertAdmissionRejected(t, competitor, rootPath, "other-container", "persistent_upper_in_use")
}
