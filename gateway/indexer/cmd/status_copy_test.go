package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synergiator/grepai-engine/gateway/indexer"
)

// TestStatusReportsWhatThePassCopied pins the reporting on the ROUTE, not on
// the Status struct.
//
// This test exists because the defect it guards was invisible to the package
// tests: Status() carried the fields, the copy plumbing was correct, and every
// indexer-level test was green while /status emitted neither field. The handler
// builds its own response map, so the only way to see a missing key is to read
// the handler's output.
func TestStatusReportsWhatThePassCopied(t *testing.T) {
	ix, parent, _ := copyServer(t)

	// Index the parent first so the worktree has points to copy from.
	var parentPassed bool
	for i := 0; i < 4 && !parentPassed; i++ {
		res, err := ix.Reconcile(t.Context())
		if err != nil {
			t.Fatalf("reconcile %d: %v", i+1, err)
		}
		if res.Indexed && filepath.Clean(res.PassIndexed) == filepath.Clean(parent) {
			parentPassed = true
		}
	}
	if !parentPassed {
		t.Fatalf("the parent was never passed, so the worktree has nothing to copy")
	}

	// Drive reconciles until an adopting pass for the worktree has run.
	var copiedSeen bool
	for i := 0; i < 6 && !copiedSeen; i++ {
		if _, err := ix.Reconcile(t.Context()); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
		if ix.Status().PassAdopted {
			copiedSeen = true
		}
	}
	if !copiedSeen {
		t.Fatalf("no adopting pass ever ran, so this test cannot observe the reporting")
	}

	rec := get(newMux(ix), "/status")
	if rec.Code != http.StatusOK {
		t.Fatalf("/status returned %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /status: %v", err)
	}

	if b, _ := body["pass_known"].(bool); !b {
		t.Errorf("pass_known is not true after an adopting pass, so the counts read as unmeasured")
	}
	if b, present := body["pass_adopted"].(bool); !present || !b {
		t.Fatalf("pass_adopted is %v (present %v), want true: this pass copied a parent index", body["pass_adopted"], present)
	}
	// The points the feature exists to make visible. An absent key is the
	// failure mode that shipped: the pass ran, the copy happened, and an
	// operator reading /status could not tell.
	got, present := body["pass_copied_points"]
	if !present {
		t.Fatalf("/status does not report pass_copied_points, so the copy is unobservable (body: %s)", rec.Body.String())
	}
	if n, ok := got.(float64); !ok || n <= 0 {
		t.Errorf("pass_copied_points is %v, want the point count adopt moved (>0)", got)
	}
	if _, present := body["pass_adopt_pending_files"]; !present {
		t.Errorf("/status does not report pass_adopt_pending_files, so a partial copy is indistinguishable from a complete one")
	}
}

// TestAdoptionFieldsDoNotClaimAnOrdinaryPass guards the defect the first
// version of the reporting shipped.
//
// PassEmbedded was adopt's "files still needing a pass", which is 0 for every
// repository that is not a worktree. Reporting it as what the pass embedded
// made a full embed report "embedded: 0" - the opposite of the truth, on the
// surface an operator uses to judge whether the feature works. The fields now
// describe only the adoption, and an ordinary pass must state that it adopted
// nothing rather than publishing zeroes that look like a measurement.
func TestAdoptionFieldsDoNotClaimAnOrdinaryPass(t *testing.T) {
	repo, ix := ordinaryRepoServer(t)

	var passed bool
	for i := 0; i < 4 && !passed; i++ {
		res, err := ix.Reconcile(t.Context())
		if err != nil {
			t.Fatalf("reconcile %d: %v", i+1, err)
		}
		if res.Indexed && filepath.Clean(res.PassIndexed) == filepath.Clean(repo) {
			passed = true
		}
	}
	if !passed {
		t.Fatalf("the ordinary repository was never passed, so this test cannot observe its reporting")
	}

	rec := get(newMux(ix), "/status")
	if rec.Code != http.StatusOK {
		t.Fatalf("/status returned %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /status: %v", err)
	}

	if b, _ := body["pass_known"].(bool); !b {
		t.Errorf("pass_known is false after a pass ran, so a measured non-adoption reads as unmeasured")
	}
	if b, present := body["pass_adopted"].(bool); !present {
		t.Fatalf("pass_adopted is missing; an operator cannot tell whether adopt applied (body: %s)", rec.Body.String())
	} else if b {
		t.Errorf("pass_adopted is true for a plain repository, so every project would look like an adopted worktree")
	}
	// The crucial one: no counts at all, because adopt produced none. Zeroes
	// here would read as "adopt ran and found nothing", which is a different
	// and false claim.
	for _, k := range []string{"pass_copied_points", "pass_adopt_pending_files"} {
		if v, present := body[k]; present {
			t.Errorf("%s is present as %v on a non-adopting pass; absent and zero mean different things", k, v)
		}
	}
}

// ordinaryRepoServer builds an indexer over one repository that is not a
// worktree, with a fake Qdrant and a no-op grepai.
func ordinaryRepoServer(t *testing.T) (string, *indexer.Indexer) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "plain-repo")
	mkRepo(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(&pointStore{})
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "grepai"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ix, err := indexer.New(indexer.Config{
		Workspace:       "code",
		Roots:           []indexer.Root{{Path: root, Mode: indexer.ModeAuto}},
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
		ExcludeDirs:     indexer.DefaultExcludeDirs,
	})
	if err != nil {
		t.Fatalf("build indexer: %v", err)
	}
	return repo, ix
}

// TestStatusOmitsCopyFieldsBeforeAnyPass keeps the reporting honest in the
// other direction: a process that has not completed a pass must not imply it
// copied nothing, which reads as "adopt is broken".
func TestStatusOmitsCopyFieldsBeforeAnyPass(t *testing.T) {
	ix, _, _ := copyServer(t)

	rec := get(newMux(ix), "/status")
	if rec.Code != http.StatusOK {
		t.Fatalf("/status returned %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /status: %v", err)
	}
	// Absence is ambiguous on its own - it reads as "adopt is not wired" - so the
	// handler states the unknown explicitly, the same way attribution does.
	known, present := body["pass_known"]
	if !present {
		t.Fatalf("neither pass_known nor the counts are reported, so a fresh process is indistinguishable from adopt being broken (body: %s)", rec.Body.String())
	}
	if b, _ := known.(bool); b {
		t.Errorf("pass_known is true before any pass ran, so a zero count would be a lie")
	}
	for _, k := range []string{"pass_copied_points", "pass_adopt_pending_files", "pass_adopted"} {
		if v, present := body[k]; present {
			t.Errorf("%s is present as %v while no pass has run; a claim before a pass is fabricated", k, v)
		}
	}
}

// copyServer builds a parent and a worktree of it, seeds the parent's points in
// a fake Qdrant, and returns a live indexer pointed at both.
func copyServer(t *testing.T) (*indexer.Indexer, string, string) {
	t.Helper()
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	mkRepo(t, parent)
	wt := filepath.Join(root, "parent-worktrees", "FEATURE-1")
	mkRepo(t, wt)

	// The worktree carries a .git FILE pointing into the parent, which is the
	// layout `git worktree add` produces and the one adopt resolves a parent
	// from. A .git DIRECTORY would read as an independent repository, so this
	// shape is load-bearing rather than incidental.
	if err := os.MkdirAll(filepath.Join(parent, ".git", "worktrees", "FEATURE-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"),
		[]byte("gitdir: "+filepath.Join(parent, ".git", "worktrees", "FEATURE-1")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const body = "package p\n\nfunc F() {}\n"
	for _, dir := range []string{parent, wt} {
		if err := os.WriteFile(filepath.Join(dir, "f0.go"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// One point under the parent holding the hash of the identical file, so a
	// copy has something real to move onto the worktree. Computed with the same
	// helper the copy compares against, so this cannot drift from it.
	raw, err := os.ReadFile(filepath.Join(parent, "f0.go"))
	if err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(raw))
	store := &pointStore{points: []map[string]any{{
		"id": "p0", "file_path": "code/parent/f0.go", "file_hash": sum,
		"start_line": 0, "end_line": 4,
		// A vector, because the point of a copy is that this travels with it:
		// a copy that dropped it would still need embedding and save nothing.
		"vector": []float64{0.1, 0.2, 0.3},
	}}}
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The pass must succeed without the fake embedding anything: adopt supplies
	// the only point, so a correct run copies 1 and embeds 0.
	if err := os.WriteFile(filepath.Join(binDir, "grepai"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ix, err := indexer.New(indexer.Config{
		Workspace:       "code",
		Roots:           []indexer.Root{{Path: root, Mode: indexer.ModeAuto}},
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
		ExcludeDirs:     indexer.DefaultExcludeDirs,
	})
	if err != nil {
		t.Fatalf("build indexer: %v", err)
	}
	return ix, parent, wt
}

// pointStore serves the Qdrant routes the indexer needs beyond collection
// metadata: scroll (adopt reads it) and upsert (the pass writes it).
type pointStore struct {
	points []map[string]any
}

func (s *pointStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/points/scroll"):
		// Qdrant's real wire shape is {id, payload, vector}. Emitting a flat
		// payload here makes every point look payload-less to the copy, which
		// then reviews nothing and copies nothing while still reporting success
		// - a defect this codebase has already hit once.
		rows := make([]map[string]any, 0, len(s.points))
		for _, p := range s.points {
			payload := map[string]any{}
			for k, v := range p {
				switch k {
				case "id", "vector":
				default:
					payload[k] = v
				}
			}
			row := map[string]any{"id": p["id"], "payload": payload}
			if v, ok := p["vector"]; ok {
				row["vector"] = v
			}
			rows = append(rows, row)
		}
		out, err := json.Marshal(rows)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"result":{"points":%s,"next_page_offset":null}}`, out)
	case strings.HasSuffix(r.URL.Path, "/points"):
		fmt.Fprint(w, `{"result":{"status":"completed"}}`)
	case strings.HasSuffix(r.URL.Path, "/index"):
		fmt.Fprint(w, `{"result":{"status":"completed"}}`)
	default:
		// Collection metadata: report the configured width so neither the width
		// check nor create-if-missing fires.
		fmt.Fprint(w, `{"result":{"config":{"params":{"vectors":{"size":4}}}}}`)
	}
}
