// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package autopvc

import (
	"context"
	"log"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
)

const claimIndex = "expectedClaim"

func Run(ctx context.Context, client kubernetes.Interface, current func() config.Config) {
	policy := current().StoragePolicy.AutoPVC
	if !policy.Enabled || len(policy.Namespaces) == 0 {
		return
	}
	// A cancelable parent would shut down the broadcaster before in-flight
	// reconciles have finished publishing their last events.
	broadcaster := record.NewBroadcaster(record.WithContext(context.WithoutCancel(ctx)))
	defer broadcaster.Shutdown()
	broadcaster.StartRecordingToSink(&typed.EventSinkImpl{Interface: client.CoreV1().Events("")})
	c := controller{client: client, current: current, events: broadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: "persistent-rootfs-controller"})}
	q := workqueue.NewTypedRateLimitingQueue(workqueue.NewTypedItemExponentialFailureRateLimiter[key](time.Second, time.Minute))
	var group wait.Group
	seen := map[string]bool{}
	for _, ns := range policy.Namespaces {
		if seen[ns] {
			continue
		}
		seen[ns] = true
		sources, err := namespaceInformers(client, ns, q)
		if err != nil {
			log.Printf("autoPVC watch %s: %v", ns, err)
			continue
		}
		for _, source := range sources {
			group.StartWithChannel(ctx.Done(), source.Run)
		}
	}
	for range 2 {
		group.Start(func() { c.runWorker(ctx, q) })
	}
	<-ctx.Done()
	q.ShutDown()
	group.Wait()
}

func (c *controller) runWorker(ctx context.Context, q workqueue.TypedRateLimitingInterface[key]) {
	for ctx.Err() == nil {
		item, stop := q.Get()
		if stop {
			return
		}
		if err := c.reconcile(ctx, item); err != nil && ctx.Err() == nil {
			log.Printf("autoPVC reconcile %s/%s: %v", item.namespace, item.name, err)
			q.AddRateLimited(item)
		} else {
			q.Forget(item)
		}
		q.Done(item)
	}
}

func stripObjectMeta(m metav1.ObjectMeta) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: m.Name, Namespace: m.Namespace, UID: m.UID, ResourceVersion: m.ResourceVersion}
}

func transformPod(o any) (any, error) {
	p := o.(*v1.Pod)
	meta := stripObjectMeta(p.ObjectMeta)
	meta.DeletionTimestamp = p.DeletionTimestamp
	if uid, ok := p.Annotations[rootfs.AnnotationPVCUID]; ok {
		meta.Annotations = map[string]string{rootfs.AnnotationPVCUID: uid}
	}
	return &v1.Pod{
		ObjectMeta: meta,
		Spec:       v1.PodSpec{SchedulingGates: p.Spec.SchedulingGates},
		Status:     v1.PodStatus{Phase: p.Status.Phase},
	}, nil
}

func transformClaim(o any) (any, error) {
	return &v1.PersistentVolumeClaim{ObjectMeta: stripObjectMeta(o.(*v1.PersistentVolumeClaim).ObjectMeta)}, nil
}

// Keep only enqueue and index fields. No cached object is used for writes.
func namespaceInformers(client kubernetes.Interface, ns string, q workqueue.TypedRateLimitingInterface[key]) ([]cache.SharedIndexInformer, error) {
	index := func(obj any) ([]string, error) {
		p := obj.(*v1.Pod)
		if !waiting(p) {
			return nil, nil
		}
		return []string{ns + "/" + rootfs.AutoClaimName(ns, p.Name)}, nil
	}
	pods := informers.NewFilteredPodInformer(client, ns, 0, cache.Indexers{claimIndex: index}, nil)
	claims := informers.NewFilteredPersistentVolumeClaimInformer(client, ns, 0, nil, nil)
	if err := pods.SetTransform(transformPod); err != nil {
		return nil, err
	}
	if err := claims.SetTransform(transformClaim); err != nil {
		return nil, err
	}
	enqueue := func(obj any) {
		if p, ok := obj.(*v1.Pod); ok && waiting(p) {
			q.Add(key{namespace: p.Namespace, name: p.Name, uid: p.UID})
		}
	}
	wake := func(obj any) {
		wakeWaitingPods(pods, obj, enqueue)
	}
	// Deleted Pods cannot be released. Deleted PVCs can unblock a conflict.
	if _, err := pods.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: enqueue, UpdateFunc: func(_, obj any) { enqueue(obj) },
	}); err != nil {
		return nil, err
	}
	if _, err := claims.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: wake, UpdateFunc: func(_, obj any) { wake(obj) }, DeleteFunc: wake,
	}); err != nil {
		return nil, err
	}
	return []cache.SharedIndexInformer{pods, claims}, nil
}

func wakeWaitingPods(pods cache.SharedIndexInformer, obj any, enqueue func(any)) {
	name, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		return
	}
	matches, err := pods.GetIndexer().ByIndex(claimIndex, name)
	if err != nil {
		log.Printf("autoPVC index: %v", err)
		return
	}
	for _, p := range matches {
		enqueue(p)
	}
}
