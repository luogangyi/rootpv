// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoragePolicyValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "storage.yaml")
	const valid = `allowStorageClasses: ["", ssd, denied]
denyStorageClasses: [denied]
requirePVCVolume: true
requireSubPathAnchor: true
autoPVC:
  enabled: true
  namespaces: [demo]
  defaultSize: 10Gi
`
	load := func(data string) (StoragePolicy, error) {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadStoragePolicy(path, "custom-install")
	}
	cfg := Default()
	policy, err := load(valid)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoragePolicy = policy
	cfg.ControllerUser = "system:serviceaccount:custom-install:controller"
	if err := cfg.AuthorizeAutoPVC("demo", "ssd"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"", "ssd ", " ssd", "denied", "nfs", "local-path", "*"} {
		if cfg.AuthorizeAutoPVC("demo", s) == nil {
			t.Errorf("unauthorized class: %q", s)
		}
	}
	for _, bad := range []string{"kube-system", "kube-public", "kube-node-lease", "custom-install", `""`, `"*"`, "bad.name"} {
		if _, err := load(strings.ReplaceAll(valid, "demo", bad)); err == nil {
			t.Errorf("accepted namespace %s", bad)
		}
	}
	for _, bad := range []string{valid + "other: 1", valid + "---\n{}", strings.ReplaceAll(valid, "ssd", `"*"`), strings.ReplaceAll(valid, "10Gi", "-1Gi")} {
		if _, err := load(bad); err == nil {
			t.Errorf("accepted invalid policy %s", bad)
		}
	}
	for _, s := range []string{strings.ReplaceAll(valid, "[demo]", "[]"), "autoPVC: {enabled: false}"} {
		p, err := load(s)
		if err != nil || p.AutoPVC.Enabled {
			t.Fatalf("disabled: %+v, %v", p, err)
		}
	}
}
