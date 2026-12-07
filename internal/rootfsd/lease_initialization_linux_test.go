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
	"os/exec"
	"path/filepath"
	"testing"

	"gitcode.com/openFuyao/rootpv/internal/runtimewrapper"
)

func TestInitialLeaseWaitsForActualCreatorExit(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(recoveryMode(restart), func(t *testing.T) {
			creator := exec.Command("sleep", "30")
			if err := creator.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stopInitialCreator(t, creator) })
			owner, err := runtimewrapper.ProcessIdentityFor(creator.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			root, runtimeRoot := newRootfsTarget(t), t.TempDir()
			manager := NewLeaseManager("node-1", nil)
			manager.setRuntimeRoot(runtimeRoot)
			req := initialLeaseRequest(root, "old-container")
			req.Wrapper = owner
			lease, err := manager.Acquire(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(runtimeRoot, req.ContainerID), testDirMode); err != nil {
				t.Fatal(err)
			}
			if restart {
				abandonLease(t, manager, lease.LeaseID)
				manager = NewLeaseManager("node-1", nil)
				manager.setRuntimeRoot(runtimeRoot)
			}
			assertAdmissionRejected(t, manager, root, "new-container", "persistent_upper_in_use")
			owner.StartTime++ // The same PID with another start time is not the old creator.
			if alive, err := processIdentityAlive(owner); alive || err != nil {
				t.Fatalf("PID reuse confused with old owner: alive=%v err=%v", alive, err)
			}
			stopInitialCreator(t, creator)
			second := acquireRecoveryLease(t, manager, root, "new-container")
			abandonLease(t, manager, second.LeaseID)
		})
	}
}

func stopInitialCreator(t *testing.T, creator *exec.Cmd) {
	t.Helper()
	if creator.ProcessState != nil {
		return
	}
	if err := creator.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("stop creator: %v", err)
	}
	if err := creator.Wait(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Errorf("reap creator: %v", err)
		}
	}
}
