// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package webhook

import (
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
)

func countAutoVolumes(p *v1.Pod, expected v1.Volume) (int, error) {
	volumes := 0
	for _, v := range p.Spec.Volumes {
		if v.Name == rootfs.AutoVolume {
			volumes++
			if !reflect.DeepEqual(v, expected) {
				return 0, fmt.Errorf("invalid rootpv-auto volume")
			}
			continue
		}
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == expected.PersistentVolumeClaim.ClaimName {
			return 0, fmt.Errorf("volume %q duplicates automatic claim", v.Name)
		}
	}
	return volumes, nil
}

func checkAutoLayout(p *v1.Pod, names []string, normalized bool) error {
	volumes, err := countAutoVolumes(p, autoVolume(p))
	if err != nil {
		return err
	}
	gates := gateCount(p)
	want := 0
	if normalized {
		want = 1
	}
	if gates != want || volumes != want {
		return fmt.Errorf("expected %d automatic PVC volumes and scheduling gates", want)
	}
	return checkAutoContainers(p, names, normalized)
}

func checkAutoContainers(p *v1.Pod, names []string, normalized bool) error {
	for _, c := range p.Spec.Containers {
		if err := checkAutoContainer(c, slices.Contains(names, c.Name), normalized); err != nil {
			return err
		}
	}
	for _, c := range p.Spec.InitContainers {
		if err := checkAutoContainer(c, false, normalized); err != nil {
			return err
		}
	}
	return nil
}

func checkAutoContainer(c v1.Container, target, normalized bool) error {
	for _, d := range c.VolumeDevices {
		if d.Name == rootfs.AutoVolume {
			return fmt.Errorf("%s uses automatic PVC as a device", c.Name)
		}
	}
	mounts, err := countAutoAnchorMounts(c, target, normalized)
	if err != nil {
		return err
	}
	if !target {
		return nil
	}
	envs, err := countAutoPodNameEnvs(c, normalized)
	if err != nil {
		return err
	}
	if normalized && (mounts != 1 || envs != 1) {
		return fmt.Errorf("expected one automatic anchor and %s in %q", PodNameEnvName, c.Name)
	}
	return nil
}

func countAutoAnchorMounts(c v1.Container, target, normalized bool) (int, error) {
	expected := v1.VolumeMount{
		Name:        rootfs.AutoVolume,
		ReadOnly:    true,
		MountPath:   AnchorMountRoot + "/" + rootfs.AutoVolume,
		SubPathExpr: ".rootpv-anchor/$(" + PodNameEnvName + ")/" + c.Name,
	}
	mounts := 0
	for _, m := range c.VolumeMounts {
		if m.Name != rootfs.AutoVolume && path.Clean(m.MountPath) != expected.MountPath {
			continue
		}
		if !target || !normalized || !reflect.DeepEqual(m, expected) {
			return 0, fmt.Errorf("invalid automatic PVC mount in %q", c.Name)
		}
		mounts++
	}
	return mounts, nil
}

func countAutoPodNameEnvs(c v1.Container, normalized bool) (int, error) {
	envs := 0
	for _, e := range c.Env {
		if e.Name != PodNameEnvName {
			continue
		}
		envs++
		if !normalized || e.Value != "" || e.ValueFrom == nil || e.ValueFrom.FieldRef == nil {
			return 0, fmt.Errorf("%s is reserved in %s", PodNameEnvName, c.Name)
		}
		ref := *e.ValueFrom.FieldRef
		if ref.FieldPath != "metadata.name" || (ref.APIVersion != "" && ref.APIVersion != "v1") ||
			!reflect.DeepEqual(*e.ValueFrom, v1.EnvVarSource{FieldRef: &ref}) {
			return 0, fmt.Errorf("invalid %s in %s", PodNameEnvName, c.Name)
		}
	}
	return envs, nil
}

// ValidateAutoStorage rechecks authorization and the immutable storage layout
// before provisioning or releasing a gated Pod. The admission-time route stays
// pinned even if a controller upgrade changes the catalog or mutation version.
func ValidateAutoStorage(p *v1.Pod, cfg config.Config) error {
	if err := checkAutoRequest(p, cfg); err != nil {
		return err
	}
	names, err := validatedAutoTargetNames(p)
	if err != nil {
		return err
	}
	if err := checkAutoLayout(p, names, true); err != nil {
		return err
	}
	expected, err := expectedAutoAnnotations(p, names)
	if err != nil {
		return err
	}
	if !maps.Equal(protectedAnnotations(p.Annotations), expected) {
		return fmt.Errorf("incomplete or inconsistent automatic PVC annotations")
	}
	return nil
}

func validatedAutoTargetNames(p *v1.Pod) ([]string, error) {
	specs, enabled, err := rootfs.ParsePodSpec(p.Annotations, rootfs.PodContainerNames(p), rootfs.PodPVCVolumes(p))
	if err != nil {
		return nil, err
	}
	if !enabled || len(specs) == 0 {
		return nil, fmt.Errorf("missing automatic rootfs targets")
	}
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.ContainerName
	}
	if err := checkNames(p, names); err != nil {
		return nil, err
	}
	return names, nil
}

func expectedAutoAnnotations(p *v1.Pod, names []string) (map[string]string, error) {
	a := p.Annotations
	if p.Spec.RuntimeClassName == nil || *p.Spec.RuntimeClassName == "" ||
		a[rootfs.AnnotationEffectiveRuntimeClass] != *p.Spec.RuntimeClassName || a[rootfs.AnnotationMutated] == "" {
		return nil, fmt.Errorf("incomplete automatic PVC runtime evidence")
	}
	digest, err := specHash(autoSpecs(names))
	if err != nil {
		return nil, err
	}
	expected := map[string]string{
		rootfs.AnnotationStorageClass:          a[rootfs.AnnotationStorageClass],
		rootfs.AnnotationEnabled:               "wrapper",
		rootfs.AnnotationWrapperEnabled:        "true",
		rootfs.AnnotationConfigHash:            digest,
		rootfs.AnnotationMutated:               a[rootfs.AnnotationMutated],
		rootfs.AnnotationOriginalRuntimeClass:  a[rootfs.AnnotationOriginalRuntimeClass],
		rootfs.AnnotationEffectiveRuntimeClass: *p.Spec.RuntimeClassName,
	}
	if err := copyAdapterAnnotations(a, expected); err != nil {
		return nil, err
	}
	_, list := a[rootfs.AnnotationSpec]
	if err := setTargets(expected, names, list); err != nil {
		return nil, err
	}
	return expected, nil
}

// Legacy admission writes no adapter annotations. A catalog-backed admission
// always writes all three, never just a subset.
func copyAdapterAnnotations(src, dst map[string]string) error {
	if _, present := src[rootfs.AnnotationRuntimeAdapterID]; !present {
		return nil
	}
	for _, key := range adapterKeys {
		if src[key] == "" {
			return fmt.Errorf("missing %s", key)
		}
		dst[key] = src[key]
	}
	return nil
}

// ValidateAutoPod is only for CREATE admission and mutating webhook reinvocation.
func ValidateAutoPod(p *v1.Pod, cfg config.Config) error {
	if err := ValidateAutoStorage(p, cfg); err != nil {
		return err
	}
	version := cfg.MutationVersion
	if version == "" {
		version = MutationVersion
	}
	if p.Annotations[rootfs.AnnotationMutated] != version {
		return fmt.Errorf("automatic PVC mutation version mismatch")
	}
	original := p.Annotations[rootfs.AnnotationOriginalRuntimeClass]
	effective, adapter, err := effectiveRuntimeAdapter(cfg, original, resourceNames(p))
	if err != nil {
		return err
	}
	if *p.Spec.RuntimeClassName != effective {
		return fmt.Errorf("automatic PVC runtime mismatch")
	}
	if !cfg.RuntimeAdapterCutover {
		return forbidKeys(p.Annotations, adapterKeys)
	}
	return validateAdapterEvidence(p.Annotations, adapter)
}

func protectedAnnotations(a map[string]string) map[string]string {
	result := map[string]string{}
	for k, v := range a {
		if k == rootfs.AnnotationSpec || k == rootfs.AnnotationEffectiveRuntimeClass || k == rootfs.AnnotationOriginalRuntimeClass ||
			strings.HasPrefix(k, "openfuyao.cn/persistent-rootfs") || strings.HasPrefix(k, "openfuyao.cn/rootfs-") || strings.HasPrefix(k, "openfuyao.cn/runtime-adapter-") {
			if k != rootfs.AnnotationPVCUID {
				result[k] = v
			}
		}
	}
	return result
}

// Empty slices and omitted fields have identical Kubernetes update semantics.
// Keep the original element comparison for nonempty slices, including pointers.
func sameSlice[T any](a, b []T) bool {
	return len(a) == 0 && len(b) == 0 || reflect.DeepEqual(a, b)
}

// ValidateAutoClaimUpdate protects the original ownership evidence. Binding,
// expansion and finalizer changes do not require a live provisioning policy.
func ValidateAutoClaimUpdate(old, c *v1.PersistentVolumeClaim) error {
	label, previous := old.Labels[rootfs.AutoPVCLabel]
	next, managed := c.Labels[rootfs.AutoPVCLabel]
	if !previous && !managed {
		return nil
	}
	if !previous || !managed || label != next || !sameSlice(old.OwnerReferences, c.OwnerReferences) {
		return fmt.Errorf("automatic PVC label and ownership are immutable")
	}
	for _, key := range []string{rootfs.AnnotationIdentity, rootfs.AnnotationInitialSize, rootfs.AnnotationCreatedForUID} {
		before, wasSet := old.Annotations[key]
		after, nowSet := c.Annotations[key]
		if wasSet != nowSet || before != after {
			return fmt.Errorf("automatic PVC annotation %s is immutable", key)
		}
	}
	return nil
}

func autoPodConfigUnchanged(old, p *v1.Pod) bool {
	if !maps.Equal(protectedAnnotations(old.Annotations), protectedAnnotations(p.Annotations)) ||
		!reflect.DeepEqual(old.Spec.RuntimeClassName, p.Spec.RuntimeClassName) || !sameSlice(old.Spec.Volumes, p.Spec.Volumes) {
		return false
	}
	return sameMounts(old.Spec.Containers, p.Spec.Containers) && sameMounts(old.Spec.InitContainers, p.Spec.InitContainers)
}

func isValidGateRelease(old, p *v1.Pod, user, controller string) bool {
	before, after := rootfs.GateIndex(old), rootfs.GateIndex(p)
	if controller == "" || user != controller || before < 0 || after >= 0 {
		return false
	}
	_, wasSet := old.Annotations[rootfs.AnnotationPVCUID]
	id := p.Annotations[rootfs.AnnotationPVCUID]
	if wasSet || strings.TrimSpace(id) == "" {
		return false
	}
	gates := slices.Delete(slices.Clone(old.Spec.SchedulingGates), before, before+1)
	return slices.Equal(gates, p.Spec.SchedulingGates)
}

// Check only immutable evidence here. A catalog or policy change must not
// prevent unrelated updates, notably removing finalizers on old Pods.
func ValidateAutoUpdate(old, p *v1.Pod, user, controller string) error {
	if !autoPodConfigUnchanged(old, p) {
		return fmt.Errorf("automatic PVC configuration is immutable")
	}
	oldID, wasSet := old.Annotations[rootfs.AnnotationPVCUID]
	id, nowSet := p.Annotations[rootfs.AnnotationPVCUID]
	before, after := rootfs.GateIndex(old), rootfs.GateIndex(p)
	sameGatePresence := (before >= 0 && after >= 0) || (before < 0 && after < 0)
	if sameGatePresence && wasSet == nowSet && oldID == id && gateCount(old) == gateCount(p) {
		return nil
	}
	if isValidGateRelease(old, p, user, controller) {
		return nil
	}
	return fmt.Errorf("only the RootPV controller may atomically release the gate and set rootfs-pvc-uid")
}

func gateCount(p *v1.Pod) int {
	count := 0
	for _, g := range p.Spec.SchedulingGates {
		if g.Name == rootfs.AutoPVCGate {
			count++
		}
	}
	return count
}

func sameMounts(a, b []v1.Container) bool {
	if len(a) != len(b) {
		return false
	}
	for i, c := range a {
		other := b[i]
		if c.Name != other.Name || !sameSlice(c.VolumeMounts, other.VolumeMounts) ||
			!sameSlice(c.VolumeDevices, other.VolumeDevices) || !sameSlice(c.Env, other.Env) {
			return false
		}
	}
	return true
}
