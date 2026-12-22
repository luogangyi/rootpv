// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package admission

import (
	"bytes"
	"encoding/json"
	"testing"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	admission "k8s.io/api/admission/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/rootfs"
)

func autoConfig() config.Config {
	c := config.Default()
	c.ControllerUser = "system:serviceaccount:custom-install:controller"
	c.StoragePolicy = config.StoragePolicy{Allowlist: []string{"ssd"}, AutoPVC: config.AutoPVCPolicy{Enabled: true, Namespaces: []string{"demo"}, DefaultSize: "1Gi"}}
	return c
}

func rawObject(t *testing.T, o any) runtime.RawExtension {
	t.Helper()
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	return runtime.RawExtension{Raw: b}
}

const testAutoPodJSON = `{
  "metadata": {
    "name": "order-service",
    "annotations": {
      "openfuyao.cn/rootfs-storage-class": "ssd",
      "openfuyao.cn/rootfs.spec": "[{\"containerName\":\"worker\"},{\"containerName\":\"api\"}]"
    }
  },
  "spec": {
    "schedulerName": "default-scheduler",
    "volumes": [
      {
        "name": "data",
        "emptyDir": {}
      }
    ],
    "schedulingGates": [
      {
        "name": "example.org/hold"
      }
    ],
    "containers": [
      {
        "name": "api",
        "futureField": "untouched",
        "env": [
          {
            "name": "TEST",
            "value": "x"
          }
        ],
        "volumeMounts": [
          {
            "name": "data",
            "mountPath": "/data"
          }
        ]
      },
      {
        "name": "worker",
        "env": null,
        "volumeMounts": []
      },
      {
        "name": "metrics"
      }
    ]
  }
}`

func mutateAndApplyAutoPod(t *testing.T, cfg config.Config) (v1.Pod, []byte) {
	t.Helper()
	req := &admission.AdmissionRequest{
		Operation: admission.Create,
		Namespace: "demo",
		Object:    runtime.RawExtension{Raw: []byte(testAutoPodJSON)},
	}
	res := HandleMutatePod(req, cfg)
	if !res.Allowed {
		t.Fatal(res.Result)
	}
	patch, err := jsonpatch.DecodePatch(res.Patch)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := patch.Apply([]byte(testAutoPodJSON))
	if err != nil {
		t.Fatal(err)
	}
	var p v1.Pod
	if err = json.Unmarshal(changed, &p); err != nil {
		t.Fatal(err)
	}
	return p, changed
}

func TestAutoJSONPatchAndReinvocation(t *testing.T) {
	cfg := autoConfig()
	p, changed := mutateAndApplyAutoPod(t, cfg)
	if !bytes.Contains(changed, []byte("untouched")) {
		t.Fatal("unknown field lost")
	}
	if len(p.Spec.Volumes) != 2 || p.Spec.Volumes[1].PersistentVolumeClaim.ClaimName != "rootpv-4811aec114f89a10b8a848c058179b4f" ||
		len(p.Spec.SchedulingGates) != 2 || len(p.Spec.Containers[0].Env) != 2 ||
		len(p.Spec.Containers[1].VolumeMounts) != 1 || len(p.Spec.Containers[2].VolumeMounts) != 0 {
		t.Fatal(string(changed))
	}
	p.Spec.Containers = append(p.Spec.Containers, v1.Container{Name: "later"})
	req := &admission.AdmissionRequest{Operation: admission.Create, Namespace: "demo", Object: rawObject(t, p)}
	if r := HandleMutatePod(req, cfg); !r.Allowed || len(r.Patch) > 0 {
		t.Fatalf("reinvocation: %+v", r)
	}
	if r := HandleValidatePod(req, cfg); !r.Allowed {
		t.Fatal(r.Result)
	}
}

func TestAutoPartialStateRejection(t *testing.T) {
	cfg := autoConfig()
	p, _ := mutateAndApplyAutoPod(t, cfg)
	req := &admission.AdmissionRequest{Operation: admission.Create, Namespace: "demo", Name: "other", Object: rawObject(t, p)}
	if HandleValidatePod(req, cfg).Allowed || HandleMutatePod(req, cfg).Allowed {
		t.Fatal("wrong name")
	}
	req.Name = ""
	for _, change := range []func(*v1.Pod){
		func(p *v1.Pod) { p.Namespace = "different" },
		func(p *v1.Pod) { p.Spec.Volumes[1].PersistentVolumeClaim.ReadOnly = true },
		func(p *v1.Pod) { p.Spec.Volumes[1].PersistentVolumeClaim.ClaimName = "bad" },
		func(p *v1.Pod) { p.Spec.SchedulingGates = nil },
		func(p *v1.Pod) { p.Spec.Containers[1].VolumeMounts[0].SubPath = "extra" },
		func(p *v1.Pod) { p.Spec.Containers[0].Env = nil },
		func(p *v1.Pod) {
			p.Spec.InitContainers = []v1.Container{{Name: "init", VolumeMounts: p.Spec.Containers[1].VolumeMounts}}
		},
		func(p *v1.Pod) { p.Annotations[rootfs.AnnotationConfigHash] = "bad" },
		func(p *v1.Pod) { p.Annotations[rootfs.AnnotationPVCUID] = "" },
	} {
		x := p.DeepCopy()
		change(x)
		req.Object = rawObject(t, x)
		if HandleValidatePod(req, cfg).Allowed || HandleMutatePod(req, cfg).Allowed {
			t.Errorf("accepted partial state %s", req.Object.Raw)
		}
	}
}

func TestAutoUpdateTransitions(t *testing.T) {
	cfg := autoConfig()
	p, _ := mutateAndApplyAutoPod(t, cfg)
	req := &admission.AdmissionRequest{
		Operation: admission.Update,
		Namespace: "demo",
		OldObject: rawObject(t, p),
	}
	cfg.StoragePolicy = config.StoragePolicy{}
	cfg.RuntimeAdapterCutover = true
	p.Finalizers = []string{"example.org/cleanup"}
	req.Object = rawObject(t, p)
	if !HandleValidatePod(req, cfg).Allowed {
		t.Fatal("policy blocked unrelated update")
	}
	p.Spec.SchedulingGates = p.Spec.SchedulingGates[:1]
	p.Annotations[rootfs.AnnotationPVCUID] = "uid"
	req.Object = rawObject(t, p)
	if HandleValidatePod(req, cfg).Allowed {
		t.Fatal("unprivileged release")
	}
	req.UserInfo.Username = cfg.ControllerUser
	if !HandleValidatePod(req, cfg).Allowed {
		t.Fatal("release denied")
	}
	p.Spec.SchedulingGates = nil
	req.Object = rawObject(t, p)
	if HandleValidatePod(req, cfg).Allowed {
		t.Fatal("removed unrelated gate")
	}
}

func TestProtectedClaim(t *testing.T) {
	cfg := autoConfig()
	p := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "demo", Name: "order-api", UID: "pod1", Annotations: map[string]string{rootfs.AnnotationStorageClass: "ssd"}}}
	c := rootfs.NewAutoClaim(p, resource.MustParse("1Gi"))
	if c.Name != "rootpv-fe85af77b468f69f2d8906bd5cb1947c" {
		t.Fatal(c.Name)
	}
	req := &admission.AdmissionRequest{Namespace: "demo", Operation: admission.Create, Object: rawObject(t, c)}
	check := func(want bool) {
		t.Helper()
		res := HandleValidatePVC(req, cfg)
		if res.Allowed != want {
			t.Fatalf("want %v got %+v", want, res)
		}
	}
	check(false)
	req.UserInfo.Username = cfg.ControllerUser
	check(true)
	req.OldObject = req.Object
	c.Spec.VolumeName = "pv"
	req.Object = rawObject(t, c)
	check(false)
	req.Operation = admission.Update
	check(true)
	c.Spec.Resources.Requests[v1.ResourceStorage] = resource.MustParse("2Gi")
	req.Object = rawObject(t, c)
	check(true)
	c.OwnerReferences = []metav1.OwnerReference{{Name: "owner"}}
	req.Object = rawObject(t, c)
	check(false)
	c.OwnerReferences = nil
	c.Annotations[rootfs.AnnotationCreatedForUID] = "different"
	req.Object = rawObject(t, c)
	check(false)
	c.Annotations[rootfs.AnnotationCreatedForUID] = string(p.UID)
	delete(c.Labels, rootfs.AutoPVCLabel)
	req.Object = rawObject(t, c)
	check(false)
	req.OldObject, req.Object = req.Object, req.OldObject
	check(false)
}

func TestAutoUpdateOmittedAndEmptyArrays(t *testing.T) {
	// Send JSON directly. Marshaling the Go types omits even explicit [].
	req := &admission.AdmissionRequest{Operation: admission.Update, Namespace: "demo"}
	req.OldObject.Raw = []byte(`{
        "metadata":{"name":"orders","annotations":{"openfuyao.cn/rootfs-storage-class":"ssd"}},
        "spec":{"containers":[{"name":"api"}],"initContainers":[{"name":"init"}]}
    }`)
	req.Object.Raw = []byte(`{
        "metadata":{"name":"orders","labels":{"team":"blue"},"annotations":{"openfuyao.cn/rootfs-storage-class":"ssd"}},
        "spec":{"volumes":[],"containers":[{"name":"api","env":[],"volumeDevices":[],"volumeMounts":[]}],
            "initContainers":[{"name":"init","env":[],"volumeDevices":[],"volumeMounts":[]}]}
    }`)
	for range 2 {
		if res := HandleValidatePod(req, autoConfig()); !res.Allowed {
			t.Fatal(res.Result)
		}
		req.Object, req.OldObject = req.OldObject, req.Object
	}
	for _, field := range []string{"env", "volumes", "volumeDevices", "volumeMounts"} {
		changed := *req
		changed.Object.Raw = bytes.Replace(req.Object.Raw, []byte(`"`+field+`":[]`), []byte(`"`+field+`":[{"name":"changed"}]`), 1)
		if HandleValidatePod(&changed, autoConfig()).Allowed {
			t.Errorf("allowed changes to %s", field)
		}
	}

	req.OldObject.Raw = []byte(`{"metadata":{"name":"disk","labels":{"openfuyao.cn/rootfs-auto-pvc":"v1"},"finalizers":["example.org/protect"]}}`)
	req.Object.Raw = []byte(`{"metadata":{"name":"disk","labels":{"openfuyao.cn/rootfs-auto-pvc":"v1"},"ownerReferences":[]},"spec":{"volumeName":"pv"}}`)
	for range 2 {
		if res := HandleValidatePVC(req, autoConfig()); !res.Allowed {
			t.Fatal(res.Result)
		}
		req.Object, req.OldObject = req.OldObject, req.Object
	}
	req.Object.Raw = bytes.Replace(req.Object.Raw, []byte(`"ownerReferences":[]`), []byte(`"annotations":{"openfuyao.cn/rootfs-created-for-uid":""}`), 1)
	for range 2 {
		if HandleValidatePVC(req, autoConfig()).Allowed {
			t.Error("allowed a change between a missing and an empty protected annotation")
		}
		req.Object, req.OldObject = req.OldObject, req.Object
	}
}

func TestAppendItemsPreservesAllAdditions(t *testing.T) {
	ops := appendItems(nil, "/items", []string{"first"}, []string{"first", "second", "third"})
	patch, err := jsonpatch.DecodePatch(rawObject(t, ops).Raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := patch.Apply([]byte(`{"items":["first"]}`))
	if err != nil || string(got) != `{"items":["first","second","third"]}` {
		t.Fatalf("patch: %s %v", got, err)
	}
}
