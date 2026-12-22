// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package config

import (
	"fmt"
	"io"
	"os"
	"slices"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

type AutoPVCPolicy struct {
	Enabled     bool     `yaml:"enabled"`
	Namespaces  []string `yaml:"namespaces"`
	DefaultSize string   `yaml:"defaultSize"`
}

// LoadStoragePolicy keeps legacy empty class entries inert. The caller must
// disable auto provisioning on error, without disabling admission for other Pods.
func LoadStoragePolicy(path, installNamespace string) (StoragePolicy, error) {
	f, err := os.Open(path)
	if err != nil {
		return StoragePolicy{}, err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	var policy StoragePolicy
	if err := d.Decode(&policy); err != nil {
		return StoragePolicy{}, err
	}
	if d.Decode(new(any)) != io.EOF {
		return StoragePolicy{}, fmt.Errorf("expected one storage policy document")
	}
	a := policy.AutoPVC
	if !a.Enabled || len(a.Namespaces) == 0 {
		return StoragePolicy{}, nil
	}
	if err := validateAutoPVCPolicy(&policy, installNamespace); err != nil {
		return StoragePolicy{}, err
	}
	return policy, nil
}

func validateAutoPVCPolicy(policy *StoragePolicy, installNamespace string) error {
	a := policy.AutoPVC
	size, err := resource.ParseQuantity(a.DefaultSize)
	if err != nil || size.Sign() <= 0 {
		return fmt.Errorf("autoPVC.defaultSize must be positive")
	}
	reserved := []string{"kube-system", "kube-public", "kube-node-lease", installNamespace}
	for _, ns := range a.Namespaces {
		if len(validation.IsDNS1123Label(ns)) > 0 || slices.Contains(reserved, ns) {
			return fmt.Errorf("invalid autoPVC namespace %q", ns)
		}
	}
	policy.Allowlist = slices.DeleteFunc(policy.Allowlist, func(s string) bool { return s == "" })
	for _, classes := range [][]string{policy.Allowlist, policy.Denylist} {
		if err := validateStorageClasses(classes); err != nil {
			return err
		}
	}
	return nil
}

func validateStorageClasses(classes []string) error {
	for _, sc := range classes {
		if sc != "" && len(validation.IsDNS1123Subdomain(sc)) != 0 {
			return fmt.Errorf("invalid storage class %q", sc)
		}
	}
	return nil
}

func (c Config) AuthorizeAutoPVC(namespace, class string) error {
	p := c.StoragePolicy
	if !p.AutoPVC.Enabled || c.ControllerUser == "" || c.RuntimeClassMode != RuntimeClassModeInject || !slices.Contains(p.AutoPVC.Namespaces, namespace) {
		return fmt.Errorf("autoPVC not enabled for namespace %q with runtimeClassMode=inject", namespace)
	}
	if len(validation.IsDNS1123Subdomain(class)) > 0 || slices.Contains(p.Denylist, class) || !slices.Contains(p.Allowlist, class) {
		return fmt.Errorf("invalid or unauthorized rootfs-storage-class %q", class)
	}
	return nil
}
