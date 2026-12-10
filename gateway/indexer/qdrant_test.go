package indexer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestEnsureCollectionCreatesAtModelWidth is the defect this exists for:
// grepai would create the collection at 1536 and every write would fail with a
// dimension error. Creating it at 1024 first is the only working combination.
func TestEnsureCollectionCreatesAtModelWidth(t *testing.T) {
	var createdBody string
	var method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPut:
			method = r.Method
			buf := make([]byte, 512)
			n, _ := r.Body.Read(buf)
			createdBody = string(buf[:n])
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	q := newQdrantClient(srv.URL, 6334)
	if err := q.ensureCollection("workspace_code", 1024); err != nil {
		t.Fatalf("ensureCollection: %v", err)
	}
	if method != http.MethodPut {
		t.Fatalf("collection not created: %s", method)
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
		if r.Method == http.MethodPut {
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
