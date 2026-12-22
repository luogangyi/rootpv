// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

// Package autopvc provisions retained root volumes for admitted, gated Pods.
package autopvc

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
	"gitcode.com/openFuyao/rootpv/internal/webhook"
)

type controller struct {
	client  kubernetes.Interface
	current func() config.Config
	events  record.EventRecorder
}

type key struct {
	namespace, name string
	uid             types.UID
}

func waiting(p *v1.Pod) bool {
	_, released := p.Annotations[rootfs.AnnotationPVCUID]
	return p.UID != "" && p.DeletionTimestamp == nil && p.Status.Phase != v1.PodFailed && p.Status.Phase != v1.PodSucceeded &&
		rootfs.GateIndex(p) >= 0 && !released
}

func (c *controller) failEvent(p *v1.Pod, reason string, err error) error {
	c.events.Event(p, v1.EventTypeWarning, reason, err.Error())
	return err
}

func (c *controller) getWaitingPod(ctx context.Context, k key) (*v1.Pod, error) {
	p, err := c.client.CoreV1().Pods(k.namespace).Get(ctx, k.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if p.UID != k.uid || !waiting(p) {
		return nil, nil
	}
	return p, nil
}

func (c *controller) prepareClaimSize(ctx context.Context, p *v1.Pod, cfg config.Config) (resource.Quantity, error) {
	if err := webhook.ValidateAutoStorage(p, cfg); err != nil {
		return resource.Quantity{}, c.failEvent(p, "AutoPVCCreateFailed", err)
	}
	class := p.Annotations[rootfs.AnnotationStorageClass]
	sc, err := c.client.StorageV1().StorageClasses().Get(ctx, class, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && sc.DeletionTimestamp != nil) {
		return resource.Quantity{}, c.failEvent(p, "StorageClassNotFound", fmt.Errorf("StorageClass %q unavailable", class))
	}
	if err != nil {
		return resource.Quantity{}, c.failEvent(p, "AutoPVCCreateFailed", err)
	}
	size, err := resource.ParseQuantity(cfg.StoragePolicy.AutoPVC.DefaultSize)
	if err != nil || size.Sign() <= 0 {
		return resource.Quantity{}, c.failEvent(p, "AutoPVCCreateFailed", fmt.Errorf("invalid defaultSize"))
	}
	return size, nil
}

func (c *controller) releasePod(ctx context.Context, k key, claim *v1.PersistentVolumeClaim) error {
	// A fresh Pod read and conditional patch protect both same-name replacements
	// and concurrent changes to other controllers' gates.
	latest, err := c.getWaitingPod(ctx, k)
	if err != nil || latest == nil {
		return err
	}
	if err := webhook.ValidateAutoStorage(latest, c.current()); err != nil {
		return c.failEvent(latest, "AutoPVCCreateFailed", err)
	}
	if err := rootfs.CheckPodClaim(latest, claim); err != nil {
		return c.failEvent(latest, "AutoPVCConflict", err)
	}
	patch, err := releasePatch(latest, claim.UID)
	if err != nil {
		return err
	}
	if _, err = c.client.CoreV1().Pods(k.namespace).Patch(ctx, k.name, types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		if apierrors.IsForbidden(err) {
			return c.failEvent(latest, "AutoPVCCreateFailed", err)
		}
		return err
	}
	reason := "AutoPVCReused"
	if claim.Annotations[rootfs.AnnotationCreatedForUID] == string(latest.UID) {
		reason = "AutoPVCCreated"
	}
	c.events.Eventf(latest, v1.EventTypeNormal, reason, "RootPV PVC %s (UID %s)", claim.Name, claim.UID)
	return nil
}

func (c *controller) reconcile(ctx context.Context, k key) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	p, err := c.getWaitingPod(ctx, k)
	if err != nil || p == nil {
		return err
	}
	size, err := c.prepareClaimSize(ctx, p, c.current())
	if err != nil {
		return err
	}
	claim, err := c.ensureClaim(ctx, p, size)
	if err != nil {
		return c.failEvent(p, "AutoPVCCreateFailed", err)
	}
	if err := c.checkClaim(ctx, p, claim); err != nil {
		return c.failEvent(p, "AutoPVCConflict", err)
	}
	return c.releasePod(ctx, k, claim)
}

func (c *controller) ensureClaim(ctx context.Context, p *v1.Pod, size resource.Quantity) (*v1.PersistentVolumeClaim, error) {
	api := c.client.CoreV1().PersistentVolumeClaims(p.Namespace)
	desired := rootfs.NewAutoClaim(p, size)
	claim, err := api.Get(ctx, desired.Name, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		return claim, err
	}
	_, err = api.Create(ctx, desired, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	return api.Get(ctx, desired.Name, metav1.GetOptions{})
}

func (c *controller) checkClaim(ctx context.Context, p *v1.Pod, claim *v1.PersistentVolumeClaim) error {
	if err := rootfs.CheckPodClaim(p, claim); err != nil {
		return err
	}
	// WaitForFirstConsumer needs the scheduler to see a released Pod.
	if claim.Status.Phase != v1.ClaimBound {
		return nil
	}
	pv, err := c.client.CoreV1().PersistentVolumes().Get(ctx, claim.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return rootfs.CheckPV(claim, pv)
}

func releasePatch(p *v1.Pod, uid types.UID) ([]byte, error) {
	path := fmt.Sprintf("/spec/schedulingGates/%d", rootfs.GateIndex(p))
	return json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": p.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": p.ResourceVersion},
		{"op": "test", "path": path + "/name", "value": rootfs.AutoPVCGate},
		{"op": "add", "path": "/metadata/annotations/openfuyao.cn~1rootfs-pvc-uid", "value": uid},
		{"op": "remove", "path": path},
	})
}
