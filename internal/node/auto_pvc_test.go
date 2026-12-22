// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package node

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"

	"gitcode.com/openFuyao/rootpv/internal/rootfs"
)

type autoBindingFixture struct {
	pod      *v1.Pod
	claim    *v1.PersistentVolumeClaim
	pv       *v1.PersistentVolume
	client   *fake.Clientset
	resolver *pvcResolver
	events   *record.FakeRecorder
	specs    []rootfs.ContainerRootfsSpec
}

func newAutoBindingFixture() autoBindingFixture {
	p := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "demo", Name: "orders", UID: "pod",
		Annotations: map[string]string{rootfs.AnnotationStorageClass: "ssd", rootfs.AnnotationPVCUID: "first"},
	}}
	c := rootfs.NewAutoClaim(p, resource.MustParse("1Gi"))
	c.UID = "first"
	c.Status.Phase = v1.ClaimBound
	c.Spec.VolumeName = "data"
	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "data"},
		Spec: v1.PersistentVolumeSpec{
			ClaimRef: &v1.ObjectReference{Namespace: p.Namespace, Name: c.Name, UID: c.UID},
		},
	}
	client := fake.NewSimpleClientset(c, pv)
	r := newPVCResolver(client)
	events := record.NewFakeRecorder(2)
	r.events = events
	specs := []rootfs.ContainerRootfsSpec{{
		ContainerName: "api", VolumeName: rootfs.AutoVolume, PVCName: c.Name,
		Path: "containers/api", BaseImagePolicy: rootfs.BaseImagePolicyStrict,
	}}
	return autoBindingFixture{pod: p, claim: c, pv: pv, client: client, resolver: r, events: events, specs: specs}
}

func injectBindingFailure(t *testing.T, f autoBindingFixture, failure string) {
	t.Helper()
	ctx := t.Context()
	switch failure {
	case "replacement":
		f.claim.UID = "second"
	case "claimRef":
		f.pv.Spec.ClaimRef.UID = "other"
	case "missing":
		if err := f.client.CoreV1().PersistentVolumeClaims(f.pod.Namespace).Delete(ctx, f.claim.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		return
	case "terminating":
		now := metav1.Now()
		f.claim.DeletionTimestamp = &now
	case "pending":
		f.claim.Status.Phase = v1.ClaimPending
	case "wrong PV":
		f.claim.Spec.VolumeName = "other"
		f.pv.Name = "other"
	default:
		t.Fatalf("unexpected failure %q", failure)
	}
	if _, err := f.client.CoreV1().PersistentVolumeClaims(f.pod.Namespace).Update(ctx, f.claim, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if failure == "wrong PV" {
		if err := f.client.Tracker().Add(f.pv); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := f.client.CoreV1().PersistentVolumes().Update(ctx, f.pv, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAutoBindingLiveVerificationEvictsStaleCache(t *testing.T) {
	for _, failure := range []string{"replacement", "claimRef", "missing", "terminating", "pending", "wrong PV"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			f := newAutoBindingFixture()
			b, err := f.resolver.resolveAuto(ctx, f.pod, f.specs)
			if err != nil {
				t.Fatal(err)
			}
			if err = b.Verify(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err = f.resolver.resolveAuto(ctx, f.pod, f.specs); err != nil || len(f.client.Actions()) != 4 {
				t.Fatalf("unexpected cached lookup: %v", err)
			}
			injectBindingFailure(t, f, failure)
			if err = b.Verify(ctx); err == nil || len(f.resolver.entries) != 0 || len(f.events.Events) != 1 {
				t.Fatalf("stale lease not rejected: %v", err)
			}
			if failure != "wrong PV" {
				if _, err := f.resolver.resolveAuto(ctx, f.pod, f.specs); err == nil {
					t.Fatal("stale binding registered")
				}
			}
		})
	}
}
