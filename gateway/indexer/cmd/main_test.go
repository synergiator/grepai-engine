package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/synergiator/grepai-engine/gateway/indexer"
)

// newHandlerIndexer builds a real Indexer through New, with a fake grepai on
// PATH and a fake Qdrant, so the routes are exercised against the production
// constructor rather than a test-only shortcut. The handlers never reconcile,
// so the fake is never invoked.
func newHandlerIndexer(t *testing.T, root string, mode indexer.Mode) *indexer.Indexer {
	t.Helper()
	dir := t.TempDir()

	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	fake := filepath.Join(binDir, "grepai")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake grepai: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"result":{"config":{"params":{"vectors":{"size":4}}}}}`)
	}))
	t.Cleanup(srv.Close)

	ix, err := indexer.New(indexer.Config{
		Workspace:       "code",
		Roots:           []indexer.Root{{Path: root, Mode: mode}},
		RegistryPath:    filepath.Join(dir, "state", "workspace.yaml"),
		PassHomeDir:     filepath.Join(dir, "state", "passes"),
		AllowlistPath:   filepath.Join(dir, "state", "allow"),
		StatePath:       filepath.Join(dir, "state", "completed"),
		IndexedPath:     filepath.Join(dir, "state", "index-meta.json"),
		QueuePath:       filepath.Join(dir, "state", "queue.json"),
		StateRecordPath: filepath.Join(dir, "state", "index-state.json"),

		MaxPassAttempts: 1,
		QdrantEndpoint:  srv.URL,
		QdrantPort:      6334,
		VectorSize:      4,
	})
	if err != nil {
		t.Fatalf("build indexer: %v", err)
	}
	return ix
}

func mkRepo(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func post(mux *http.ServeMux, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, nil))
	return rec
}

func get(mux *http.ServeMux, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

// TestPriorityEndpointMovesRepoToHead is the operator-facing contract: the
// response must name the queue head position so a caller can confirm the jump
// without a second request.
func TestPriorityEndpointMovesRepoToHead(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"aaa", "bbb", "zzz"} {
		mkRepo(t, filepath.Join(root, n))
	}
	ix := newHandlerIndexer(t, root, indexer.ModeAuto)
	mux := newMux(ix)

	// Seed a queue with the target at the tail, as a background sweep would.
	if rec := post(mux, "/priority?path="+filepath.Join(root, "aaa")); rec.Code != http.StatusOK {
		t.Fatalf("seed priority aaa: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(mux, "/priority?path="+filepath.Join(root, "bbb")); rec.Code != http.StatusOK {
		t.Fatalf("seed priority bbb: %d %s", rec.Code, rec.Body.String())
	}
	target := filepath.Join(root, "zzz")
	rec := post(mux, "/priority?path="+target)
	if rec.Code != http.StatusOK {
		t.Fatalf("priority %s: %d %s", target, rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if body["priority"] != target {
		t.Fatalf("response priority = %v, want %s", body["priority"], target)
	}
	if body["action"] != "queued" {
		t.Fatalf("response action = %v, want \"queued\"", body["action"])
	}
	if body["position"] != float64(1) {
		t.Fatalf("response position = %v, want 1", body["position"])
	}

	// The queue endpoint must agree with the priority response.
	q := decode(t, get(mux, "/queue"))
	if q["depth"] != float64(3) {
		t.Fatalf("queue depth = %v, want 3", q["depth"])
	}
	items, _ := q["items"].([]any)
	first, _ := items[0].(map[string]any)
	if first["path"] != target || first["position"] != float64(1) {
		t.Fatalf("queue head = %v, want %s at position 1", first, target)
	}
}

// TestPriorityEndpointRefusesIneligiblePath: the refusal must be a 400 naming
// the reason. A 200 would leave the caller waiting for an index that can never
// happen.
func TestPriorityEndpointRefusesIneligiblePath(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "inside"))
	outside := t.TempDir()
	mkRepo(t, filepath.Join(outside, "outside"))
	ix := newHandlerIndexer(t, root, indexer.ModeAuto)
	mux := newMux(ix)

	rec := post(mux, "/priority?path="+filepath.Join(outside, "outside"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if body := decode(t, rec); body["error"] != "path is not under a configured root" {
		t.Fatalf("error = %v", body["error"])
	}
}

// TestPriorityEndpointRequiresPost: a GET must not move the queue. A mutating
// GET is reachable from any link or prefetch, which would silently reorder
// indexing work.
func TestPriorityEndpointRequiresPost(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	ix := newHandlerIndexer(t, root, indexer.ModeAuto)
	mux := newMux(ix)

	rec := get(mux, "/priority?path="+filepath.Join(root, "one"))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /priority status = %d, want 405", rec.Code)
	}
	// And it must not have queued anything.
	if q := decode(t, get(mux, "/queue")); q["depth"] != float64(0) {
		t.Fatalf("GET /priority queued work: depth = %v", q["depth"])
	}
}

// TestStatusReportsPositionForQueuedPath: an operator watching a repository
// needs to see its position, which is the number that tells them whether to
// wait or to prioritise it.
func TestStatusReportsPositionForQueuedPath(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"aaa", "bbb"} {
		mkRepo(t, filepath.Join(root, n))
	}
	ix := newHandlerIndexer(t, root, indexer.ModeAuto)
	mux := newMux(ix)

	post(mux, "/priority?path="+filepath.Join(root, "aaa"))
	post(mux, "/priority?path="+filepath.Join(root, "bbb"))

	queued := decode(t, get(mux, "/status?path="+filepath.Join(root, "aaa")))
	if queued["position"] != float64(2) {
		t.Fatalf("status position = %v, want 2", queued["position"])
	}

	// A path that is not queued must omit position rather than report 0,
	// which reads as "first in line".
	notQueued := decode(t, get(mux, "/status?path="+filepath.Join(root, "absent")))
	if _, ok := notQueued["position"]; ok {
		t.Fatalf("unqueued path reported a position: %v", notQueued["position"])
	}
}

// TestPriorityEndpointNamesTheRealRefusalReason is the guard for a misleading
// diagnosis. The endpoint used to answer "path is not under a configured root"
// for every refusal, including a path that IS under a root but has been deleted
// from disk or is not a repository. An operator reading that checks their config
// when the actual problem is a missing directory.
func TestPriorityEndpointNamesTheRealRefusalReason(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "inside"))
	ix := newHandlerIndexer(t, root, indexer.ModeAuto)
	mux := newMux(ix)

	cases := []struct {
		name string
		path string
		want string
	}{
		{
			name: "under a root but missing from disk",
			path: filepath.Join(root, "deleted-ago"),
			want: "path does not exist on disk",
		},
		{
			name: "exists but is not a repository",
			path: func() string {
				p := filepath.Join(root, "just-a-dir")
				_ = os.MkdirAll(p, 0o755)
				return p
			}(),
			want: "path is not a git repository (no .git)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := post(mux, "/priority?path="+tc.path)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			body := decode(t, rec)
			if body["error"] != tc.want {
				t.Fatalf("error = %q, want %q (the caller must be told the real reason)",
					body["error"], tc.want)
			}
		})
	}
}
