// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package webhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	v1 "k8s.io/api/core/v1"
	strictjson "sigs.k8s.io/json"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
)

var simpleKeys = []string{rootfs.AnnotationContainer, rootfs.AnnotationVolume, rootfs.AnnotationPath, rootfs.AnnotationBaseImagePolicy, rootfs.AnnotationQuota}
var adapterKeys = []string{
	rootfs.AnnotationRuntimeAdapterID, rootfs.AnnotationRuntimeAdapterMode, rootfs.AnnotationRuntimeAdapterConfigHash,
}
var routeKeys = append([]string{
	rootfs.AnnotationWrapperEnabled, rootfs.AnnotationMutated, rootfs.AnnotationConfigHash,
	rootfs.AnnotationOriginalRuntimeClass, rootfs.AnnotationEffectiveRuntimeClass,
}, adapterKeys...)

// Only selection and the two fixed policies are public inputs. In particular,
// a supplied path or volumeName must be rejected even if empty.
type selection struct {
	ContainerName string          `json:"containerName"`
	Mode          json.RawMessage `json:"mode"`
	Policy        json.RawMessage `json:"baseImagePolicy"`
}

func parseAutoSpecTargets(a map[string]string, raw string) ([]string, error) {
	if err := forbidKeys(a, simpleKeys); err != nil {
		return nil, fmt.Errorf("rootfs.spec: %w", err)
	}
	var entries []selection
	// Use Kubernetes' case-sensitive decoder and reject duplicate keys as
	// well as unknown fields and trailing JSON.
	issues, err := strictjson.UnmarshalStrict([]byte(raw), &entries)
	if err == nil {
		err = errors.Join(issues...)
	}
	if err != nil {
		return nil, fmt.Errorf("rootfs.spec: %w", err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("rootfs.spec must be one nonempty array")
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !optionalValue(entry.Mode, rootfs.DefaultMode) || !optionalValue(entry.Policy, rootfs.BaseImagePolicyStrict) {
			return nil, fmt.Errorf("rootfs.spec only supports overlay-upper and Strict")
		}
		names = append(names, entry.ContainerName)
	}
	return names, nil
}

func selectTargets(p *v1.Pod) ([]string, bool, error) {
	a := p.Annotations
	names := rootfs.PodContainerNames(p)
	raw, list := a[rootfs.AnnotationSpec]
	if list {
		var err error
		names, err = parseAutoSpecTargets(a, raw)
		if err != nil {
			return nil, false, err
		}
	} else {
		if policy, ok := a[rootfs.AnnotationBaseImagePolicy]; ok && policy != rootfs.BaseImagePolicyStrict {
			return nil, false, fmt.Errorf("rootfs-base-image-policy must be Strict")
		}
		if name, ok := a[rootfs.AnnotationContainer]; ok {
			names = []string{name}
		}
	}
	slices.Sort(names)
	if err := checkNames(p, names); err != nil {
		return nil, false, err
	}
	return names, list || len(names) > 1, nil
}

func optionalValue(raw json.RawMessage, allowed string) bool {
	if raw == nil {
		return true
	}
	var value string
	return json.Unmarshal(raw, &value) == nil && value == allowed
}

func checkNames(p *v1.Pod, names []string) error {
	if len(names) == 0 {
		return fmt.Errorf("autoPVC requires a target container")
	}
	allowed := rootfs.PodContainerNames(p)
	for i, name := range names {
		if name == "" || !slices.Contains(allowed, name) || i > 0 && names[i-1] == name {
			return fmt.Errorf("unknown or duplicate rootfs container %q", name)
		}
	}
	return nil
}

func forbidKeys(a map[string]string, keys []string) error {
	for _, key := range keys {
		if _, ok := a[key]; ok {
			return fmt.Errorf("%s cannot be supplied with rootfs-storage-class", key)
		}
	}
	return nil
}

func autoSpecs(names []string) []rootfs.ContainerRootfsSpec {
	specs := make([]rootfs.ContainerRootfsSpec, len(names))
	for i, name := range names {
		specs[i] = rootfs.ContainerRootfsSpec{ContainerName: name, VolumeName: rootfs.AutoVolume, Path: "containers/" + name, Mode: rootfs.DefaultMode, BaseImagePolicy: rootfs.BaseImagePolicyStrict}
	}
	return specs
}

func setTargets(a map[string]string, names []string, list bool) error {
	if a == nil {
		return fmt.Errorf("pod annotations map is nil")
	}
	specs := autoSpecs(names)
	if list {
		raw, err := json.Marshal(specs)
		if err != nil {
			return err
		}
		delete(a, rootfs.AnnotationBaseImagePolicy)
		a[rootfs.AnnotationSpec] = string(raw)
	} else {
		a[rootfs.AnnotationContainer] = specs[0].ContainerName
		a[rootfs.AnnotationVolume] = specs[0].VolumeName
		a[rootfs.AnnotationPath] = specs[0].Path
		a[rootfs.AnnotationBaseImagePolicy] = specs[0].BaseImagePolicy
	}
	return nil
}

func autoVolume(p *v1.Pod) v1.Volume {
	return v1.Volume{Name: rootfs.AutoVolume, VolumeSource: v1.VolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
		ClaimName: rootfs.AutoClaimName(p.Namespace, p.Name)}}}
}

func checkAutoRequest(p *v1.Pod, cfg config.Config) error {
	if p.Name == "" || p.Namespace == "" {
		return fmt.Errorf("rootfs-storage-class requires a stable Pod name and namespace; generateName alone is unsupported")
	}
	if p.Spec.NodeName != "" || p.Spec.SchedulerName != "" && p.Spec.SchedulerName != v1.DefaultSchedulerName {
		return fmt.Errorf("autoPVC requires default-scheduler and no nodeName")
	}
	if _, ok := p.Annotations[rootfs.AnnotationPVCUID]; ok {
		return fmt.Errorf("rootfs-pvc-uid is reserved for the controller")
	}
	_, normalized := p.Annotations[rootfs.AnnotationMutated]
	for key := range protectedAnnotations(p.Annotations) {
		switch key {
		case rootfs.AnnotationStorageClass, rootfs.AnnotationEnabled, rootfs.AnnotationContainer,
			rootfs.AnnotationBaseImagePolicy, rootfs.AnnotationSpec:
			continue
		default:
			if normalized && isNormalizedKey(key) {
				continue
			}
			return fmt.Errorf("%s cannot be supplied with rootfs-storage-class", key)
		}
	}
	return cfg.AuthorizeAutoPVC(p.Namespace, p.Annotations[rootfs.AnnotationStorageClass])
}

func isNormalizedKey(key string) bool {
	return key == rootfs.AnnotationVolume || key == rootfs.AnnotationPath || slices.Contains(routeKeys, key)
}

func mutateAutoPod(p *v1.Pod, cfg config.Config) (bool, error) {
	a := p.Annotations
	// AdmissionReview has no reinvocation bit. A marked object must already
	// match the entire canonical state, never repair partial user input.
	if _, ok := a[rootfs.AnnotationMutated]; ok {
		return false, ValidateAutoPod(p, cfg)
	}
	if err := checkAutoRequest(p, cfg); err != nil {
		return false, err
	}
	if enabled, ok := a[rootfs.AnnotationEnabled]; ok && enabled != "true" {
		return false, fmt.Errorf("persistent-rootfs must be true with rootfs-storage-class")
	}
	names, list, err := selectTargets(p)
	if err != nil {
		return false, err
	}
	if err := checkAutoLayout(p, names, false); err != nil {
		return false, err
	}
	if err := setTargets(a, names, list); err != nil {
		return false, err
	}
	a[rootfs.AnnotationEnabled] = "true"
	p.Spec.Volumes = append(p.Spec.Volumes, autoVolume(p))
	p.Spec.SchedulingGates = append(p.Spec.SchedulingGates, v1.PodSchedulingGate{Name: rootfs.AutoPVCGate})
	return mutateConfiguredPod(p, cfg)
}
