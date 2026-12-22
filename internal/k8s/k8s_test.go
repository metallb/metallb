// SPDX-License-Identifier:Apache-2.0

package k8s

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWebhookReadiness(t *testing.T) {
	registered := make(chan struct{})
	var listenerErr error
	ready := webhookReadiness(registered, func(*http.Request) error {
		return listenerErr
	})
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)

	if ready(req) == nil {
		t.Fatal("ready before all webhook handlers were registered")
	}

	listenerErr = errors.New("connection refused")
	close(registered)
	if ready(req) == nil {
		t.Fatal("ready while the webhook server was unreachable")
	}

	listenerErr = nil
	if err := ready(req); err != nil {
		t.Fatalf("expected ready with registered handlers and a reachable server: %v", err)
	}
}

func TestDefaultHealthProbePort(t *testing.T) {
	if DefaultHealthProbePort <= 0 {
		t.Errorf("DefaultHealthProbePort must be positive, got %d", DefaultHealthProbePort)
	}
}

func TestMetricsBindAddress(t *testing.T) {
	tests := []struct {
		name string
		port int
		want string
	}{
		{name: "disabled", port: 0, want: "0"},
		{name: "enabled", port: 9120, want: "0.0.0.0:9120"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := metricsBindAddress(test.port); got != test.want {
				t.Fatalf("metricsBindAddress(%d) = %q, want %q", test.port, got, test.want)
			}
		})
	}
}
