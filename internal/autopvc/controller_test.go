// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package autopvc

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	v1 "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
	"gitcode.com/openFuyao/rootpv/internal/webhook"
)

type testFixture struct {
	ctrl   *controller
	client *fake.Clientset
	pod    *v1.Pod
	key    key
}

func setup(t *testing.T, configure ...func(*config.Config)) testFixture {
	t.Helper()
	cfg := config.Default()
	cfg.ControllerUser = "system:serviceaccount:install:controller"
	cfg.StoragePolicy = config.StoragePolicy{
		Allowlist: []string{"ssd"},
		AutoPVC:   config.AutoPVCPolicy{Enabled: true, Namespaces: []string{"demo"}, DefaultSize: "10Gi"},
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	p := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "orders", Namespace: "demo", UID: "pod1", ResourceVersion: "2",
			Annotations: map[string]string{rootfs.AnnotationStorageClass: "ssd"},
		},
		Spec: v1.PodSpec{
			Containers:      []v1.Container{{Name: "api"}},
			SchedulingGates: []v1.PodSchedulingGate{{Name: "example.org/hold"}},
		},
	}
	if _, err := webhook.MutatePod(p, cfg); err != nil {
		t.Fatal(err)
	}
	client := fake.NewSimpleClientset(p, &storage.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "ssd"}})
	ctrl := &controller{
		client:  client,
		current: func() config.Config { return cfg },
		events:  record.NewFakeRecorder(20),
	}
	return testFixture{
		ctrl:   ctrl,
		client: client,
		pod:    p,
		key:    key{namespace: p.Namespace, name: p.Name, uid: p.UID},
	}
}

func countEvents(t *testing.T, rec record.EventRecorder, prefix string) int {
	t.Helper()
	fakeRec, ok := rec.(*record.FakeRecorder)
	if !ok || fakeRec == nil || fakeRec.Events == nil {
		t.Fatal("missing fake event recorder")
	}
	total := len(fakeRec.Events)
	matched := 0
	for i := 0; i < total; i++ {
		if strings.HasPrefix(<-fakeRec.Events, prefix) {
			matched++
		}
	}
	return matched
}

func installContentionReactors(f testFixture, operation string) {
	f.client.PrependReactor("create", "persistentvolumeclaims", func(a ktesting.Action) (bool, runtime.Object, error) {
		claim := a.(ktesting.CreateAction).GetObject().(*v1.PersistentVolumeClaim).DeepCopy()
		claim.UID = "claim1"
		claim.Status.Phase = v1.ClaimPending
		if err := f.client.Tracker().Create(a.GetResource(), claim, f.key.namespace); err != nil {
			return true, nil, err
		}
		switch operation {
		case "timeout":
			return true, nil, apierrors.NewTimeoutError("response lost", 0)
		case "already exists":
			return true, nil, apierrors.NewAlreadyExists(a.GetResource().GroupResource(), claim.Name)
		default:
			return true, claim, nil
		}
	})
	conflict := operation == "patch conflict"
	f.client.PrependReactor("patch", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		if conflict {
			conflict = false
			return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), f.key.name, fmt.Errorf("raced"))
		}
		return false, nil, nil
	})
}

func runContentionFirstPass(t *testing.T, ctx context.Context, f testFixture, operation string) {
	t.Helper()
	if operation == "two replicas" {
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() { defer wg.Done(); _ = f.ctrl.reconcile(ctx, f.key) }()
		}
		wg.Wait()
		return
	}
	err := f.ctrl.reconcile(ctx, f.key)
	wantErr := operation != "already exists"
	if (err != nil) != wantErr {
		t.Fatalf("first reconcile: %v", err)
	}
}

func TestReleasePendingClaimUnderContention(t *testing.T) {
	for _, operation := range []string{"two replicas", "timeout", "already exists", "patch conflict"} {
		t.Run(operation, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			installContentionReactors(f, operation)
			runContentionFirstPass(t, ctx, f, operation)
			if err := f.ctrl.reconcile(ctx, f.key); err != nil {
				t.Fatal(err)
			}
			got, err := f.client.CoreV1().Pods(f.key.namespace).Get(ctx, f.key.name, metav1.GetOptions{})
			if err != nil || got.Annotations[rootfs.AnnotationPVCUID] != "claim1" ||
				len(got.Spec.SchedulingGates) != 1 || got.Spec.SchedulingGates[0] != f.pod.Spec.SchedulingGates[0] {
				t.Fatalf("release: %v %#v", err, got)
			}
			if countEvents(t, f.ctrl.events, "Normal AutoPVCCreated") != 1 {
				t.Fatal("expected exactly one successful release event")
			}
			claims, _ := f.client.CoreV1().PersistentVolumeClaims(f.key.namespace).List(ctx, metav1.ListOptions{})
			if len(claims.Items) != 1 || rootfs.CheckPodClaim(f.pod, &claims.Items[0]) != nil {
				t.Fatalf("claims: %+v", claims.Items)
			}
		})
	}
}

func TestRejectConflicts(t *testing.T) {
	for name, change := range map[string]func(*v1.PersistentVolumeClaim){
		"foreign":        func(c *v1.PersistentVolumeClaim) { c.Labels = nil },
		"deleting":       func(c *v1.PersistentVolumeClaim) { now := metav1.Now(); c.DeletionTimestamp = &now },
		"external owner": func(c *v1.PersistentVolumeClaim) { c.OwnerReferences = []metav1.OwnerReference{{Name: "other"}} },
		"lost":           func(c *v1.PersistentVolumeClaim) { c.Status.Phase = v1.ClaimLost },
		"shrink": func(c *v1.PersistentVolumeClaim) {
			c.Spec.Resources.Requests[v1.ResourceStorage] = resource.MustParse("1Mi")
		},
		"other PV owner": func(c *v1.PersistentVolumeClaim) { c.Spec.VolumeName = "disk"; c.Status.Phase = v1.ClaimBound },
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			claim := rootfs.NewAutoClaim(f.pod, resource.MustParse("1Gi"))
			claim.UID = "claim"
			change(claim)
			if err := f.client.Tracker().Add(claim); err != nil {
				t.Fatal(err)
			}
			pv := &v1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "disk"},
				Spec: v1.PersistentVolumeSpec{
					ClaimRef: &v1.ObjectReference{Namespace: f.pod.Namespace, Name: claim.Name, UID: "another"},
				},
			}
			if err := f.client.Tracker().Add(pv); err != nil {
				t.Fatal(err)
			}
			if err := f.ctrl.reconcile(t.Context(), f.key); err == nil {
				t.Fatal("conflict accepted")
			}
			for _, a := range f.client.Actions() {
				if a.GetVerb() != "get" {
					t.Fatalf("mutated conflict: %v", a)
				}
			}
		})
	}
}

func TestReplacementAndDisabled(t *testing.T) {
	f := setup(t)
	Run(context.Background(), f.client, config.Default)
	if len(f.client.Actions()) != 0 {
		t.Fatal("disabled controller accessed API")
	}
	f.key.uid = "previous"
	if err := f.ctrl.reconcile(t.Context(), f.key); err != nil || len(f.client.Actions()) != 1 {
		t.Fatal("reconciled replacement")
	}
}

func TestRetainedExpandedClaimAndNameReuse(t *testing.T) {
	f := setup(t)
	first := f.pod.DeepCopy()
	first.UID = "previous"
	claim := rootfs.NewAutoClaim(first, resource.MustParse("1Gi"))
	claim.UID = "old-claim"
	claim.Spec.Resources.Requests[v1.ResourceStorage] = resource.MustParse("2Gi")
	claim.Spec.VolumeName = "retained"
	claim.Status.Phase = v1.ClaimBound
	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "retained"},
		Spec: v1.PersistentVolumeSpec{
			ClaimRef: &v1.ObjectReference{Namespace: f.pod.Namespace, Name: claim.Name, UID: claim.UID},
		},
	}
	for _, o := range []runtime.Object{pv, claim} {
		if err := f.client.Tracker().Add(o); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.ctrl.reconcile(t.Context(), f.key); err != nil {
		t.Fatal(err)
	}
	if countEvents(t, f.ctrl.events, "Normal AutoPVCReused") != 1 {
		t.Fatal("expected retained PVC event")
	}
	for _, a := range f.client.Actions() {
		if a.GetResource().Resource == "persistentvolumeclaims" && a.GetVerb() != "get" {
			t.Fatalf("retained claim changed: %v", a)
		}
	}
}

func mutateCatalogForReleaseTest(t *testing.T, cfg *config.Config, change string) {
	t.Helper()
	switch change {
	case "missing route":
		cfg.RuntimeCatalog.Routes = nil
	case "new digest":
		cfg.RuntimeCatalog.Adapters[0].ClusterDigest = "second"
	case "new version":
		cfg.MutationVersion = "next"
	case "discovery disabled":
		cfg.RuntimeAdapterCutover = false
	default:
		t.Fatalf("unexpected catalog change %q", change)
	}
}

func TestReleaseKeepsAdmittedRoute(t *testing.T) {
	for _, change := range []string{"missing route", "new digest", "new version", "discovery disabled"} {
		t.Run(change, func(t *testing.T) {
			f := setup(t, func(cfg *config.Config) {
				cfg.RuntimeAdapterCutover = true
				cfg.RuntimeCatalog = config.RuntimeCatalog{
					FormatVersion: config.RuntimeCatalogFormatVersion,
					Adapters:      []config.CatalogRuntimeAdapter{{ID: "runc", ClusterDigest: "first"}},
					Routes:        []config.RuntimeAdapterRoute{{AdapterID: "runc", RootfsRuntimeClass: "persistent-rootfs-runc"}},
				}
			})
			cfg := f.ctrl.current()
			if err := webhook.ValidateAutoPod(f.pod, cfg); err != nil {
				t.Fatal(err)
			}
			mutateCatalogForReleaseTest(t, &cfg, change)
			f.ctrl.current = func() config.Config { return cfg }
			if webhook.ValidateAutoPod(f.pod, cfg) == nil {
				t.Fatal("CREATE accepted stale evidence")
			}
			if _, err := webhook.MutatePod(f.pod.DeepCopy(), cfg); err == nil {
				t.Fatal("reinvocation accepted stale evidence")
			}
			claim := rootfs.NewAutoClaim(f.pod, resource.MustParse("10Gi"))
			claim.UID = "disk"
			if err := f.client.Tracker().Add(claim); err != nil {
				t.Fatal(err)
			}
			if err := f.ctrl.reconcile(t.Context(), f.key); err != nil {
				t.Fatal(err)
			}
			assertAdmittedRouteReleased(t, f)
		})
	}
}

func assertAdmittedRouteReleased(t *testing.T, f testFixture) {
	t.Helper()
	got, err := f.client.CoreV1().Pods(f.pod.Namespace).Get(t.Context(), f.pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rootfs.GateIndex(got) >= 0 || got.Annotations[rootfs.AnnotationPVCUID] != "disk" ||
		got.Annotations[rootfs.AnnotationRuntimeAdapterConfigHash] != "first" ||
		got.Annotations[rootfs.AnnotationMutated] != f.pod.Annotations[rootfs.AnnotationMutated] {
		t.Fatalf("unexpected release: %v %v", got.Annotations, got.Spec.SchedulingGates)
	}
	if countEvents(t, f.ctrl.events, "Normal AutoPVCCreated") != 1 {
		t.Fatal("expected only the release event")
	}
}

func TestReleaseRechecksPolicyAndHandlesPodDeletion(t *testing.T) {
	for _, change := range []string{"policy before create", "policy before patch", "deleted during patch"} {
		t.Run(change, func(t *testing.T) {
			f := setup(t)
			cfg := f.ctrl.current()
			reads := 0
			f.ctrl.current = func() config.Config {
				reads++
				if change == "policy before create" || (change == "policy before patch" && reads == 2) {
					cfg.StoragePolicy.Allowlist = nil
				}
				return cfg
			}
			claim := rootfs.NewAutoClaim(f.pod, resource.MustParse("10Gi"))
			claim.UID = "disk"
			if err := f.client.Tracker().Add(claim); err != nil {
				t.Fatal(err)
			}
			patched := false
			f.client.PrependReactor("patch", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
				patched = true
				return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), f.key.name)
			})
			err := f.ctrl.reconcile(t.Context(), f.key)
			if change == "deleted during patch" {
				if err != nil || !patched || countEvents(t, f.ctrl.events, "") != 0 {
					t.Fatalf("unexpected retry or event on deletion: %v", err)
				}
			} else {
				if err == nil || patched || (change == "policy before create" && len(f.client.Actions()) != 1) {
					t.Fatalf("policy not enforced: %v %v", err, f.client.Actions())
				}
			}
		})
	}
}
