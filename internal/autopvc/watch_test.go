// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package autopvc

import (
	"context"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"gitcode.com/openFuyao/rootpv/internal/rootfs"
)

func startTestInformers(t *testing.T, ctx context.Context, client *fake.Clientset, ns string, q workqueue.TypedRateLimitingInterface[key]) ([]cache.SharedIndexInformer, func()) {
	t.Helper()
	sources, err := namespaceInformers(client, ns, q)
	if err != nil {
		t.Fatal(err)
	}
	var group wait.Group
	for _, src := range sources {
		group.StartWithChannel(ctx.Done(), src.Run)
	}
	if !cache.WaitForCacheSync(ctx.Done(), sources[0].HasSynced, sources[1].HasSynced) {
		t.Fatal("initial sync failed")
	}
	return sources, func() { q.ShutDown(); group.Wait() }
}

func expectQueuedKey(t *testing.T, ctx context.Context, q workqueue.TypedRateLimitingInterface[key], want key) {
	t.Helper()
	if err := wait.PollUntilContextCancel(ctx, time.Millisecond, true, func(context.Context) (bool, error) { return q.Len() > 0, nil }); err != nil {
		t.Fatalf("waiting for %v: %v", want, err)
	}
	got, stop := q.Get()
	q.Done(got)
	if stop || got != want {
		t.Fatalf("queued %v, want %v", got, want)
	}
}

func seedNonActionablePods(t *testing.T, ctx context.Context, client *fake.Clientset, ns string, pod *v1.Pod) {
	t.Helper()
	pods := client.CoreV1().Pods(ns)
	for name, change := range map[string]func(*v1.Pod){
		"deleting": func(p *v1.Pod) {
			now := metav1.Now()
			p.DeletionTimestamp = &now
			p.Finalizers = []string{"example.org/keep"}
		},
		"failed":    func(p *v1.Pod) { p.Status.Phase = v1.PodFailed },
		"succeeded": func(p *v1.Pod) { p.Status.Phase = v1.PodSucceeded },
		"released":  func(p *v1.Pod) { p.Annotations[rootfs.AnnotationPVCUID] = "disk" },
		"empty-uid": func(p *v1.Pod) { p.Annotations[rootfs.AnnotationPVCUID] = "" },
	} {
		p := pod.DeepCopy()
		p.Name, p.UID = name, types.UID(name)
		change(p)
		if _, err := pods.Create(ctx, p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWaitingPodIndexAndEvents(t *testing.T) {
	f := setup(t)
	pod, k := f.pod, f.key
	client := fake.NewSimpleClientset()
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[key]())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	sources, stop := startTestInformers(t, ctx, client, k.namespace, q)
	defer func() { cancel(); stop() }()

	seedNonActionablePods(t, ctx, client, k.namespace, pod)
	pods := client.CoreV1().Pods(k.namespace)
	// The handler delivers these Pod events in order. Only the last is actionable.
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectQueuedKey(t, ctx, q, k)

	claim := &v1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: k.namespace, Name: rootfs.AutoClaimName(k.namespace, k.name)}}
	index := sources[0].GetIndexer().ListIndexFuncValues(claimIndex)
	if len(index) != 1 || index[0] != k.namespace+"/"+claim.Name {
		t.Fatalf("unexpected index: %v", index)
	}
	claims := client.CoreV1().PersistentVolumeClaims(k.namespace)
	if _, err := claims.Create(ctx, claim, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectQueuedKey(t, ctx, q, k)
	if err := claims.Delete(ctx, claim.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	expectQueuedKey(t, ctx, q, k)
	if err := pods.Delete(ctx, k.name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	next := pod.DeepCopy()
	next.Name, next.UID = "next", "pod2"
	if _, err := pods.Create(ctx, next, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectQueuedKey(t, ctx, q, key{namespace: k.namespace, name: next.Name, uid: next.UID})
}

func TestRunWaitsForInFlightReconcile(t *testing.T) {
	f := setup(t)
	c, client := f.ctrl, f.client
	entered, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	client.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		close(entered)
		<-release
		return true, nil, context.Canceled
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { defer close(stopped); Run(ctx, client, c.current) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("worker did not start")
	}
	cancel()
	select {
	case <-stopped:
		t.Error("controller exited before its worker")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("controller did not exit")
	}
}
