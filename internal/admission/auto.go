// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package admission

import (
	"encoding/json"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	v1 "k8s.io/api/core/v1"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
	"gitcode.com/openFuyao/rootpv/internal/webhook"
)

func checkIdentity(req *admissionv1.AdmissionRequest, namespace *string, name string) error {
	if req.Namespace == "" || *namespace != "" && *namespace != req.Namespace || req.Name != "" && name != "" && name != req.Name {
		return fmt.Errorf("object namespace or name disagrees with admission request")
	}
	*namespace = req.Namespace
	return nil
}

func validatePodRequest(req *admissionv1.AdmissionRequest, p *v1.Pod, cfg config.Config) error {
	if req.Operation == admissionv1.Update {
		var old v1.Pod
		if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
			return fmt.Errorf("decode old Pod: %w", err)
		}
		if rootfs.AutoPod(p) || rootfs.AutoPod(&old) {
			if err := checkIdentity(req, &p.Namespace, p.Name); err != nil {
				return err
			}
			if err := checkIdentity(req, &old.Namespace, old.Name); err != nil {
				return err
			}
			if old.Name != p.Name || old.UID != p.UID {
				return fmt.Errorf("automatic Pod identity changed")
			}
			return webhook.ValidateAutoUpdate(&old, p, req.UserInfo.Username, cfg.ControllerUser)
		}
	}
	if rootfs.AutoPod(p) {
		if err := checkIdentity(req, &p.Namespace, p.Name); err != nil {
			return err
		}
	}
	return webhook.ValidatePod(p, cfg)
}

// encoding/json preserves absent/null arrays as nil and [] as a non-nil
// slice. Keep that distinction from the original request, even for empty arrays.
func appendItems[T any](ops []patchOperation, path string, before, after []T) []patchOperation {
	if len(before) >= len(after) {
		return ops
	}
	if before == nil {
		return append(ops, patchOperation{Op: "add", Path: path, Value: after})
	}
	for i := len(before); i < len(after); i++ {
		ops = append(ops, patchOperation{Op: "add", Path: path + "/-", Value: after[i]})
	}
	return ops
}

func autoPatch(ops []patchOperation, old, p *v1.Pod) []patchOperation {
	ops = appendItems(ops, "/spec/volumes", old.Spec.Volumes, p.Spec.Volumes)
	ops = appendItems(ops, "/spec/schedulingGates", old.Spec.SchedulingGates, p.Spec.SchedulingGates)
	for i, c := range p.Spec.Containers {
		prefix := fmt.Sprintf("/spec/containers/%d/", i)
		ops = appendItems(ops, prefix+"env", old.Spec.Containers[i].Env, c.Env)
		ops = appendItems(ops, prefix+"volumeMounts", old.Spec.Containers[i].VolumeMounts, c.VolumeMounts)
	}
	return ops
}

func HandleValidatePVC(req *admissionv1.AdmissionRequest, cfg config.Config) *admissionv1.AdmissionResponse {
	if req == nil {
		return deny("", fmt.Errorf("admission request is nil"))
	}
	var c v1.PersistentVolumeClaim
	if err := json.Unmarshal(req.Object.Raw, &c); err != nil {
		return deny(req.UID, err)
	}
	if err := checkIdentity(req, &c.Namespace, c.Name); err != nil {
		return deny(req.UID, err)
	}
	if err := validateClaim(req, cfg, &c); err != nil {
		return deny(req.UID, err)
	}
	return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
}

func validateClaim(req *admissionv1.AdmissionRequest, cfg config.Config, c *v1.PersistentVolumeClaim) error {
	_, managed := c.Labels[rootfs.AutoPVCLabel]
	switch req.Operation {
	case admissionv1.Create:
		if !managed {
			return nil
		}
		if cfg.ControllerUser == "" || req.UserInfo.Username != cfg.ControllerUser {
			return fmt.Errorf("reserved automatic PVC label")
		}
		if err := rootfs.ValidateAutoClaim(c, true); err != nil {
			return err
		}
		return cfg.AuthorizeAutoPVC(c.Namespace, *c.Spec.StorageClassName)
	case admissionv1.Update:
		var old v1.PersistentVolumeClaim
		if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
			return err
		}
		return webhook.ValidateAutoClaimUpdate(&old, c)
	default:
		return fmt.Errorf("unexpected PVC admission operation %q", req.Operation)
	}
}
