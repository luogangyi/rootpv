// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package rootfs

import (
	"crypto/sha256"
	"fmt"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	AnnotationStorageClass = "openfuyao.cn/rootfs-storage-class"
	AnnotationPVCUID       = "openfuyao.cn/rootfs-pvc-uid"
	AutoPVCGate            = "openfuyao.cn/rootfs-pvc-ready"
	AutoVolume             = "rootpv-auto"
	AutoPVCLabel           = "openfuyao.cn/rootfs-auto-pvc"
	AnnotationIdentity     = "openfuyao.cn/rootfs-identity"
	AnnotationInitialSize  = "openfuyao.cn/rootfs-initial-size"
	// Only for classifying the release event across replicas and retries.
	// This UID never participates in claim naming, ownership or reuse.
	AnnotationCreatedForUID = "openfuyao.cn/rootfs-created-for-uid"
)

func AutoIdentity(namespace, pod string) string { return "v1/" + namespace + "/" + pod }

func AutoClaimName(namespace, pod string) string {
	hash := sha256.Sum256([]byte(AutoIdentity(namespace, pod)))
	return fmt.Sprintf("rootpv-%x", hash[:16])
}

func AutoPod(p *v1.Pod) bool {
	_, class := p.Annotations[AnnotationStorageClass]
	_, uid := p.Annotations[AnnotationPVCUID]
	return class || uid || GateIndex(p) >= 0
}

func GateIndex(p *v1.Pod) int {
	for i, g := range p.Spec.SchedulingGates {
		if g.Name == AutoPVCGate {
			return i
		}
	}
	return -1
}

func NewAutoClaim(p *v1.Pod, size resource.Quantity) *v1.PersistentVolumeClaim {
	class := p.Annotations[AnnotationStorageClass]
	mode := v1.PersistentVolumeFilesystem
	return &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: p.Namespace, Name: AutoClaimName(p.Namespace, p.Name),
			Labels: map[string]string{AutoPVCLabel: "v1"},
			Annotations: map[string]string{
				AnnotationIdentity:      AutoIdentity(p.Namespace, p.Name),
				AnnotationInitialSize:   size.String(),
				AnnotationCreatedForUID: string(p.UID),
			},
		},
		Spec: v1.PersistentVolumeClaimSpec{StorageClassName: &class, VolumeMode: &mode,
			AccessModes: []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce},
			Resources:   v1.VolumeResourceRequirements{Requests: v1.ResourceList{v1.ResourceStorage: size}}},
	}
}

// ValidateAutoClaim checks the protected metadata and storage invariants.
// The binder may set volumeName and administrators may grow a retained claim.
func ValidateAutoClaim(c *v1.PersistentVolumeClaim, creating bool) error {
	if err := validateAutoClaimMeta(c); err != nil {
		return err
	}
	if err := validateAutoClaimSpec(c, creating); err != nil {
		return err
	}
	return validateAutoClaimSize(c, creating)
}

func validateAutoClaimMeta(c *v1.PersistentVolumeClaim) error {
	if len(validation.IsDNS1123Label(c.Namespace)) != 0 {
		return fmt.Errorf("invalid automatic PVC namespace %q", c.Namespace)
	}
	pod, ok := strings.CutPrefix(c.Annotations[AnnotationIdentity], AutoIdentity(c.Namespace, ""))
	if !ok || len(validation.IsDNS1123Subdomain(pod)) != 0 {
		return fmt.Errorf("invalid automatic PVC identity for %s", c.Name)
	}
	if c.Name != AutoClaimName(c.Namespace, pod) || c.Labels[AutoPVCLabel] != "v1" || len(c.OwnerReferences) != 0 {
		return fmt.Errorf("invalid automatic PVC identity or owner for %s", c.Name)
	}
	return nil
}

func validateAutoClaimSpec(c *v1.PersistentVolumeClaim, creating bool) error {
	s := &c.Spec
	if s.StorageClassName == nil || len(validation.IsDNS1123Subdomain(*s.StorageClassName)) > 0 {
		return fmt.Errorf("invalid automatic PVC storageClass for %s", c.Name)
	}
	if s.VolumeMode == nil || *s.VolumeMode != v1.PersistentVolumeFilesystem {
		return fmt.Errorf("invalid automatic PVC volumeMode for %s", c.Name)
	}
	if len(s.AccessModes) != 1 || s.AccessModes[0] != v1.ReadWriteOnce {
		return fmt.Errorf("invalid automatic PVC accessModes for %s", c.Name)
	}
	if s.Selector != nil || s.DataSource != nil || s.DataSourceRef != nil {
		return fmt.Errorf("invalid automatic PVC source or selector for %s", c.Name)
	}
	if creating && s.VolumeName != "" {
		return fmt.Errorf("automatic PVC %s must not preset volumeName", c.Name)
	}
	return nil
}

func validateAutoClaimSize(c *v1.PersistentVolumeClaim, creating bool) error {
	initial, err := resource.ParseQuantity(c.Annotations[AnnotationInitialSize])
	size := c.Spec.Resources.Requests.Storage()
	if err != nil || initial.Sign() <= 0 {
		return fmt.Errorf("invalid automatic PVC initial size for %s", c.Name)
	}
	if size.Cmp(initial) < 0 || (creating && size.Cmp(initial) != 0) {
		return fmt.Errorf("invalid automatic PVC requested size for %s", c.Name)
	}
	return nil
}

func CheckPodClaim(p *v1.Pod, c *v1.PersistentVolumeClaim) error {
	if err := ValidateAutoClaim(c, false); err != nil {
		return err
	}
	if c.Namespace != p.Namespace || c.Annotations[AnnotationIdentity] != AutoIdentity(p.Namespace, p.Name) {
		return fmt.Errorf("PVC %s identity mismatch", c.Name)
	}
	if c.UID == "" || c.DeletionTimestamp != nil || *c.Spec.StorageClassName != p.Annotations[AnnotationStorageClass] {
		return fmt.Errorf("PVC %s deletion state or storage class mismatch", c.Name)
	}
	switch c.Status.Phase {
	case "", v1.ClaimPending:
		return nil
	case v1.ClaimBound:
		if c.Spec.VolumeName != "" {
			return nil
		}
		return fmt.Errorf("PVC %s is Bound without volumeName", c.Name)
	default:
		return fmt.Errorf("PVC %s has invalid binding state %q", c.Name, c.Status.Phase)
	}
}

func CheckPV(c *v1.PersistentVolumeClaim, pv *v1.PersistentVolume) error {
	ref := pv.Spec.ClaimRef
	if pv.DeletionTimestamp != nil || pv.Name != c.Spec.VolumeName || ref == nil {
		return fmt.Errorf("PV %s binding mismatch for %s/%s", pv.Name, c.Namespace, c.Name)
	}
	if ref.Namespace != c.Namespace || ref.Name != c.Name || ref.UID != c.UID {
		return fmt.Errorf("PV %s claimRef mismatch for %s/%s", pv.Name, c.Namespace, c.Name)
	}
	return nil
}
