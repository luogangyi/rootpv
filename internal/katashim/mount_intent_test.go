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

package katashim

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gitcode.com/openFuyao/rootpv/internal/rootfsstate"
)

func TestCreateRecordsIntentBeforeTouchingWriteLayer(t *testing.T) {
	const (
		intentTestDirMode  = 0o755
		expectedOwnerStart = 99
	)
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprint("write-failure=", failWrite), func(t *testing.T) {
			f := newFixture(t)
			path := rootfsstate.MountIntentPath(filepath.Join(f.lifecycle.Config.RuntimeRoot, "pvc", "meta"))
			if failWrite {
				if err := os.MkdirAll(path+".tmp", intentTestDirMode); err != nil {
					t.Fatal(err)
				}
			}
			mounter := &intentCheckingMount{fakeMount: fakeMount{f}, path: path}
			f.lifecycle.Mounter = mounter
			_, err := f.lifecycle.Create(context.Background(), f.delegate, f.request)
			if failWrite {
				if err == nil || !strings.Contains(err.Error(), "record Kata rootfs mount intent") || mounter.probed {
					t.Fatalf("write failure reached persistent layer: probed=%v err=%v", mounter.probed, err)
				}
				if !reflect.DeepEqual(f.steps, []string{"resolve", "release"}) {
					t.Fatalf("unsafe create/rollback order: %v", f.steps)
				}
			} else {
				if err != nil || !mounter.probed {
					t.Fatalf("normal create failed: probed=%v err=%v", mounter.probed, err)
				}
			}
			if f.resolve.WrapperPID != os.Getpid() || f.resolve.WrapperStartTime != expectedOwnerStart {
				t.Fatalf("initial lease request has no owner: %+v", f.resolve)
			}
		})
	}
}

type intentCheckingMount struct {
	fakeMount
	path   string
	probed bool
}

func (m *intentCheckingMount) Probe(string) error {
	m.probed = true
	data, err := os.ReadFile(m.path)
	if err != nil || string(data) != "lease" {
		return fmt.Errorf("probe reached write layer before mount intent: %s, %v", data, err)
	}
	return nil
}
