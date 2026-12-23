// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package webhook

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
)

func autoFixture() (*v1.Pod, config.Config) {
	cfg := config.Default()
	cfg.ControllerUser = "system:serviceaccount:install:controller"
	cfg.StoragePolicy = config.StoragePolicy{AutoPVC: config.AutoPVCPolicy{Enabled: true, Namespaces: []string{"demo"}, DefaultSize: "5Gi"}, Allowlist: []string{"ssd"}}
	p := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "demo", Name: "order-service", Annotations: map[string]string{rootfs.AnnotationStorageClass: "ssd", "example.org/key": "value"}},
		Spec: v1.PodSpec{Containers: []v1.Container{{Name: "worker"}, {Name: "api"}, {Name: "metrics"}}, InitContainers: []v1.Container{{Name: "prepare"}}}}
	return p, cfg
}

func verifyAutoSelectionResult(t *testing.T, p *v1.Pod, expected []string, list bool) {
	t.Helper()
	if len(p.Spec.Volumes) != 1 || p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "rootpv-4811aec114f89a10b8a848c058179b4f" || p.Annotations["example.org/key"] != "value" {
		t.Fatal("unexpected claim or business annotations")
	}
	if _, ok := p.Annotations[rootfs.AnnotationSpec]; ok != list {
		t.Fatal("wrong annotation format")
	}
	specs, _, err := rootfs.ParsePodSpec(p.Annotations, rootfs.PodContainerNames(p), rootfs.PodPVCVolumes(p))
	if err != nil || len(specs) != len(expected) {
		t.Fatalf("targets: %v %v", specs, err)
	}
	for i, name := range expected {
		if specs[i].ContainerName != name || specs[i].Path != "containers/"+name || specs[i].VolumeName != rootfs.AutoVolume || specs[i].BaseImagePolicy != "Strict" {
			t.Fatalf("wrong spec: %+v", specs[i])
		}
	}
	for _, c := range p.Spec.Containers {
		if (len(c.VolumeMounts) == 1) != slices.Contains(expected, c.Name) {
			t.Errorf("anchor for %s", c.Name)
		}
	}
}

func TestAutoSelections(t *testing.T) {
	for _, tc := range []struct {
		name        string
		annotations map[string]string
		expected    []string
		list        bool
	}{
		{name: "default", annotations: nil, expected: []string{"api", "metrics", "worker"}, list: true},
		{name: "strict", annotations: map[string]string{rootfs.AnnotationBaseImagePolicy: "Strict"}, expected: []string{"api", "metrics", "worker"}, list: true},
		{name: "single", annotations: map[string]string{rootfs.AnnotationContainer: "worker"}, expected: []string{"worker"}, list: false},
		{name: "list", annotations: map[string]string{
			rootfs.AnnotationEnabled: "true",
			rootfs.AnnotationSpec:    `[{"containerName":"worker","mode":"overlay-upper"},{"containerName":"api","baseImagePolicy":"Strict"}]`,
		}, expected: []string{"api", "worker"}, list: true},
		{name: "single list", annotations: map[string]string{rootfs.AnnotationSpec: `[{"containerName":"api"}]`}, expected: []string{"api"}, list: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, cfg := autoFixture()
			maps.Copy(p.Annotations, tc.annotations)
			if ok, err := MutatePod(p, cfg); err != nil || !ok {
				t.Fatalf("mutation: %v", err)
			}
			if err := ValidatePod(p, cfg); err != nil {
				t.Fatal(err)
			}
			verifyAutoSelectionResult(t, p, tc.expected, tc.list)
		})
	}
}

func assertMutateRejected(t *testing.T, p *v1.Pod, cfg config.Config) {
	t.Helper()
	if _, err := MutatePod(p, cfg); err == nil {
		t.Errorf("accepted invalid request %v", p.Annotations)
	}
}

func TestAutoConflictingAnnotations(t *testing.T) {
	const list = `[{"containerName":"api"}]`
	for key, values := range map[string][]string{
		rootfs.AnnotationEnabled:         {"", "false", "wrapper"},
		rootfs.AnnotationContainer:       {"", "unknown", "api,worker", "prepare", " api"},
		rootfs.AnnotationVolume:          {"", rootfs.AutoVolume},
		rootfs.AnnotationPath:            {"", "containers/api"},
		rootfs.AnnotationQuota:           {"", "1Gi"},
		rootfs.AnnotationBaseImagePolicy: {"", "Reset", "Rebase"},
		rootfs.AnnotationStorageClass:    {"", "ssd ", "unlisted"},
		rootfs.AnnotationSpec: {
			"", "null", "[]", "{}", list + " []",
			`[{"containerName":"api"},{"containerName":"api"}]`,
			`[{"containerName":"api","containerName":"worker"}]`,
			`[{"ContainerName":"api"}]`,
			`[{}]`,
			`[{"containerName":"api","path":""}]`,
			`[{"containerName":"api","volumeName":""}]`,
			`[{"containerName":"api","quota":""}]`,
			`[{"containerName":"api","mode":null}]`,
			`[{"containerName":"api","baseImagePolicy":"Reset"}]`,
		},
	} {
		for _, value := range values {
			p, cfg := autoFixture()
			p.Annotations[key] = value
			assertMutateRejected(t, p, cfg)
		}
	}
	for _, key := range simpleKeys {
		p, cfg := autoFixture()
		p.Annotations[rootfs.AnnotationSpec] = list
		p.Annotations[key] = ""
		assertMutateRejected(t, p, cfg)
	}
}

func TestAutoConflictingPodFields(t *testing.T) {
	for _, key := range append(slices.Clone(routeKeys), rootfs.AnnotationPVCUID) {
		p, cfg := autoFixture()
		p.Annotations[key] = ""
		assertMutateRejected(t, p, cfg)
	}
	for _, change := range []func(*v1.Pod){
		func(p *v1.Pod) { p.GenerateName = "prefix-"; p.Name = "" },
		func(p *v1.Pod) { p.Namespace = "other" },
		func(p *v1.Pod) { p.Spec.NodeName = "node" },
		func(p *v1.Pod) { p.Spec.SchedulerName = "custom" },
		func(p *v1.Pod) { p.Spec.Volumes = []v1.Volume{autoVolume(p)} },
		func(p *v1.Pod) { v := autoVolume(p); v.Name = "other"; p.Spec.Volumes = []v1.Volume{v} },
		func(p *v1.Pod) { p.Spec.Containers[0].Env = []v1.EnvVar{{Name: PodNameEnvName}} },
		func(p *v1.Pod) { p.Spec.InitContainers[0].VolumeMounts = []v1.VolumeMount{{Name: rootfs.AutoVolume}} },
		func(p *v1.Pod) { p.Spec.SchedulingGates = []v1.PodSchedulingGate{{Name: rootfs.AutoPVCGate}} },
	} {
		p, cfg := autoFixture()
		change(p)
		assertMutateRejected(t, p, cfg)
	}
	p, cfg := autoFixture()
	cfg.RuntimeClassMode = config.RuntimeClassModePreserve
	assertMutateRejected(t, p, cfg)
}

func assertUnknownAnnotationRejected(t *testing.T, key string, normalized bool) {
	t.Helper()
	p, cfg := autoFixture()
	if normalized {
		if _, err := MutatePod(p, cfg); err != nil {
			t.Fatal(err)
		}
	}
	p.Annotations[key] = "value"
	original := p.DeepCopy()
	if changed, err := MutatePod(p, cfg); changed || err == nil || !strings.Contains(err.Error(), key) || !reflect.DeepEqual(p, original) {
		t.Errorf("mutation of %s (normalized=%v): %v", key, normalized, err)
	}
	if err := ValidatePod(p, cfg); err == nil || !strings.Contains(err.Error(), key) {
		t.Errorf("validation of %s (normalized=%v): %v", key, normalized, err)
	}
}

func TestAutoUnknownAnnotations(t *testing.T) {
	keys := []string{
		"openfuyao.cn/rootfs-size",
		"openfuyao.cn/rootfs-containers",
		"openfuyao.cn/runtime-adapter-typo",
		"openfuyao.cn/persistent-rootfs-typo",
	}
	for _, key := range keys {
		assertUnknownAnnotationRejected(t, key, false)
		assertUnknownAnnotationRejected(t, key, true)
	}
}

func TestAutoStorageRetainsStructuralChecks(t *testing.T) {
	p, cfg := autoFixture()
	cfg.RuntimeAdapterCutover = true
	if _, err := MutatePod(p, cfg); err != nil {
		t.Fatal(err)
	}
	cfg.MutationVersion = "next"
	if err := ValidateAutoStorage(p, cfg); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*v1.Pod){
		"class": func(p *v1.Pod) { p.Spec.RuntimeClassName = nil },
		"empty class": func(p *v1.Pod) {
			*p.Spec.RuntimeClassName = ""
			p.Annotations[rootfs.AnnotationEffectiveRuntimeClass] = ""
		},
		"other class": func(p *v1.Pod) { *p.Spec.RuntimeClassName = "other" },
		"adapter":     func(p *v1.Pod) { delete(p.Annotations, rootfs.AnnotationRuntimeAdapterConfigHash) },
		"wrapper":     func(p *v1.Pod) { delete(p.Annotations, rootfs.AnnotationWrapperEnabled) },
		"version":     func(p *v1.Pod) { delete(p.Annotations, rootfs.AnnotationMutated) },
		"hash":        func(p *v1.Pod) { p.Annotations[rootfs.AnnotationConfigHash] = "invalid" },
		"anchor":      func(p *v1.Pod) { p.Spec.Containers[0].VolumeMounts = nil },
		"volume":      func(p *v1.Pod) { p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "other" },
	} {
		bad := p.DeepCopy()
		change(bad)
		if ValidateAutoStorage(bad, cfg) == nil {
			t.Errorf("allowed invalid %s", name)
		}
	}
}
