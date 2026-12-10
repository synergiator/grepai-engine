package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSetProjectsCreatesRegistryInGrepaiShape checks the written document is
// what grepai reads: the same keys at the same nesting, nothing invented.
func TestSetProjectsCreatesRegistryInGrepaiShape(t *testing.T) {
	reg := filepath.Join(t.TempDir(), ".grepai", "workspace.yaml")
	repos := []Repo{
		{Path: "/proj/a/one", Name: "one"},
		{Path: "/proj/b/two", Name: "b-two"},
	}
	store := registryStore{Backend: "qdrant", Qdrant: registryQdrant{Endpoint: "http://qdrant", Port: 6334}}
	emb := registryEmbedder{Provider: "openai", Model: "m", Endpoint: "http://127.0.0.1:11436/v1", APIKey: "placeholder", Parallelism: 4}

	changed, err := SetProjects(reg, "code", repos, store, emb)
	if err != nil {
		t.Fatalf("SetProjects: %v", err)
	}
	if !changed {
		t.Fatal("first write must report a change")
	}

	raw, err := os.ReadFile(reg)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"workspaces:", "code:", "backend: qdrant", "endpoint: http://qdrant",
		"port: 6334", "provider: openai", "name: one", "path: /proj/a/one",
		"name: b-two",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("registry missing %q:\n%s", want, text)
		}
	}
	// Permissions matter: the file can carry an api_key.
	info, err := os.Stat(reg)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("registry mode %o, want 600", perm)
	}
	// `dimensions` must never appear: setting it makes grepai send a field the
	// model rejects.
	if strings.Contains(text, "dimensions") {
		t.Fatalf("registry must not set dimensions:\n%s", text)
	}
}

// TestSetProjectsIsIdempotent: an unchanged project set must report no change,
// so a reconcile every interval does not re-index a quiet tree.
func TestSetProjectsIsIdempotent(t *testing.T) {
	reg := filepath.Join(t.TempDir(), "workspace.yaml")
	repos := []Repo{{Path: "/p/one", Name: "one"}}
	store := registryStore{Backend: "qdrant"}

	if _, err := SetProjects(reg, "code", repos, store, registryEmbedder{}); err != nil {
		t.Fatal(err)
	}
	changed, err := SetProjects(reg, "code", repos, store, registryEmbedder{})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("identical project set reported a change")
	}
}

// TestSetProjectsPreservesExistingGrepaiConfig: grepai owns the store and
// embedder blocks. A reconcile that supplies none of its own must not blank a
// working configuration, or the next grepai invocation fails to parse.
func TestSetProjectsPreservesExistingGrepaiConfig(t *testing.T) {
	reg := filepath.Join(t.TempDir(), "workspace.yaml")
	existing := `version: 1
workspaces:
    code:
        name: code
        store:
            backend: qdrant
            qdrant:
                endpoint: http://kept
                port: 6334
        embedder:
            provider: openai
            model: kept-model
            endpoint: http://127.0.0.1:11436/v1
            api_key: kept-key
            parallelism: 4
        projects:
            - name: old
              path: /p/old
`
	if err := os.WriteFile(reg, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	// Supply an empty store/embedder, as a reconcile that only cares about the
	// project list does.
	changed, err := SetProjects(reg, "code", []Repo{{Path: "/p/new", Name: "new"}}, registryStore{}, registryEmbedder{})
	if err != nil {
		t.Fatalf("SetProjects: %v", err)
	}
	if !changed {
		t.Fatal("project change not reported")
	}

	doc, err := readRegistry(reg)
	if err != nil {
		t.Fatalf("readRegistry: %v", err)
	}
	ws := doc.Workspaces["code"]
	if ws.Store.Qdrant.Endpoint != "http://kept" {
		t.Fatalf("store endpoint lost: %+v", ws.Store)
	}
	if ws.Embedder.Model != "kept-model" || ws.Embedder.APIKey != "kept-key" {
		t.Fatalf("embedder lost: %+v", ws.Embedder)
	}
	if len(ws.Projects) != 1 || ws.Projects[0].Name != "new" {
		t.Fatalf("projects not replaced: %+v", ws.Projects)
	}
}

// TestWriteRegistryIsAtomic proves the write is atomic rather than merely
// tidy. A non-atomic rewrite (truncate then write) leaves a window where the
// file is empty or partial, and the failure mode is "search returns nothing"
// rather than a readable error. The check is indirect but decisive: the file
// must never be opened for truncation, which an atomic rename-based write
// cannot do.
func TestWriteRegistryIsAtomic(t *testing.T) {
	dir := t.TempDir()
	reg := filepath.Join(dir, "workspace.yaml")
	if _, err := SetProjects(reg, "code", []Repo{{Path: "/p/one", Name: "one"}}, registryStore{}, registryEmbedder{}); err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(reg)
	if err != nil {
		t.Fatal(err)
	}

	// Rewrite with a different project set.
	if _, err := SetProjects(reg, "code", []Repo{{Path: "/p/two", Name: "two"}}, registryStore{}, registryEmbedder{}); err != nil {
		t.Fatal(err)
	}

	// An atomic replace produces a NEW inode. An in-place rewrite keeps the
	// old one, which means a concurrent reader could have seen a truncated
	// file mid-write.
	second, err := os.Stat(reg)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(first, second) {
		t.Fatal("registry was rewritten in place: a concurrent reader could see a partial file")
	}

	// And no temporary files may survive.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".workspace-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

// TestAllowlistRoundTrip: an admitted path survives a reconcile, which is the
// whole point of keeping it in a file rather than memory.
func TestAllowlistRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allow")
	if err := writeAllowlist(path, map[string]bool{"/proj/on-demand/b": true, "/proj/on-demand/a": true}); err != nil {
		t.Fatal(err)
	}
	got, err := readAllowlist(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got["/proj/on-demand/a"] || !got["/proj/on-demand/b"] {
		t.Fatalf("round trip lost entries: %v", got)
	}
	// Entries are sorted, so a diff of the file is stable.
	raw, _ := os.ReadFile(path)
	var order []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "/") {
			order = append(order, l)
		}
	}
	if len(order) != 2 || order[0] != "/proj/on-demand/a" {
		t.Fatalf("allowlist not sorted: %v", order)
	}
}

// TestSetProjectsRepairsAnEmptyEmbedder is a regression test for a real
// deployment: a registry written before the embedder was seeded held an empty
// embedder block, and the preserve-existing rule kept it, so the workspace
// stayed permanently unable to index while reporting healthy.
func TestSetProjectsRepairsAnEmptyEmbedder(t *testing.T) {
	reg := filepath.Join(t.TempDir(), "workspace.yaml")
	broken := `version: 1
workspaces:
    code:
        name: code
        store:
            backend: qdrant
            qdrant:
                endpoint: http://qdrant
                port: 6334
        embedder:
            provider: ""
            model: ""
            endpoint: ""
        projects:
            - name: old
              path: /p/old
`
	if err := os.WriteFile(reg, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}

	supplied := registryEmbedder{Provider: "openai", Model: "m", Endpoint: "http://127.0.0.1:11436/v1"}
	if _, err := SetProjects(reg, "code", []Repo{{Path: "/p/new", Name: "new"}}, registryStore{}, supplied); err != nil {
		t.Fatal(err)
	}

	doc, err := readRegistry(reg)
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Workspaces["code"].Embedder.Provider; got != "openai" {
		t.Fatalf("empty embedder was preserved instead of repaired: %q", got)
	}
	// And the usable store config is still kept.
	if got := doc.Workspaces["code"].Store.Qdrant.Endpoint; got != "http://qdrant" {
		t.Fatalf("usable store config was lost: %q", got)
	}
}

// TestSetProjectsRepairsConfigWithUnchangedProjects is the specific deployment
// failure: the project list was already correct, so a project-only change test
// returned early and never repaired the empty embedder. The workspace stayed
// unable to index while every reconcile reported "no change".
func TestSetProjectsRepairsConfigWithUnchangedProjects(t *testing.T) {
	reg := filepath.Join(t.TempDir(), "workspace.yaml")
	repos := []Repo{{Path: "/p/old", Name: "old"}}

	// Write once with no embedder, as an earlier version did.
	if _, err := SetProjects(reg, "code", repos, registryStore{Backend: "qdrant"}, registryEmbedder{}); err != nil {
		t.Fatal(err)
	}

	// Now supply one, with the SAME project list.
	supplied := registryEmbedder{Provider: "openai", Model: "m", Endpoint: "http://127.0.0.1:11436/v1"}
	changed, err := SetProjects(reg, "code", repos, registryStore{Backend: "qdrant"}, supplied)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("an embedder repair with an unchanged project list reported no change")
	}

	doc, err := readRegistry(reg)
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Workspaces["code"].Embedder.Provider; got != "openai" {
		t.Fatalf("embedder still empty after reconcile: %q", got)
	}
}
