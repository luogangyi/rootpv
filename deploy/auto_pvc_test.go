// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package deploy

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"slices"
	"testing"

	admission "k8s.io/api/admissionregistration/v1"
	apps "k8s.io/api/apps/v1"
	rbac "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func documents[T any](t *testing.T, data []byte) []T {
	t.Helper()
	d := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var out []T
	for {
		var v T
		err := d.Decode(&v)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
}

func TestAutoPVCInstall(t *testing.T) {
	t.Run("static", testStaticAutoPVCInstall)
	t.Run("helm", testHelmAutoPVCInstall)
}

func testStaticAutoPVCInstall(t *testing.T) {
	read := func(f string) []byte {
		data, err := os.ReadFile("manifests/" + f + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	data := read("10-rbac")
	checkAutoPermissions(t, data, nil)
	_, example, ok := bytes.Cut(data, []byte("# ---\n"))
	if !ok {
		t.Fatal("missing example RoleBinding")
	}
	bindings := documents[rbac.RoleBinding](t, bytes.ReplaceAll(example, []byte("# "), nil))
	if len(bindings) != 1 || bindings[0].Kind != "RoleBinding" || bindings[0].Name != "persistent-rootfs-auto-pvc" {
		t.Fatal("bad static RoleBinding example")
	}
	checkControllerLabels(t, bindings[0].Labels)
	checkClaimWebhook(t, read("60-webhook"), admission.Equivalent, 10)
}

func testHelmAutoPVCInstall(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	render := func(name string, args ...string) []byte {
		t.Helper()
		command := []string{"template", "rootpv", "../charts/rootpv", "--namespace", "install", "--show-only", "templates/" + name + ".yaml", "--set", "names.controllerServiceAccount=custom"}
		data, err := exec.Command(helm, append(command, args...)...).Output()
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	checkAutoPermissions(t, render("rbac"), nil)
	args := []string{"--set", "config.storagePolicy.autoPVC.enabled=true", "--set", "config.storagePolicy.autoPVC.namespaces={blue,green,green}"}
	checkAutoPermissions(t, render("rbac", args...), []string{"blue", "green"})
	checkClaimWebhook(t, render("webhooks", "--set", "webhook.matchPolicy=Exact,webhook.timeoutSeconds=7,webhook.failurePolicy=Ignore"), admission.Exact, 7)
	before, after := controllerConfigChecksum(t, render("controller-deployment")), controllerConfigChecksum(t, render("controller-deployment", args...))
	if before == "" || after == "" || before == after {
		t.Error("storage changes must roll out the controller")
	}
}

func controllerConfigChecksum(t *testing.T, data []byte) string {
	t.Helper()
	for _, d := range documents[apps.Deployment](t, data) {
		if d.Kind == "Deployment" {
			return d.Spec.Template.Annotations["checksum/config"]
		}
	}
	return ""
}

func checkControllerLabels(t *testing.T, labels map[string]string) {
	t.Helper()
	if labels["app.kubernetes.io/part-of"] != "rootpv" || labels["app.kubernetes.io/component"] != "controller" || labels["app.kubernetes.io/name"] != "persistent-rootfs" {
		t.Fatalf("unexpected autoPVC labels: %v", labels)
	}
}

func collectAutoRoleWrites(t *testing.T, r rbac.ClusterRole, role string) []string {
	t.Helper()
	if r.Name == role {
		checkControllerLabels(t, r.Labels)
	}
	var writes []string
	for _, rule := range r.Rules {
		writes = append(writes, collectRuleWrites(t, r, role, rule)...)
	}
	return writes
}

func collectRuleWrites(t *testing.T, r rbac.ClusterRole, role string, rule rbac.PolicyRule) []string {
	t.Helper()
	var writes []string
	for _, resource := range rule.Resources {
		if resource != "persistentvolumeclaims" && resource != "pods" {
			continue
		}
		for _, verb := range rule.Verbs {
			if slices.Contains([]string{"get", "watch", "list"}, verb) {
				continue
			}
			if r.Name != role || r.Kind != "ClusterRole" {
				t.Fatalf("unexpected storage writer %s", r.Name)
			}
			writes = append(writes, resource+"/"+verb)
		}
	}
	return writes
}

func checkAutoPermissions(t *testing.T, data []byte, want []string) {
	t.Helper()
	const role = "persistent-rootfs-auto-pvc"
	var writes []string
	for _, r := range documents[rbac.ClusterRole](t, data) {
		writes = append(writes, collectAutoRoleWrites(t, r, role)...)
	}
	slices.Sort(writes)
	if !slices.Equal(writes, []string{"persistentvolumeclaims/create", "pods/patch"}) {
		t.Fatal(writes)
	}
	checkAutoRoleBindings(t, data, role, want)
}

func checkAutoRoleBindings(t *testing.T, data []byte, role string, want []string) {
	t.Helper()
	var bound []string
	for _, b := range documents[rbac.RoleBinding](t, data) {
		if b.RoleRef.Name != role {
			continue
		}
		if b.Kind != "RoleBinding" || b.RoleRef.Kind != "ClusterRole" || len(b.Subjects) != 1 ||
			b.Subjects[0].Kind != "ServiceAccount" || b.Subjects[0].Name != "custom" || b.Subjects[0].Namespace != "install" {
			t.Fatalf("unexpected binding: %v", b)
		}
		checkControllerLabels(t, b.Labels)
		bound = append(bound, b.Namespace)
	}
	slices.Sort(bound)
	if !slices.Equal(bound, want) {
		t.Fatalf("bound %v, want %v", bound, want)
	}
}

func verifyClaimWebhookEntry(t *testing.T, h admission.ValidatingWebhook, ca []byte, policy admission.MatchPolicyType, timeout int32) bool {
	t.Helper()
	if h.MatchPolicy == nil || *h.MatchPolicy != policy || h.TimeoutSeconds == nil || *h.TimeoutSeconds != timeout {
		t.Fatalf("%s must use matchPolicy %s and timeoutSeconds %d", h.Name, policy, timeout)
	}
	svc := h.ClientConfig.Service
	if svc == nil || svc.Path == nil || *svc.Path != "/validate-v1-pvc" {
		return false
	}
	if h.NamespaceSelector != nil || h.ObjectSelector == nil || len(h.ObjectSelector.MatchExpressions) != 1 {
		t.Fatalf("invalid PVC webhook scope: %s", h.Name)
	}
	selector := h.ObjectSelector.MatchExpressions[0]
	if selector.Key != "openfuyao.cn/rootfs-auto-pvc" || selector.Operator != "Exists" {
		t.Fatalf("bad automatic PVC webhook selector %s", h.Name)
	}
	if h.FailurePolicy == nil || *h.FailurePolicy != admission.Fail ||
		len(h.ClientConfig.CABundle) == 0 || !bytes.Equal(h.ClientConfig.CABundle, ca) {
		t.Fatalf("bad automatic PVC webhook %s", h.Name)
	}
	return true
}

func checkClaimWebhook(t *testing.T, data []byte, policy admission.MatchPolicyType, timeout int32) {
	t.Helper()
	for _, c := range documents[admission.ValidatingWebhookConfiguration](t, data) {
		if c.Kind != "ValidatingWebhookConfiguration" || len(c.Webhooks) == 0 {
			continue
		}
		ca := c.Webhooks[0].ClientConfig.CABundle
		for _, h := range c.Webhooks {
			if verifyClaimWebhookEntry(t, h, ca, policy, timeout) {
				return
			}
		}
	}
	t.Fatal("missing automatic PVC validating webhook")
}
