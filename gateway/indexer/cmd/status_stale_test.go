package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/synergiator/grepai-engine/gateway/indexer"
)

// staleServer builds a real indexer over a root with one clean and one edited
// repository, reconciles until both are indexed, then edits one. It exercises
// the same path an operator's /status read takes, rather than injecting state
// that production code would otherwise carry a test-only setter for.
func staleServer(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	root := t.TempDir()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	write := func(rel, content string, when time.Time) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"clean", "dirty"} {
		if err := os.MkdirAll(filepath.Join(root, name, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("clean/a.go", "package a\n", at)
	write("dirty/b.go", "package b\n", at)

	ix := newHandlerIndexer(t, root, indexer.ModeAuto)
	for {
		res, err := ix.Reconcile(t.Context())
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !res.Indexed && res.QueueDepth == 0 {
			break
		}
	}
	write("dirty/b.go", "package c\n", at.Add(2*time.Hour))

	if _, err := ix.Reconcile(t.Context()); err != nil {
		t.Fatalf("detecting Reconcile: %v", err)
	}

	rec := httptest.NewRecorder()
	newMux(ix).ServeHTTP(rec, httptest.NewRequest("GET", "/status", nil))
	return rec
}

// TestStatusEndpointReportsStaleCount: the drift number has to reach /status,
// because that is where an operator looks.
//
// The break it catches: field added to Status but never serialised, which
// reads as "no drift" to every consumer of the JSON.
func TestStatusEndpointReportsStaleCount(t *testing.T) {
	rec := staleServer(t)
	if rec.Code != 200 {
		t.Fatalf("/status returned %d", rec.Code)
	}
	var body struct {
		StaleCount int `json:"stale_count"`
		Stale      []struct {
			Path string `json:"path"`
			Why  string `json:"why"`
		} `json:"stale"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parse /status: %v\n%s", err, rec.Body.String())
	}
	if body.StaleCount != 1 {
		t.Fatalf("stale_count is %d, want 1:\n%s", body.StaleCount, rec.Body.String())
	}
	if len(body.Stale) != 1 || body.Stale[0].Why == "" {
		t.Fatalf("stale list is not serialised with its reason:\n%s", rec.Body.String())
	}
}

// TestStatusEndpointReportsZeroStale keeps the field present on a healthy
// index, so an absent key cannot be read as "the check is not running".
func TestStatusEndpointReportsZeroStale(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "one", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "one", "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ix := newHandlerIndexer(t, root, indexer.ModeAuto)
	for {
		res, err := ix.Reconcile(t.Context())
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !res.Indexed && res.QueueDepth == 0 {
			break
		}
	}

	rec := httptest.NewRecorder()
	newMux(ix).ServeHTTP(rec, httptest.NewRequest("GET", "/status", nil))

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parse /status: %v", err)
	}
	if n, ok := body["stale_count"]; !ok || n != float64(0) {
		t.Fatalf("stale_count is %v (present %v), want 0:\n%s", n, ok, rec.Body.String())
	}
}
