// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecoveryMetricDoesNotFailLiveness(t *testing.T) {
	pending := true
	node := NewNodeHealthHandler(func() bool { return pending })
	get := func(handler http.Handler, path string) string {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s returned %d", path, w.Code)
		}
		return w.Body.String()
	}
	const gauge = "persistent_rootfs_recovery_pending"
	if get(node, "/healthz") != "ok\n" || !strings.Contains(get(node, "/metrics"), gauge+" 1\n") {
		t.Fatal("pending recovery must be visible without failing the health check")
	}
	pending = false
	if !strings.Contains(get(node, "/metrics"), gauge+" 0\n") ||
		strings.Contains(get(NewHealthHandler(), "/metrics"), gauge) {
		t.Fatal("recovery metric should clear on success and only appear on the node")
	}
}
