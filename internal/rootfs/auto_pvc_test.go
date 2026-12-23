// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package rootfs

import (
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAutoClaimNamespace(t *testing.T) {
	for _, ns := range []string{"", "a.b", "Demo", "-demo", strings.Repeat("a", 64)} {
		p := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "orders", UID: "first", Annotations: map[string]string{AnnotationStorageClass: "ssd"}}}
		claim := NewAutoClaim(p, resource.MustParse("1Gi"))
		for _, creating := range []bool{true, false} {
			if err := ValidateAutoClaim(claim, creating); err == nil {
				t.Errorf("accepted namespace %q (creating=%v)", ns, creating)
			}
		}
	}
}
