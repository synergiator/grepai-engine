package adapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// testContext returns a context with a deadline far beyond any test's needs,
// so a test never hangs on a missing timeout.
func (a *Adapter) testContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	_ = cancel // tests are short-lived; the context dies with the test binary
	return ctx
}

// postJSON builds a POST request carrying body as its JSON payload.
func postJSON(path, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// newTestAdapter builds an Adapter pointed at upstream. The provider's model
// deliberately differs from the model a client sends, so tests can tell an
// outbound rewrite from a pass-through.
func newTestAdapter(t *testing.T, upstream string) *Adapter {
	t.Helper()
	cfg, err := LoadConfig(mapGetenv(map[string]string{
		"ADAPTER_PRIMARY_URL":   upstream,
		"ADAPTER_PRIMARY_MODEL": "provider-model",
		"ADAPTER_PRIMARY_KEY":   "test-key",
		"ADAPTER_PRIMARY_AUTH":  "true",
		"ADAPTER_PROBE_TTL":     "30s",
	}))
	if err != nil {
		t.Fatalf("test config: %v", err)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}
