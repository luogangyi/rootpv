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

package rootfsstate

import (
	"fmt"
	"os"
	"path/filepath"

	"gitcode.com/openFuyao/rootpv/internal/atomicfile"
)

const (
	mountIntentDirMode  = 0o755
	mountIntentFileMode = 0o600
)

// MountIntentPath is on the persistent write layer, not in the runtime directory.
func MountIntentPath(metaDir string) string {
	return filepath.Join(metaDir, "mount-intent")
}

// RecordMountIntent must finish before probing or mounting the write layer.
// Its presence prevents an acquired lease from being mistaken for a failed
// initialization even if runtime state and the recovery marker are later lost.
func RecordMountIntent(metaDir, leaseID string) error {
	if metaDir == "" || leaseID == "" {
		return fmt.Errorf("mount intent requires metadata directory and lease ID")
	}
	if err := os.MkdirAll(metaDir, mountIntentDirMode); err != nil {
		return err
	}
	path := MountIntentPath(metaDir)
	return atomicfile.Write(path+".tmp", path, []byte(leaseID), mountIntentFileMode)
}
