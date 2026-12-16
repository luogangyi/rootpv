// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package rootfsd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"gitcode.com/openFuyao/rootpv/internal/rootfsstate"
)

type reappearingTask struct{ checks int }

func (task *reappearingTask) Present(context.Context, rootfsstate.State) (bool, error) {
	task.checks++
	return task.checks > 1, nil
}

func TestRecoveryReadOnlyReleaseRequiresCleanupProof(t *testing.T) {
	ctx := context.Background()
	runtimeRoot, leases, state := prepareDelegatedRecoveryState(t)
	commitStorageTestLease(t, leases, state)
	if err := rootfsstate.RecordMountIntent(state.MetaDir, state.LeaseID); err != nil {
		t.Fatal(err)
	}
	writeErr := &os.PathError{Op: "open", Path: "lease.json.tmp", Err: syscall.EROFS}
	leases.writeLease = func(string, LeaseMetadata) error { return writeErr }
	store := NewLeaseCleanupStore(fake.NewSimpleClientset().CoordinationV1().Leases("rootpv-system"))
	record := leaseCleanupRecord{LeaseID: state.LeaseID, ContainerID: state.ContainerID, NodeName: leases.nodeName}
	r := Reconciler{
		RuntimeRoot: runtimeRoot, Leases: leases, Runtime: fakeRuntimeStateChecker{}, Cleaner: &fakeRecoveryCleaner{},
	}

	// A normal release cannot attest that the task and mounts are gone.
	if _, err := leases.Release(ctx, state.LeaseID); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("expected read-only release failure, got %v", err)
	}
	assertCleanupPending(t, r, state, syscall.EROFS)
	leases.cleanupRecords = store
	writeErr.Err = syscall.ENOSPC
	assertCleanupPending(t, r, state, syscall.ENOSPC)
	writeErr.Err = syscall.EROFS
	task := &reappearingTask{}
	r.Runtime = task
	assertCleanupPending(t, r, state, nil)
	if task.checks != 2 {
		t.Fatal("task ownership was not rechecked after cleanup")
	}
	if exists, err := store.Contains(ctx, record); exists || err != nil {
		t.Fatalf("unexpected cleanup record for live task: %v, %v", exists, err)
	}

	r.Runtime = fakeRuntimeStateChecker{}
	mismatch := record
	mismatch.NodeName = "other-owner"
	if err := store.Record(ctx, mismatch); err != nil {
		t.Fatal(err)
	}
	assertCleanupPending(t, r, state, nil)
	if err := store.Remove(ctx, mismatch); err != nil {
		t.Fatal(err)
	}

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile with persistent EROFS: %v", err)
	}
	if leases.isHeld(state.LeaseID) {
		t.Fatal("old lease still pins the read-only volume")
	}
	if _, err := rootfsstate.Load(runtimeRoot, state.ContainerID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime state remains after verified cleanup: %v", err)
	}
	assertReadOnlyLeaseReusable(t, store, record, state)
}

func assertCleanupPending(t *testing.T, r Reconciler, state rootfsstate.State, cause error) {
	t.Helper()
	var retry *RecoveryRetryError
	if err := r.Reconcile(context.Background()); !errors.As(err, &retry) || (cause != nil && !errors.Is(err, cause)) {
		t.Fatalf("expected retryable cleanup failure, got %v", err)
	}
	if _, err := rootfsstate.Load(r.RuntimeRoot, state.ContainerID); err != nil || !r.Leases.isHeld(state.LeaseID) {
		t.Fatalf("lost state or lock while cleanup is pending: %v", err)
	}
}

func assertReadOnlyLeaseReusable(
	t *testing.T, store *LeaseCleanupStore, record leaseCleanupRecord, state rootfsstate.State,
) {
	t.Helper()
	ctx := context.Background()
	metadata, err := readLeaseMetadataFile(filepath.Join(state.MetaDir, "lease.json"))
	if err != nil || metadata.LeaseID != state.LeaseID || metadata.Phase != LeasePhaseCreated {
		t.Fatalf("old lease changed on read-only volume: %+v, %v", metadata, err)
	}
	if exists, err := store.Contains(ctx, record); !exists || err != nil {
		t.Fatalf("missing cleanup proof: %v", err)
	}
	next := NewLeaseManager("node-2", nil)
	next.cleanupRecords = store
	root := filepath.Dir(state.MetaDir)
	conflict := recoveryAcquireRequest(root, "wrong-image")
	conflict.RootfsChainID = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := next.Acquire(ctx, conflict); !containsError(err, "base_image_mismatch") {
		t.Fatalf("expected image conflict, got %v", err)
	}
	if _, err := os.Stat(rootfsstate.MountIntentPath(state.MetaDir)); err != nil {
		t.Fatalf("failed admission lost previous mount intent: %v", err)
	}
	lease := acquireRecoveryLease(t, next, root, "replacement")
	defer abandonLease(t, next, lease.LeaseID)
	if _, err := os.Stat(rootfsstate.MountIntentPath(state.MetaDir)); !os.IsNotExist(err) {
		t.Fatalf("previous mount intent survived reuse: %v", err)
	}
	assertRecordConsumed(t, store, record)
}

func TestRecoveryRetriesFailedLeaseWriteWithoutBlockingOtherWriters(t *testing.T) {
	ctx := context.Background()
	runtimeRoot, leases, state := prepareDelegatedRecoveryState(t)
	tmp := filepath.Join(state.MetaDir, "lease.json.tmp")
	if err := os.Mkdir(tmp, testDirMode); err != nil {
		t.Fatal(err)
	}
	r := Reconciler{
		RuntimeRoot: runtimeRoot, Leases: leases, Runtime: fakeRuntimeStateChecker{}, Cleaner: &fakeRecoveryCleaner{},
	}
	var retry *RecoveryRetryError
	if err := r.Reconcile(ctx); !errors.As(err, &retry) {
		t.Fatalf("expected retryable lease write failure, got %v", err)
	}
	if _, err := rootfsstate.Load(runtimeRoot, state.ContainerID); err != nil {
		t.Fatalf("recovery state disappeared: %v", err)
	}
	assertAdmissionRejected(t, leases, filepath.Dir(state.MetaDir), "competitor", "persistent_upper_in_use")
	acquireRecoveryLease(t, leases, t.TempDir(), "unrelated")
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if _, err := rootfsstate.Load(runtimeRoot, state.ContainerID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected state removed, got %v", err)
	}
	acquireRecoveryLease(t, leases, filepath.Dir(state.MetaDir), "replacement")
}

func TestRecoveryResumesCreatedLeaseWhenVolumeRemounts(t *testing.T) {
	for _, node := range []string{"node-1", "node-2"} {
		t.Run(node, func(t *testing.T) {
			ctx := context.Background()
			runtimeRoot, old, state := prepareDelegatedRecoveryState(t)
			commitStorageTestLease(t, old, state)
			if node != old.nodeName {
				abandonLease(t, old, state.LeaseID)
			}

			// The original pod path disappears, but the lease survives on the volume.
			mounted := filepath.Join(t.TempDir(), "remounted")
			if err := os.Rename(filepath.Dir(state.MetaDir), mounted); err != nil {
				t.Fatal(err)
			}
			store := NewLeaseCleanupStore(fake.NewSimpleClientset().CoordinationV1().Leases("rootpv-system"))
			old.cleanupRecords = store
			leases := old
			if node != old.nodeName {
				leases = NewLeaseManager(node, nil)
				leases.cleanupRecords = store
			}
			r := Reconciler{
				RuntimeRoot: runtimeRoot, Leases: old, Runtime: fakeRuntimeStateChecker{present: true},
				Cleaner: &fakeRecoveryCleaner{},
			}
			req := recoveryAcquireRequest(mounted, "replacement")
			if err := r.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			assertAdmissionRejected(t, leases, mounted, req.ContainerID, "persistent_upper_in_use")

			mismatch := leaseCleanupRecord{LeaseID: state.LeaseID, ContainerID: state.ContainerID, NodeName: "different-owner"}
			if err := store.Record(ctx, mismatch); err != nil {
				t.Fatal(err)
			}
			assertAdmissionRejected(t, leases, mounted, req.ContainerID, "persistent_upper_in_use")
			if err := store.Remove(ctx, mismatch); err != nil {
				t.Fatal(err)
			}

			r.Runtime = fakeRuntimeStateChecker{}
			r.Cleaner = &fakeRecoveryCleaner{err: errors.New("unmount failed")}
			var retry *RecoveryRetryError
			if err := r.Reconcile(ctx); !errors.As(err, &retry) {
				t.Fatalf("expected retryable cleanup failure, got %v", err)
			}
			assertAdmissionRejected(t, leases, mounted, req.ContainerID, "persistent_upper_in_use")

			cleaner := &fakeRecoveryCleaner{}
			r.Cleaner = cleaner
			if err := r.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			assertDelegatedStateCleaned(t, runtimeRoot, state, cleaner)
			record := leaseCleanupRecord{LeaseID: state.LeaseID, ContainerID: state.ContainerID, NodeName: old.nodeName}
			assertRemountedLeaseReusable(t, leases, req, record)
		})
	}
}

func assertRemountedLeaseReusable(
	t *testing.T, leases *LeaseManager, req LeaseAcquireRequest, record leaseCleanupRecord,
) {
	t.Helper()
	ctx := t.Context()
	store := leases.cleanupRecords
	if exists, err := store.Contains(ctx, record); !exists || err != nil {
		t.Fatalf("cleanup record unavailable: %v", err)
	}
	leases.BlockAdmission("corrupt runtime state")
	assertAdmissionRejected(t, leases, req.RootPath, req.ContainerID, "recovery_incomplete")
	leases.AllowAdmission()

	conflict := req
	conflict.RootfsChainID = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := leases.Acquire(ctx, conflict); !containsError(err, "base_image_mismatch") {
		t.Fatalf("expected base image mismatch, got %v", err)
	}
	lease, err := leases.Acquire(ctx, req)
	if err != nil || lease.LeaseID == record.LeaseID {
		t.Fatalf("failed to acquire a new lease: %+v %v", lease, err)
	}
	defer abandonLease(t, leases, lease.LeaseID)
	assertRecordConsumed(t, store, record)
}

func commitStorageTestLease(t *testing.T, leases *LeaseManager, state rootfsstate.State) {
	t.Helper()
	ctx := context.Background()
	owner := rootfsstate.ProcessIdentity{PID: 1, StartTime: 1}
	if err := leases.MarkMounted(ctx, state.LeaseID, "state.json"); err != nil {
		t.Fatal(err)
	}
	token, err := leases.BeginCreate(ctx, state.LeaseID, state.ContainerID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := leases.RegisterDelegate(ctx, state.LeaseID, token, owner); err != nil {
		t.Fatal(err)
	}
	if err := leases.CommitCreate(ctx, state.LeaseID, token); err != nil {
		t.Fatal(err)
	}
}

func TestMissingVolumeKeepsStateWhenCleanupRecordUnavailable(t *testing.T) {
	runtimeRoot := t.TempDir()
	state := delegatedRecoveryState(runtimeRoot, filepath.Join(t.TempDir(), "missing"), "missing-lease")
	if err := rootfsstate.Save(runtimeRoot, state.ContainerID, state); err != nil {
		t.Fatal(err)
	}
	r := Reconciler{
		RuntimeRoot: runtimeRoot, Leases: NewLeaseManager("node-1", nil),
		Runtime: fakeRuntimeStateChecker{}, Cleaner: &fakeRecoveryCleaner{},
	}
	var retry *RecoveryRetryError
	if err := r.Reconcile(context.Background()); !errors.As(err, &retry) {
		t.Fatalf("missing record store must leave retryable state, got %v", err)
	}
	if _, err := rootfsstate.Load(runtimeRoot, state.ContainerID); err != nil {
		t.Fatalf("lost recovery state: %v", err)
	}
}

func TestRecoveredRuncDeleteDropsOldTaskLog(t *testing.T) {
	f := newRunscRecoveryFixture(t, "true", "")
	f.state.RuntimeType = "io.containerd.runc.v2"
	f.state.DelegateBinary = "/usr/bin/runc"
	f.state.DelegateArgs = []string{
		"--root", "/run/runc", "--log", "/removed/task/log.json", "--log-format=json", "create", "container",
	}
	c := NamespaceRecoveryCleaner{ProcRoot: f.proc, Nsenter: f.nsenter}
	if err := c.Cleanup(context.Background(), f.state); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(f.log + ".args")
	want := "-t\n123\n-m\n--\n/usr/bin/runc\n--root\n/run/runc\ndelete\n--force\ncontainer\n"
	if err != nil || string(args) != want {
		t.Fatalf("delegate arguments=%q error=%v", args, err)
	}
}

func assertRecordConsumed(t *testing.T, store *LeaseCleanupStore, record leaseCleanupRecord) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go store.Run(ctx)
	removed := func(ctx context.Context) (bool, error) {
		found, err := store.Contains(ctx, record)
		return !found, err
	}
	if err := wait.PollUntilContextTimeout(ctx, time.Millisecond, 3*time.Second, true, removed); err != nil {
		t.Fatalf("cleanup record not consumed: %v", err)
	}
}

func TestCleanupRecordRemovalAfterIndependentReuse(t *testing.T) {
	for _, phase := range []string{LeasePhaseReleased, LeasePhaseAcquired} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			old := NewLeaseManager("node-1", nil)
			req := recoveryAcquireRequest(root, "old")
			req.Wrapper = rootfsstate.ProcessIdentity{PID: 1, StartTime: 1}
			lease, err := old.Acquire(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if phase == LeasePhaseReleased {
				if _, err := old.Release(ctx, lease.LeaseID); err != nil {
					t.Fatal(err)
				}
			} else {
				abandonLease(t, old, lease.LeaseID)
			}

			client := fake.NewSimpleClientset()
			store := NewLeaseCleanupStore(client.CoordinationV1().Leases("rootpv-system"))
			record := leaseCleanupRecord{LeaseID: lease.LeaseID, ContainerID: req.ContainerID, NodeName: old.nodeName}
			if err := store.Record(ctx, record); err != nil {
				t.Fatal(err)
			}
			next := NewLeaseManager(old.nodeName, nil)
			next.setRuntimeRoot(t.TempDir())
			next.processAlive = func(rootfsstate.ProcessIdentity) (bool, error) { return false, nil }
			next.cleanupRecords = store
			next.writeLease = func(string, LeaseMetadata) error { return syscall.ENOSPC }
			_, err = next.Acquire(ctx, recoveryAcquireRequest(root, "new"))
			if !errors.Is(err, syscall.ENOSPC) || len(store.consumed) != 0 {
				t.Fatalf("queued evidence before durable replacement or unexpected error: %v", err)
			}
			next.writeLease = writeLeaseMetadata
			newLease := acquireRecoveryLease(t, next, root, "new")
			defer abandonLease(t, next, newLease.LeaseID)
			if len(client.Actions()) != 1 {
				t.Fatal("independent reuse contacted the API server on the create path")
			}
			failOnce := true
			client.PrependReactor("delete", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
				if failOnce {
					failOnce = false
					return true, nil, syscall.ECONNRESET
				}
				return false, nil, nil
			})
			assertRecordConsumed(t, store, record)
		})
	}
}

func TestCleanupRecordRemovalPreservesOtherOwner(t *testing.T) {
	ctx := t.Context()
	store := NewLeaseCleanupStore(fake.NewSimpleClientset().CoordinationV1().Leases("rootpv-system"))
	record := leaseCleanupRecord{LeaseID: "old", ContainerID: "container", NodeName: "node-1"}
	if err := store.Record(ctx, record); err != nil {
		t.Fatal(err)
	}
	other := record
	other.NodeName = "node-2"
	if err := store.Remove(ctx, other); !errors.Is(err, errCleanupRecordMismatch) {
		t.Fatalf("expected owner mismatch, got %v", err)
	}
	if found, err := store.Contains(ctx, record); err != nil || !found {
		t.Fatalf("cleanup record for other node lost: %v", err)
	}
}
