// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package rootfsd

import (
	"context"
	"errors"
	"strings"
	"testing"

	api "gitcode.com/openFuyao/rootpv/internal/apis/rootfs/v1alpha1"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
)

func TestAutoBindingRefusesNewLeasesButAllowsRelease(t *testing.T) {
	ctx := t.Context()
	p := testPodRootfs(t.TempDir())
	m := NewManager(ManagerOptions{NodeName: p.NodeName, RegistrationWait: -1})
	req := resolveRequest(p, "id")
	for key, value := range map[string]string{rootfs.AnnotationWrapperEnabled: "true", rootfs.AnnotationStorageClass: "ssd"} {
		req.Annotations = map[string]string{key: value}
		if _, err := m.ResolveRootfs(ctx, req); err == nil || !strings.Contains(err.Error(), "not registered") {
			t.Fatalf("%s fell back: %v", key, err)
		}
	}
	var failure error
	p.AutoBinding = &AutoBinding{PVCName: p.Specs[0].PVCName, ExpectedPVCUID: "first", ExpectedPVName: "pv", Verify: func(context.Context) error { return failure }}
	if err := m.RegisterPod(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ResolveRootfs(ctx, req); err == nil || !strings.Contains(err.Error(), "flat-lowerdirs") {
		t.Fatalf("nested overlay: %v", err)
	}
	req.Snapshotter = "overlayfs"
	req.RootfsChainID = "sha256:" + strings.Repeat("a", 64)
	resp, err := m.ResolveRootfs(ctx, req)
	if err != nil || resp.LeaseID == "" {
		t.Fatalf("first lease: %v", err)
	}
	failure = errors.New("PVC replaced")
	req.ContainerID = "next"
	if _, err := m.ResolveRootfs(ctx, req); !errors.Is(err, failure) {
		t.Fatalf("expected live recheck: %v", err)
	}
	changed := *p.AutoBinding
	changed.ExpectedPVName = "new"
	p.AutoBinding = &changed
	if err := m.RegisterPod(ctx, p); err == nil {
		t.Fatal("changed binding accepted")
	}
	released, err := m.ReleaseRootfs(ctx, api.ReleaseRootfsRequest{LeaseID: resp.LeaseID, MetaDir: resp.MetaDir})
	if err != nil || !released.Released {
		t.Fatalf("release: %v", err)
	}
	if _, err := m.ResolveRootfs(ctx, req); !errors.Is(err, failure) {
		t.Fatalf("unexpected fallback: %v", err)
	}
}
