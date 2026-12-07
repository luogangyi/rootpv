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
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"gitcode.com/openFuyao/rootpv/internal/rootfsstate"
)

func TestAcquireReclaimsEmptyInitialRuntimeDirectory(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, evidence := range []string{"empty-dir", "temporary-state"} {
			t.Run(recoveryMode(restart)+"/"+evidence, func(t *testing.T) {
				f := newInitialLeaseFixture(t, evidence, restart)
				second := acquireRecoveryLease(t, f.manager, f.root, "new-container")
				if _, err := f.manager.Release(context.Background(), second.LeaseID); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestAcquireRetainsUnconfirmedInitialization(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, evidence := range []string{"live-owner", "unknown-owner", "other-node", "process-error",
			"mount-intent", "state", "inspection-error", "mounted", "creating", "created"} {
			t.Run(recoveryMode(restart)+"/"+evidence, func(t *testing.T) {
				f := newInitialLeaseFixture(t, evidence, restart)
				assertAdmissionRejected(t, f.manager, f.root, "new-container", "persistent_upper_in_use")
				assertLeaseUnchanged(t, f.leasePath, f.original)
			})
		}
	}
}

type initialLeaseFixture struct {
	manager         *LeaseManager
	root, leasePath string
	original        []byte
}

func newInitialLeaseFixture(t *testing.T, evidence string, restart bool) initialLeaseFixture {
	t.Helper()
	root, runtimeRoot := newRootfsTarget(t), t.TempDir()
	manager := NewLeaseManager("node-1", nil)
	manager.setRuntimeRoot(runtimeRoot)
	req := initialLeaseRequest(root, "old-container")
	if evidence == "unknown-owner" {
		req.Wrapper = rootfsstate.ProcessIdentity{}
	}
	lease, err := manager.Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	seedInitializationEvidence(t, manager.held[lease.LeaseID], runtimeRoot, evidence)
	leasePath := filepath.Join(root, "meta", "lease.json")
	original, err := os.ReadFile(leasePath)
	if err != nil {
		t.Fatal(err)
	}
	if restart {
		abandonLease(t, manager, lease.LeaseID)
		manager = NewLeaseManager("node-1", nil)
		manager.setRuntimeRoot(runtimeRoot)
	}
	manager.processAlive = func(owner rootfsstate.ProcessIdentity) (bool, error) {
		if owner != req.Wrapper {
			t.Fatalf("checked new creator instead of old creator: %+v", owner)
		}
		if evidence == "process-error" {
			return false, syscall.EACCES
		}
		return evidence == "live-owner", nil
	}
	t.Cleanup(func() {
		if manager.held[lease.LeaseID] != nil {
			abandonLease(t, manager, lease.LeaseID)
		}
	})
	return initialLeaseFixture{manager: manager, root: root, leasePath: leasePath, original: original}
}

func seedInitializationEvidence(t *testing.T, lease *heldLease, runtimeRoot, evidence string) {
	t.Helper()
	statePath := rootfsstate.Path(runtimeRoot, lease.metadata.ContainerID)
	var err error
	switch evidence {
	case "empty-dir", "temporary-state", "state":
		err = os.MkdirAll(filepath.Dir(statePath), testDirMode)
		if err == nil && evidence != "empty-dir" {
			if evidence == "temporary-state" {
				statePath += ".tmp"
			}
			err = os.WriteFile(statePath, []byte("{"), testFileMode)
		}
	case "inspection-error":
		err = os.WriteFile(filepath.Dir(statePath), nil, testFileMode)
	case "mount-intent":
		err = rootfsstate.RecordMountIntent(filepath.Join(lease.rootPath, "meta"), lease.metadata.LeaseID)
	case "other-node":
		lease.metadata.NodeName = "node-2"
	case LeasePhaseMounted, LeasePhaseCreating, LeasePhaseCreated:
		lease.metadata.Phase = evidence
	case "live-owner", "unknown-owner", "process-error":
		return // These cases only change the process evidence.
	default:
		t.Fatalf("unknown initialization evidence: %s", evidence)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(lease.rootPath, "meta", "lease.json"), lease.metadata); err != nil {
		t.Fatal(err)
	}
}

func TestOrphanReleaseFailureRetainsLockAndLease(t *testing.T) {
	f := newInitialLeaseFixture(t, "empty-dir", false)
	if err := os.Mkdir(f.leasePath+".tmp", testDirMode); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Acquire(context.Background(), initialLeaseRequest(f.root, "new-container")); err == nil {
		t.Fatal("expected release metadata write failure")
	}
	assertLeaseUnchanged(t, f.leasePath, f.original)
	// A separate manager must still conflict on flock, not just on disk metadata.
	contender := NewLeaseManager("node-1", nil)
	contender.setRuntimeRoot(t.TempDir())
	contender.processAlive = exitedCreator
	assertAdmissionRejected(t, contender, f.root, "new-container", "persistent_upper_in_use")
}

func TestReleasedLeaseClearsOldMountIntent(t *testing.T) {
	f := newInitialLeaseFixture(t, "mount-intent", false)
	for leaseID := range f.manager.held {
		if _, err := f.manager.Release(context.Background(), leaseID); err != nil {
			t.Fatal(err)
		}
	}
	lease := acquireRecoveryLease(t, f.manager, f.root, "new-container")
	defer abandonLease(t, f.manager, lease.LeaseID)
	path := rootfsstate.MountIntentPath(filepath.Join(f.root, "meta"))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("old mount evidence retained for new initialization: %v", err)
	}
}

func TestMountIntentWithoutLeaseMetadataRemainsBlocked(t *testing.T) {
	f := newInitialLeaseFixture(t, "mount-intent", true)
	if err := os.Remove(f.leasePath); err != nil {
		t.Fatal(err)
	}
	assertAdmissionRejected(t, f.manager, f.root, "new-container", "persistent_upper_in_use")
}

func recoveryMode(restart bool) string {
	if restart {
		return "restarted-manager"
	}
	return "same-manager"
}

func initialLeaseRequest(root, container string) LeaseAcquireRequest {
	req := recoveryAcquireRequest(root, container)
	req.Wrapper = rootfsstate.ProcessIdentity{PID: 123, StartTime: 456}
	return req
}

func exitedCreator(rootfsstate.ProcessIdentity) (bool, error) { return false, nil }

func TestMarkerFailureWithLostRuntimeDirectoryKeepsWriterBlocked(t *testing.T) {
	failingMarker := func(string, recoveryIncompleteMarker) error { return syscall.ENOSPC }
	for _, restart := range []bool{false, true} {
		t.Run(recoveryMode(restart), func(t *testing.T) {
			f := newMarkerFailureFixture(t, failingMarker)
			// Model a new client that mounted before MarkMounted reached rootfsd.
			metadata, err := readLeaseMetadataFile(f.leasePath)
			if err != nil {
				t.Fatal(err)
			}
			metadata.WrapperPID, metadata.WrapperStartTime = 123, 456
			if err := writeJSONAtomic(f.leasePath, metadata); err != nil {
				t.Fatal(err)
			}
			if err := rootfsstate.RecordMountIntent(filepath.Dir(f.leasePath), metadata.LeaseID); err != nil {
				t.Fatal(err)
			}
			f.originalLease, err = os.ReadFile(f.leasePath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Dir(rootfsstate.Path(f.runtimeRoot, "active-container"))); err != nil {
				t.Fatal(err)
			}
			assertMarkerFailureKeepsWriterBlocked(t, f, failingMarker, restart)
			assertLeaseUnchanged(t, f.leasePath, f.originalLease)
		})
	}
}

func TestResolvePersistsInitialCreatorIdentity(t *testing.T) {
	manager := NewManager(ManagerOptions{NodeName: "gpu-node-1"})
	pod := testPodRootfs(t.TempDir())
	if err := manager.RegisterPod(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	req := resolveRequest(pod, "old-container")
	req.Snapshotter = "overlayfs"
	req.RootfsChainID = fmt.Sprintf("sha256:%064x", 1)
	req.WrapperPID, req.WrapperStartTime = 123, 456
	response, err := manager.ResolveRootfs(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer abandonLease(t, manager.leases, response.LeaseID)
	metadata, err := readLeaseMetadataFile(filepath.Join(response.MetaDir, "lease.json"))
	if err != nil || metadata.WrapperPID != req.WrapperPID || metadata.WrapperStartTime != req.WrapperStartTime {
		t.Fatalf("initial lease lost creator identity: %+v, %v", metadata, err)
	}
}
