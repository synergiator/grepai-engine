package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// isIndexRequest reports whether the request targets the payload-index route,
// so a fake server can tell the collection PUT from the index PUT.
func isIndexRequest(r *http.Request) bool {
	return strings.HasSuffix(r.URL.Path, "/index") || strings.Contains(r.URL.Path, "/index?")
}

// TestEnsureCollectionCreatesAtModelWidth is the defect this exists for:
// grepai would create the collection at 1536 and every write would fail with a
// dimension error. Creating it at 1024 first is the only working combination.
func TestEnsureCollectionCreatesAtModelWidth(t *testing.T) {
	var createdBody string
	var created bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPut:
			if isIndexRequest(r) {
				w.WriteHeader(http.StatusOK)
				return
			}
			buf := make([]byte, 512)
			n, _ := r.Body.Read(buf)
			createdBody = string(buf[:n])
			created = true
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	q := newQdrantClient(srv.URL, 6334)
	if err := q.ensureCollection("workspace_code", 1024); err != nil {
		t.Fatalf("ensureCollection: %v", err)
	}
	if !created {
		t.Fatal("collection not created")
	}
	if !strings.Contains(createdBody, `"size":1024`) {
		t.Fatalf("created at the wrong width: %s", createdBody)
	}
	if !strings.Contains(createdBody, "Cosine") {
		t.Fatalf("distance not set: %s", createdBody)
	}
}

// TestEnsureCollectionKeepsExisting: a collection that already holds vectors
// must not be touched. Deleting it would discard a working index.
func TestEnsureCollectionKeepsExisting(t *testing.T) {
	put := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && !isIndexRequest(r) {
			put = true
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"result":{"config":{"params":{"vectors":{"size":1024}}}}}`)
	}))
	defer srv.Close()

	q := newQdrantClient(srv.URL, 6334)
	if err := q.ensureCollection("workspace_code", 1024); err != nil {
		t.Fatalf("ensureCollection: %v", err)
	}
	if put {
		t.Fatal("an existing collection was recreated")
	}
}

// TestEnsureCollectionReportsWidthMismatch: a silent write into the wrong width
// is the failure mode being prevented, so the mismatch must be loud.
func TestEnsureCollectionReportsWidthMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"result":{"config":{"params":{"vectors":{"size":1536}}}}}`)
	}))
	defer srv.Close()

	q := newQdrantClient(srv.URL, 6334)
	err := q.ensureCollection("workspace_code", 1024)
	if err == nil {
		t.Fatal("a width mismatch was accepted")
	}
	if !strings.Contains(err.Error(), "1536") || !strings.Contains(err.Error(), "1024") {
		t.Fatalf("error must name both widths: %v", err)
	}
}

// TestEnsureCollectionIndexesFilePath is the 2026-12-12 production defect:
// the collection had no payload index on file_path, so grepai's per-file
// GetDocument full-scanned 278k points. Measured on a live collection: the same
// filtered scroll took 2.35-3.46s unindexed and 0.004-0.04s indexed. Without
// this the index is missing again the next time the collection is created.
func TestEnsureCollectionIndexesFilePath(t *testing.T) {
	var indexBody string
	indexed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"result":{"config":{"params":{"vectors":{"size":1024}}}}}`)
			return
		}
		if r.Method == http.MethodPut && isIndexRequest(r) {
			buf := make([]byte, 512)
			n, _ := r.Body.Read(buf)
			indexBody = string(buf[:n])
			indexed = true
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	q := newQdrantClient(srv.URL, 6334)
	if err := q.ensureCollection("workspace_code", 1024); err != nil {
		t.Fatalf("ensureCollection: %v", err)
	}
	if !indexed {
		t.Fatal("file_path payload index was not created for an existing collection")
	}
	if !strings.Contains(indexBody, `"file_path"`) {
		t.Fatalf("indexed the wrong field: %s", indexBody)
	}
	if !strings.Contains(indexBody, `"keyword"`) {
		t.Fatalf("wrong field schema: %s", indexBody)
	}
}

// TestEnsureCollectionIndexesPathOnCreate: the 404 path must index too, or a
// fresh workspace recreates the production defect immediately.
func TestEnsureCollectionIndexesPathOnCreate(t *testing.T) {
	indexed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPut && isIndexRequest(r) {
			indexed = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	q := newQdrantClient(srv.URL, 6334)
	if err := q.ensureCollection("workspace_code", 1024); err != nil {
		t.Fatalf("ensureCollection: %v", err)
	}
	if !indexed {
		t.Fatal("file_path payload index was not created for a new collection")
	}
}

// TestEnsureCollectionReportsIndexFailure: an unindexed collection is exactly
// the silent state that hid this defect, so a refused index creation must
// surface instead of being swallowed.
func TestEnsureCollectionReportsIndexFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"result":{"config":{"params":{"vectors":{"size":1024}}}}}`)
			return
		}
		if isIndexRequest(r) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"status":{"error":"field type does not support keyword"}}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	q := newQdrantClient(srv.URL, 6334)
	err := q.ensureCollection("workspace_code", 1024)
	if err == nil {
		t.Fatal("a refused payload index was reported as success")
	}
	if !strings.Contains(err.Error(), "payload index") {
		t.Fatalf("error must name the payload index: %v", err)
	}
}

// TestCollectionNameMatchesGrepai keeps the name derivation in step with
// grepai's own, or the collection created here is not the one it writes to.
func TestCollectionNameMatchesGrepai(t *testing.T) {
	if got := collectionNameFor("code"); got != "workspace_code" {
		t.Fatalf("collection name %q, want workspace_code", got)
	}
}

// TestQdrantEndpointPortHandling: the endpoint names a host and the port is
// supplied separately, so an endpoint that already carries a port must not
// produce "host:port:rest".
func TestQdrantEndpointPortHandling(t *testing.T) {
	// A bare host gets the REST port; an explicit port is taken as given,
	// because a caller naming one means it.
	cases := map[string]string{
		"http://qdrant":      "http://qdrant:6333",
		"qdrant":             "http://qdrant:6333",
		"http://qdrant:6333": "http://qdrant:6333",
		"https://q.example":  "https://q.example:6333",
	}
	for in, want := range cases {
		if got := newQdrantClient(in, 6334).baseURL; got != want {
			t.Fatalf("endpoint %q -> %q, want %q", in, got, want)
		}
	}
}

// TestParseUploadLimitReadsTheServersOwnCeiling pins the one piece of the
// bounded writer that can fail silently.
//
// The upsert limit is learned from a refusal, so this parser carries the whole
// fix: if it returns 0 the client falls back to its default guess, retries the
// same oversized range, gets refused again, and adopt fails exactly as it did
// before - with the copy silently skipped. The message parsed here is copied
// verbatim from the live container, so a real Qdrant answer is what is tested.
func TestParseUploadLimitReadsTheServersOwnCeiling(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  string
		want int
	}{
		{
			name: "live Qdrant refusal",
			msg:  `upsert 6375 points: 400 Bad Request: {"status":{"error":"JSON payload (519920804 bytes) is larger than allowed (limit: 33554432 bytes)"},"time":0.0}`,
			want: 33554432,
		},
		{
			name: "limit is the last thing in the message",
			msg:  "JSON payload (10 bytes) is larger than allowed (limit: 2048 bytes)",
			want: 2048,
		},
		{
			name: "not a size refusal",
			msg:  "upsert 3 points: 400 Bad Request: {\"status\":{\"error\":\"Bad request\"}}",
			want: 0,
		},
		{
			name: "names a limit but no number",
			msg:  "rejected: limit: unknown",
			want: 0,
		},
		{
			name: "empty",
			msg:  "",
			want: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseUploadLimit(tc.msg); got != tc.want {
				t.Errorf("parseUploadLimit(%q) = %d, want %d", tc.msg, got, tc.want)
			}
		})
	}
}

// TestAdoptLearnsALowerLimitAndSucceeds proves the learning path end to end: a
// server stricter than the client's guess must not defeat the copy.
//
// The first request is sent at the default size because the client cannot know
// the server's limit in advance. What matters is that the refusal is used as
// information - the batch shrinks and the copy completes - rather than being
// returned as a failure that leaves the worktree empty.
func TestAdoptLearnsALowerLimitAndSucceeds(t *testing.T) {
	root := t.TempDir()
	parent, wt := mkWorktreeOf(t, root, "FEATURE-LEARN", 40)

	fq := &fakeQdrant{maxBodyBytes: 2000}
	seedProjectPoints(t, fq, "parent", parent, 40)
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	for i := 0; i < 4; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("reconcile %d: %v", i+1, err)
		}
		if ix.Status().PassAdopted {
			break
		}
	}
	if !ix.Status().PassAdopted {
		t.Fatalf("adopt never succeeded against a stricter server; the refusal was not treated as a limit")
	}
	// The user-visible truth: the worktree actually holds the copied points.
	// Adopt builds its own client internally, so the learned limit is asserted
	// on the client directly below rather than read back through the indexer.
	if n := len(fq.projectPoints("code/" + filepath.Base(wt) + "/")); n == 0 {
		t.Errorf("no points under the worktree: the copy did not complete after learning the limit")
	}
}

// TestUpsertPointsBoundedLearnsTheLimit pins the mechanism behind the test above.
//
// The client cannot know the server's ceiling in advance, so its first request
// carries a default guess. What must follow is that the refusal is read as a
// limit: the batch shrinks, every point still gets written, and the learned value
// is remembered so later writes go out already sized correctly.
func TestUpsertPointsBoundedLearnsTheLimit(t *testing.T) {
	fq := &fakeQdrant{maxBodyBytes: 2000}
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	q := newQdrantClient(srv.URL, 6334)
	points := make([]map[string]any, 0, 40)
	for i := 0; i < 40; i++ {
		points = append(points, map[string]any{
			"id":        fmt.Sprintf("11111111-1111-1111-1111-%012d", i),
			"file_path": "a.go",
			"file_hash": strings.Repeat("ab", 20),
			"vector":    make([]float64, 8),
		})
	}

	if err := q.upsertPointsBounded("workspace_code", points); err != nil {
		t.Fatalf("upsertPointsBounded: %v; an oversized first request must be narrowed, not returned", err)
	}
	if got := q.uploadLimit; got != 2000 {
		t.Errorf("uploadLimit = %d, want the server's 2000 (the refusal must teach the ceiling)", got)
	}
	// Every point must land exactly once. A split that resends an already
	// accepted range would double the store, which a request count alone cannot
	// detect.
	if got := len(fq.projectPoints("")); got != 40 {
		t.Errorf("store holds %d point(s), want 40: a narrowed batch must neither drop nor duplicate points", got)
	}
	if fq.upserts < 2 {
		t.Errorf("used %d request(s); 40 points over a 2000-byte limit must be split", fq.upserts)
	}
}
