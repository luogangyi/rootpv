// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

// Package deploy checks the installation manifests shipped with RootPV.
package deploy

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// Both install paths must allow the node to record and consume cleanup evidence
// in the installation namespace, without a cluster-wide Lease grant.
func TestNodeCleanupPermissions(t *testing.T) {
	t.Run("manifests", func(t *testing.T) {
		data, err := os.ReadFile("manifests/10-rbac.yaml")
		if err != nil {
			t.Fatal(err)
		}
		checkCleanupPermissions(t, data)
	})
	t.Run("helm", func(t *testing.T) {
		helm, err := exec.LookPath("helm")
		if err != nil {
			t.Skip("helm is not installed")
		}
		data, err := exec.Command(helm, "template", "rootpv", "../charts/rootpv",
			"--namespace", "rootpv-system", "--show-only", "templates/rbac.yaml").Output()
		if err != nil {
			t.Fatal(err)
		}
		checkCleanupPermissions(t, data)
	})
}

func checkCleanupPermissions(t *testing.T, data []byte) {
	t.Helper()
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var verbs []string
	for {
		var role rbacv1.Role
		err := decoder.Decode(&role)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if role.Name != "persistent-rootfs-node" {
			continue
		}
		for _, rule := range role.Rules {
			if !slices.Contains(rule.APIGroups, "coordination.k8s.io") || !slices.Contains(rule.Resources, "leases") {
				continue
			}
			if role.Kind != "Role" || role.Namespace != "rootpv-system" || len(rule.ResourceNames) != 0 {
				t.Fatalf("unexpected scope for node Lease permissions: %s %s %+v", role.Kind, role.Namespace, rule)
			}
			verbs = append(verbs, rule.Verbs...)
		}
	}
	slices.Sort(verbs)
	if !slices.Equal(verbs, []string{"create", "delete", "get"}) {
		t.Fatalf("node Lease verbs = %v, want create, delete, get", verbs)
	}
}
