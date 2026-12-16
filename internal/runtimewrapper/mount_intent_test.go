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

package runtimewrapper

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"gitcode.com/openFuyao/rootpv/internal/rootfsstate"
)

func TestFlatCreateRecordsIntentBeforeTouchingWriteLayer(t *testing.T) {
	const (
		intentTestDirMode    = 0o755
		expectedWrapperPID   = 101
		expectedWrapperStart = 202
	)
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprint("write-failure=", failWrite), func(t *testing.T) {
			f := newFlatCreateRollbackSetup(t, flatCreateSideEffectCase{})
			path := rootfsstate.MountIntentPath(f.client.resolveResponse.MetaDir)
			if failWrite {
				if err := os.Mkdir(path+".tmp", intentTestDirMode); err != nil {
					t.Fatal(err)
				}
			}
			mounter := &intentCheckingMounter{path: path, leaseID: f.client.resolveResponse.LeaseID}
			f.wrapper.FlatMounter = mounter
			err := f.wrapper.Run(context.Background(), "rootfs-runtime-wrapper-runc",
				[]string{"create", "--bundle", f.bundle, "container-id"}, nil)
			if failWrite {
				if err == nil || !strings.Contains(err.Error(), "record rootfs mount intent") || mounter.probed != "" || mounter.upper != "" {
					t.Fatalf("write failure reached persistent layer: mounter=%+v err=%v", mounter, err)
				}
				if !reflect.DeepEqual(f.client.calls, []string{"resolve", "release"}) {
					t.Fatalf("incomplete rollback: %v", f.client.calls)
				}
			} else {
				if err != nil || mounter.probed == "" || mounter.upper == "" {
					t.Fatalf("normal create failed: mounter=%+v err=%v", mounter, err)
				}
			}
			if req := f.client.resolveRequest; req.WrapperPID != expectedWrapperPID || req.WrapperStartTime != expectedWrapperStart {
				t.Fatalf("initial lease request has no owner: %+v", req)
			}
		})
	}
}

type intentCheckingMounter struct {
	recordingFlatMounter
	path, leaseID string
}

func (m *intentCheckingMounter) Probe(upper string) error {
	m.probed = upper
	data, err := os.ReadFile(m.path)
	if err != nil || string(data) != m.leaseID {
		return fmt.Errorf("probe reached write layer before mount intent: %s, %v", data, err)
	}
	return nil
}
