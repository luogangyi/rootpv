// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package node

import (
	"context"
	"fmt"
	"strings"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"gitcode.com/openFuyao/rootpv/internal/rootfs"
	"gitcode.com/openFuyao/rootpv/internal/rootfsd"
)

func (r *pvcResolver) reportMismatch(p *v1.Pod, err error) {
	if r != nil && r.events != nil {
		r.events.Event(p, v1.EventTypeWarning, "AutoPVCBindingMismatch", err.Error())
	}
}

func validateAutoSpecs(name string, specs []rootfs.ContainerRootfsSpec) error {
	for _, s := range specs {
		if s.VolumeName != rootfs.AutoVolume || s.PVCName != name || s.Path != "containers/"+s.ContainerName || s.BaseImagePolicy != rootfs.BaseImagePolicyStrict {
			return fmt.Errorf("unexpected rootfs target for automatic PVC %s", name)
		}
	}
	return nil
}

func (r *pvcResolver) makeAutoVerifier(ref *v1.Pod, key, name, id, pv string) func(context.Context) error {
	return func(ctx context.Context) error {
		current, err := r.verifyClaim(ctx, ref, name, id)
		if err == nil && current != pv {
			err = fmt.Errorf("PVC %s changed PV from %s to %s", name, pv, current)
		}
		if err != nil {
			r.mu.Lock()
			delete(r.entries, key)
			r.mu.Unlock()
			r.reportMismatch(ref, err)
		}
		return err
	}
}

func (r *pvcResolver) resolveAuto(ctx context.Context, p *v1.Pod, specs []rootfs.ContainerRootfsSpec) (*rootfsd.AutoBinding, error) {
	id := p.Annotations[rootfs.AnnotationPVCUID]
	if r == nil || p.UID == "" || rootfs.GateIndex(p) >= 0 || strings.TrimSpace(id) == "" || len(specs) == 0 {
		return nil, fmt.Errorf("automatic PVC not released or no verifier available")
	}
	name := rootfs.AutoClaimName(p.Namespace, p.Name)
	if err := validateAutoSpecs(name, specs); err != nil {
		return nil, err
	}
	key := pvcCacheKey(string(p.UID), p.Namespace, name) + "/" + id
	pv, ok := r.cached(key)
	if !ok {
		var err error
		pv, err = r.verifyClaim(ctx, p, name, id)
		if err != nil {
			return nil, err
		}
		r.store(key, pv)
	}
	// Retain just the fields required for live checks and Event references.
	ref := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace, UID: p.UID, Annotations: map[string]string{
		rootfs.AnnotationStorageClass: p.Annotations[rootfs.AnnotationStorageClass]}}}
	return &rootfsd.AutoBinding{
		PVCName:        name,
		ExpectedPVCUID: id,
		ExpectedPVName: pv,
		Verify:         r.makeAutoVerifier(ref, key, name, id, pv),
	}, nil
}

func (r *pvcResolver) verifyClaim(ctx context.Context, p *v1.Pod, name, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, pvcLookupTimeout)
	defer cancel()
	api := r.client.CoreV1()
	c, err := api.PersistentVolumeClaims(p.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if err := rootfs.CheckPodClaim(p, c); err != nil {
		return "", err
	}
	if string(c.UID) != id || c.Status.Phase != v1.ClaimBound {
		return "", fmt.Errorf("PVC %s UID mismatch or not Bound", name)
	}
	pv, err := api.PersistentVolumes().Get(ctx, c.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if err := rootfs.CheckPV(c, pv); err != nil {
		return "", err
	}
	return pv.Name, nil
}
