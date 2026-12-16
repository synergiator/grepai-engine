package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// mkRepoTree writes count Go files into dir and marks it as a repository.
func mkRepoTree(t *testing.T, dir string, count int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	for i := 0; i < count; i++ {
		body := fmt.Sprintf("package main\n\n// file %d\nfunc F%d() int { return %d }\n", i, i, i)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.go", i)), []byte(body), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}
}

// fakeQdrant models a real collection rather than a canned response.
//
// The distinction matters: an earlier version returned one fixed page whatever
// the request asked for, so it could not show that a filter isolates a project
// or that a second copy duplicates points. Modelling state (a point table, a
// prefix filter, merge-by-id upserts) is what makes those two failures
// observable.
type fakeQdrant struct {
	// scrolls counts scroll requests, so a test can observe that the copy path
	// STARTED - which is the only way to see a cancellation guard, since the
	// copy itself is idempotent and writes nothing when repeated.
	scrolls int
	mu      sync.Mutex
	state   []map[string]any // the collection
	// pageLimit bounds one scroll response, so paging is exercised: a parent
	// with more chunks than one page must be fully copied, not just its first
	// page, while still reporting success.
	pageLimit int
	// log, when set, is a file the fake appends one line per request to, so a
	// test can compare the copy's position against the pass's in a single
	// timeline. The grepai fake writes to the same file, which is what makes
	// "adopt ran before the pass" observable at all.
	log string
	// maxBodyBytes, when set, refuses an upsert whose serialised body exceeds
	// it, the way Qdrant refuses one over its own limit. Real Qdrant answers
	// 400 "JSON payload ... larger than allowed", which a client that sends one
	// request for the whole copy hits on any substantial worktree.
	maxBodyBytes int
	// upserts counts accepted upsert requests, so a test can prove a large copy
	// was split rather than sent as one oversized body.
	upserts int
}

// note records a line in the shared timeline when logging is enabled.
func (f *fakeQdrant) note(kind string) {
	if f.log == "" {
		return
	}
	fh, err := os.OpenFile(f.log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer fh.Close()
	fmt.Fprintln(fh, kind)
}

// seed installs points directly, as a prior real pass over a parent would.
func (f *fakeQdrant) seed(pts ...map[string]any) {
	f.state = append(f.state, pts...)
}

// projectPoints returns the points currently stored under a payload prefix.
func (f *fakeQdrant) projectPoints(prefix string) []map[string]any {
	var out []map[string]any
	for _, p := range f.state {
		if fp, _ := p["file_path"].(string); strings.HasPrefix(fp, prefix) {
			out = append(out, p)
		}
	}
	return out
}

func (f *fakeQdrant) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/points/scroll"):
			f.note("scroll")
			f.scrolls++
			var body struct {
				Limit  int `json:"limit"`
				Offset any `json:"offset"`
				Filter struct {
					Must []struct {
						Key   string `json:"key"`
						Match struct {
							Prefix string `json:"prefix"`
						} `json:"match"`
					} `json:"must"`
				} `json:"filter"`
			}
			_ = decodeJSON(r, &body)

			prefix := ""
			if len(body.Filter.Must) > 0 {
				prefix = body.Filter.Must[0].Match.Prefix
			}
			var matched []map[string]any
			for _, p := range f.state {
				if fp, _ := p["file_path"].(string); strings.HasPrefix(fp, prefix) {
					matched = append(matched, p)
				}
			}

			limit := body.Limit
			if f.pageLimit > 0 && (limit <= 0 || f.pageLimit < limit) {
				limit = f.pageLimit
			}
			if limit <= 0 || limit > len(matched) {
				limit = len(matched)
			}

			start := 0
			if v, ok := body.Offset.(float64); ok {
				start = int(v)
			}
			end := start + limit
			if end > len(matched) {
				end = len(matched)
			}
			page := []map[string]any{}
			if start < len(matched) {
				page = matched[start:end]
			}
			var next any
			if end < len(matched) {
				next = end
			}
			// Emit the wire shape Qdrant actually uses.
			wire := make([]map[string]any, 0, len(page))
			for _, p := range page {
				row := map[string]any{"id": p["id"], "payload": map[string]any{}}
				payload := row["payload"].(map[string]any)
				for k, v := range p {
					switch k {
					case "id", "vector":
					default:
						payload[k] = v
					}
				}
				if v, ok := p["vector"]; ok {
					row["vector"] = v
				}
				wire = append(wire, row)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"result":{"points":%s,"next_page_offset":%s}}`, mustJSON(wire), mustJSON(next))
		case strings.HasSuffix(r.URL.Path, "/points"):
			f.note("upsert")
			if f.maxBodyBytes > 0 {
				// Read the body to measure it, exactly as a server enforcing a
				// size limit must. Refusing before parsing is what Qdrant does,
				// so a client cannot succeed by sending something unparseable.
				var buf bytes.Buffer
				_, _ = io.Copy(&buf, io.LimitReader(r.Body, int64(f.maxBodyBytes)+1))
				if buf.Len() > f.maxBodyBytes {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(w, `{"status":{"error":"JSON payload (%d bytes) is larger than allowed (limit: %d bytes)"}}`,
						buf.Len(), f.maxBodyBytes)
					return
				}
				r.Body = io.NopCloser(&buf)
			}
			f.upserts++
			var body struct {
				Points []struct {
					ID      any            `json:"id"`
					Payload map[string]any `json:"payload"`
					Vector  any            `json:"vector"`
				} `json:"points"`
			}
			_ = decodeJSON(r, &body)
			// Flatten the wire shape into the stored form, so a client that sends
			// the wrong nesting is stored exactly as wrongly as it sent it and a
			// test can see it.
			var incoming []map[string]any
			for _, row := range body.Points {
				p := map[string]any{"id": row.ID}
				for k, v := range row.Payload {
					p[k] = v
				}
				if row.Vector != nil {
					p["vector"] = row.Vector
				}
				incoming = append(incoming, p)
			}
			// Upsert semantics: an existing id is replaced, not appended. This
			// is what a real collection does, and it is why a re-run with fresh
			// ids duplicates while one with stable ids would not.
			for _, np := range incoming {
				id, _ := np["id"].(string)
				replaced := false
				for i, ep := range f.state {
					if eid, _ := ep["id"].(string); eid == id {
						f.state[i] = np
						replaced = true
						break
					}
				}
				if !replaced {
					f.state = append(f.state, np)
				}
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"result":{}}`)
		}
	})
}

// TestCopySkipsPointsWithNoRecordedHash covers the unprovable case.
//
// A point with no file_hash cannot be shown to match the worktree. Treating it
// as copyable would serve a vector whose source content is unknown, so it must
// be skipped and counted for embedding.
func TestCopySkipsPointsWithNoRecordedHash(t *testing.T) {
	wt := filepath.Join(t.TempDir(), "wt")
	mkRepoTree(t, wt, 1)

	parentPoints := []map[string]any{
		{"id": "p0", "file_path": "code/parent/f0.go"}, // no file_hash
	}

	batch, reviewed, skipped := buildCopyBatchSkipping(parentPoints, "parent", "wt", wt, nil)

	if reviewed != 1 {
		t.Errorf("files reviewed: got %d want 1", reviewed)
	}
	if skipped != 1 {
		t.Errorf("a point without a hash must be skipped, skipped=%d", skipped)
	}
	if len(batch) != 0 {
		t.Errorf("unprovable point was copied anyway: %d", len(batch))
	}
}

// TestCopySkipsFileDeletedInTheWorktree covers deletion.
//
// A file the worktree removed still has parent points. Reusing them would make
// a search of the worktree return a file that is not there.
func TestCopySkipsFileDeletedInTheWorktree(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	mkRepoTree(t, parent, 2)
	wt := filepath.Join(t.TempDir(), "wt")
	mkRepoTree(t, wt, 2)
	if err := os.Remove(filepath.Join(wt, "f1.go")); err != nil {
		t.Fatal(err)
	}

	h0, err := fileContentHash(filepath.Join(parent, "f0.go"))
	if err != nil {
		t.Fatal(err)
	}
	h1, err := fileContentHash(filepath.Join(parent, "f1.go"))
	if err != nil {
		t.Fatal(err)
	}
	parentPoints := []map[string]any{
		{"id": "p0", "file_path": "code/parent/f0.go", "file_hash": h0},
		{"id": "p1", "file_path": "code/parent/f1.go", "file_hash": h1},
	}

	batch, _, skipped := buildCopyBatchSkipping(parentPoints, "parent", "wt", wt, nil)

	if skipped != 1 {
		t.Errorf("deleted file must be skipped, skipped=%d", skipped)
	}
	if len(batch) != 1 {
		t.Fatalf("copied points: got %d want 1", len(batch))
	}
	if strings.HasSuffix(batch[0]["file_path"].(string), "f1.go") {
		t.Error("a file deleted in the worktree was copied from the parent")
	}
}

// TestAdoptWritesBothStampsAndCopiesUnchangedFiles is the end-to-end property:
// after adopt, the worktree has points AND the two bookkeeping records that stop
// the drift sweep from reindexing it.
//
// Deleting either stamp is the failure this guards. Measured: index-meta.json
// alone leaves the project "stale" (no fingerprint), so the next sweep
// re-embeds everything the copy saved; the fingerprint alone leaves it unindexed
// and the sweep passes over it as new work.
func TestAdoptWritesBothStampsAndCopiesUnchangedFiles(t *testing.T) {
	fq := &fakeQdrant{}
	srv := httptest.NewServer(fq.handler())
	defer srv.Close()

	parent := filepath.Join(t.TempDir(), "parent")
	mkRepoTree(t, parent, 2)
	wt := filepath.Join(t.TempDir(), "wt")
	mkRepoTree(t, wt, 2)

	// Record the true hashes so both files are copyable.
	var pts []map[string]any
	for i := 0; i < 2; i++ {
		h, err := fileContentHash(filepath.Join(parent, fmt.Sprintf("f%d.go", i)))
		if err != nil {
			t.Fatal(err)
		}
		pts = append(pts, map[string]any{
			"id": fmt.Sprintf("p%d", i), "file_path": fmt.Sprintf("code/parent/f%d.go", i), "file_hash": h,
		})
	}
	fq.seed(pts...)

	dir := t.TempDir()
	cfg := Config{
		Workspace:       "code",
		QdrantEndpoint:  srv.URL,
		QdrantPort:      6334,
		IndexedPath:     filepath.Join(dir, "index-meta.json"),
		StateRecordPath: filepath.Join(dir, "index-state.json"),
		ExcludeDirs:     DefaultExcludeDirs,
	}

	res, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.Copied != 2 {
		t.Errorf("copied: got %d want 2", res.Copied)
	}
	if res.Embedded != 0 {
		t.Errorf("nothing should need embedding for identical trees, got %d", res.Embedded)
	}

	indexed, err := readIndexed(cfg.IndexedPath)
	if err != nil {
		t.Fatalf("read completion: %v", err)
	}
	if _, ok := indexed[wt]; !ok {
		t.Error("adopt did not record pass completion; the sweep will treat the worktree as new")
	}

	state, err := loadIndexState(cfg.StateRecordPath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if _, ok := state.Repos[fingerprintKey(wt)]; !ok {
		t.Error("adopt did not record a fingerprint; the sweep will report the worktree stale forever")
	}

	// The recorded fingerprint must be the worktree's own, so the next sweep
	// sees no drift.
	stale, why, err := state.stale(wt, cfg.ExcludeDirs)
	if err != nil {
		t.Fatalf("stale check: %v", err)
	}
	if stale {
		t.Errorf("freshly adopted worktree reads as stale (%s); the copy would be re-embedded", why)
	}
}

// TestAdoptRefusesParentWithNoPoints guards a copy that would stamp an empty
// worktree as current.
func TestAdoptRefusesParentWithNoPoints(t *testing.T) {
	fq := &fakeQdrant{}
	srv := httptest.NewServer(fq.handler())
	defer srv.Close()

	wt := filepath.Join(t.TempDir(), "wt")
	mkRepoTree(t, wt, 1)
	dir := t.TempDir()
	cfg := Config{
		Workspace: "code", QdrantEndpoint: srv.URL, QdrantPort: 6334,
		IndexedPath: filepath.Join(dir, "m.json"), StateRecordPath: filepath.Join(dir, "s.json"),
		ExcludeDirs: DefaultExcludeDirs,
	}
	if _, err := adoptWorktreeIndex(cfg, "parent", "wt", wt); err == nil {
		t.Fatal("adopting an unindexed parent must fail rather than stamp an empty worktree")
	}
	indexed, _ := readIndexed(cfg.IndexedPath)
	if _, ok := indexed[wt]; ok {
		t.Error("a failed adopt must not record completion")
	}
}

// TestCopySkipsFilesThatDifferFromTheParent is the correctness gate that stops
// a copy from serving the parent's vectors for content the worktree changed.
//
// A worktree is chosen precisely because it diverges. Copying by path alone
// would hand a search of the worktree text that does not exist there - and it
// is silent, because the point carries a path the caller trusts.
//
// This exercises the function that actually decides what gets copied. An earlier version of this test called the leaf hash helper instead
// and passed even with content checking disabled.
func TestCopySkipsFilesThatDifferFromTheParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	mkRepoTree(t, parent, 3)
	wt := filepath.Join(t.TempDir(), "wt")
	mkRepoTree(t, wt, 3)
	// Diverge one file: same path, different bytes.
	if err := os.WriteFile(filepath.Join(wt, "f1.go"), []byte("package main\n\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Two chunks for the changed file and one for each unchanged file, so the
	// per-file check is proven to drop EVERY chunk of a divergent file rather
	// than one point per file.
	var parentPoints []map[string]any
	for i := 0; i < 3; i++ {
		h, err := fileContentHash(filepath.Join(parent, fmt.Sprintf("f%d.go", i)))
		if err != nil {
			t.Fatalf("hash parent f%d: %v", i, err)
		}
		chunks := 1
		if i == 1 {
			chunks = 2
		}
		for c := 0; c < chunks; c++ {
			parentPoints = append(parentPoints, map[string]any{
				"id": fmt.Sprintf("p%d-%d", i, c), "file_path": fmt.Sprintf("code/parent/f%d.go", i), "file_hash": h,
			})
		}
	}

	batch, reviewed, skipped := buildCopyBatchSkipping(parentPoints, "parent", "wt", wt, nil)

	if reviewed != 3 {
		t.Errorf("files reviewed: got %d want 3", reviewed)
	}
	if skipped != 1 {
		t.Errorf("skipped files: got %d want 1 (f1.go diverged)", skipped)
	}
	if len(batch) != 2 {
		t.Errorf("copied points: got %d want 2 (f0 + f2, one chunk each)", len(batch))
	}
	for _, p := range batch {
		if strings.HasSuffix(p["file_path"].(string), "f1.go") {
			t.Errorf("divergent file f1.go was copied from the parent: %v", p["file_path"])
		}
		if !strings.HasPrefix(p["file_path"].(string), "code/wt/") {
			t.Errorf("copied point not repointed to the worktree: %v", p["file_path"])
		}
	}
}

// TestFingerprintMatchesFreshWalk is the property that makes the copy durable.
//
// The stamp written for a copied worktree must equal what the drift sweep would
// compute from disk. If it does not, the project is permanently "stale" and the
// next sweep re-embeds everything the copy was meant to save; or, if absent,
// the sweep reindexes it outright.
func TestFingerprintMatchesFreshWalk(t *testing.T) {
	wt := filepath.Join(t.TempDir(), "wt")
	mkRepoTree(t, wt, 4)
	exclude := []string{"node_modules"}

	want, err := fingerprintOf(wt, exclude)
	if err != nil {
		t.Fatalf("fingerprint worktree: %v", err)
	}
	if !want.Equal(mustFingerprint(t, wt, exclude)) {
		t.Fatal("fingerprint is not reproducible for an unchanged tree")
	}

	// A copy stamped with the parent's fingerprint must read as stale: the two
	// trees have different paths and therefore different digests, and reusing
	// the parent's stamp is exactly the mistake that makes a copy look current
	// when it is not.
	parent := filepath.Join(t.TempDir(), "parent")
	mkRepoTree(t, parent, 4)
	parentFP := mustFingerprint(t, parent, exclude)
	rec := recordedFingerprint{Fingerprint: parentFP}
	isStale, why := rec.diff(want)
	if !isStale {
		t.Fatal("parent fingerprint stamped onto a worktree must not read as current")
	}
	if why == "" {
		t.Error("stale reason must be reported so an operator can act on it")
	}
}

func mustFingerprint(t *testing.T, dir string, exclude []string) Fingerprint {
	t.Helper()
	fp, err := fingerprintOf(dir, exclude)
	if err != nil {
		t.Fatalf("fingerprint %s: %v", dir, err)
	}
	return fp
}

// TestAdoptIsIdempotent guards re-running adopt, which happens for real: the
// wrapper is easy to call twice, and a worktree can be adopted again after the
// parent advances.
//
// Measured defect this replaces: an earlier "idempotence" test only re-applied
// the path rewrite, which is naturally a no-op, so it passed while the real
// operation duplicated. Because every copy gets a FRESH id, a second adopt
// upserts a second set of identical chunks under the worktree - the worktree then
// returns each match twice, and nothing reports an error.
func TestAdoptIsIdempotent(t *testing.T) {
	fq := &fakeQdrant{}
	parent := filepath.Join(t.TempDir(), "parent")
	mkRepoTree(t, parent, 3)
	wt := filepath.Join(t.TempDir(), "wt")
	mkRepoTree(t, wt, 3)

	var pts []map[string]any
	for i := 0; i < 3; i++ {
		h, err := fileContentHash(filepath.Join(parent, fmt.Sprintf("f%d.go", i)))
		if err != nil {
			t.Fatal(err)
		}
		// Two chunks per file, so duplication shows up as 12 rather than 6.
		for c := 0; c < 2; c++ {
			pts = append(pts, map[string]any{
				"id": fmt.Sprintf("p%d-%d", i, c), "file_path": fmt.Sprintf("code/parent/f%d.go", i),
				"file_hash": h, "start_line": c * 10, "end_line": c*10 + 9,
			})
		}
	}
	fq.seed(pts...)

	srv := httptest.NewServer(fq.handler())
	defer srv.Close()

	dir := t.TempDir()
	cfg := Config{
		Workspace: "code", QdrantEndpoint: srv.URL, QdrantPort: 6334,
		IndexedPath: filepath.Join(dir, "m.json"), StateRecordPath: filepath.Join(dir, "s.json"),
		ExcludeDirs: DefaultExcludeDirs,
	}

	first, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("first adopt: %v", err)
	}
	if first.Copied != 6 {
		t.Fatalf("first adopt copied %d, want 6", first.Copied)
	}
	if got := len(fq.projectPoints("code/wt/")); got != 6 {
		t.Fatalf("after first adopt: %d points under the worktree, want 6", got)
	}

	second, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("second adopt: %v", err)
	}
	if got := len(fq.projectPoints("code/wt/")); got != 6 {
		t.Errorf("re-running adopt duplicated the copy: %d points under the worktree, want 6", got)
	}
	if second.Copied != 0 {
		t.Errorf("second adopt reported copying %d points; it should write nothing", second.Copied)
	}
	// The parent is the one thing a copy must never touch.
	if got := len(fq.projectPoints("code/parent/")); got != 6 {
		t.Errorf("parent points changed: %d, want 6", got)
	}
}

// TestFragmentRootFindsParentWorktreeName checks the name derivation against the
// real registry shape: a worktree path is <parent>-worktrees/<branch>, and its
// registered project name is the branch directory, not the qualified form.
// TestAdoptRepointsEveryChunk is the core property: after adopt, no payload
// still names the parent.
//
// Measured failure mode this exists to catch: a copy that leaves chunk payloads
// pointing at the parent makes a scoped search of the worktree return nothing
// while the copy reports success.
func TestAdoptRepointsEveryChunk(t *testing.T) {
	fq, cfg, wt := adoptFixture(t, 2, 2)
	res, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.Copied != 4 {
		t.Fatalf("copied %d, want 4", res.Copied)
	}
	copied := fq.projectPoints("code/wt/")
	if len(copied) != 4 {
		t.Fatalf("points under the worktree: %d, want 4", len(copied))
	}
	for _, p := range copied {
		fp, _ := p["file_path"].(string)
		if !strings.HasPrefix(fp, "code/wt/") {
			t.Errorf("copied point does not name the worktree: %q", fp)
		}
		if strings.Contains(fp, "/parent/") {
			t.Errorf("copied point still names the parent: %q", fp)
		}
	}
}

// TestAdoptCopiesEveryChunkAcrossPages guards partial copies.
//
// A scroll returns at most `limit` points. A parent larger than one page would be
// copied partially while still reporting success, leaving a worktree that looks
// indexed but answers nothing for most of its files.
func TestAdoptCopiesEveryChunkAcrossPages(t *testing.T) {
	fq, cfg, wt := adoptFixture(t, 5, 4)
	res, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.Copied != 20 {
		t.Errorf("copied %d of 20 chunks", res.Copied)
	}
	if got := len(fq.projectPoints("code/wt/")); got != 20 {
		t.Errorf("stored %d of 20 chunks under the worktree", got)
	}
}

// TestAdoptNeverReusesParentIDs guards the hazard that destroyed a parent index.
//
// Measured: adopt copied points carrying the parent's ids, and a collection
// upserts by id, so the worktree's payload replaced the parent's chunk and the
// parent's files disappeared from its own index.
func TestAdoptNeverReusesParentIDs(t *testing.T) {
	fq, cfg, wt := adoptFixture(t, 3, 2)
	if _, err := adoptWorktreeIndex(cfg, "parent", "wt", wt); err != nil {
		t.Fatalf("adopt: %v", err)
	}

	parentIDs := map[string]bool{}
	for _, p := range fq.projectPoints("code/parent/") {
		id, _ := p["id"].(string)
		parentIDs[id] = true
	}
	if len(parentIDs) != 6 {
		t.Fatalf("parent holds %d points, want 6 (the copy must not touch it)", len(parentIDs))
	}
	for _, p := range fq.projectPoints("code/wt/") {
		if id, _ := p["id"].(string); parentIDs[id] {
			t.Fatalf("copied point reused the parent's id %q and would overwrite it", id)
		}
	}
}

// TestAdoptRefusesToStampWhenItCopiedNothing guards the silent empty index.
//
// Measured live: adopt read a parent's 12 real points, recognized none of them
// (a payload-nesting bug), copied zero, and still wrote both stamps - so the
// worktree reported itself indexed while holding no vectors at all, and the
// drift sweep would never repair it because the fingerprint matched disk.
//
// Reviewing files yet copying none means the copy did not work, so it must fail
// loudly instead of stamping.
func TestAdoptRefusesToStampWhenItCopiedNothing(t *testing.T) {
	fq, cfg, wt := adoptFixture(t, 3, 1)
	// Make every parent file diverge, so nothing is copyable but the parent is
	// genuinely indexed and every file was genuinely reviewed.
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(wt, fmt.Sprintf("f%d.go", i)), []byte("package changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	res, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err == nil {
		t.Fatalf("adopt copied %d of %d reviewed files and reported success", res.Copied, res.FilesReviewed)
	}
	if res.FilesReviewed != 3 {
		t.Errorf("files reviewed: got %d want 3", res.FilesReviewed)
	}

	// Nothing may be stamped: a stamp is what makes the sweep skip the project.
	indexed, _ := readIndexed(cfg.IndexedPath)
	if _, ok := indexed[wt]; ok {
		t.Error("a copy that wrote no points recorded pass completion")
	}
	state, _ := loadIndexState(cfg.StateRecordPath)
	if _, ok := state.Repos[fingerprintKey(wt)]; ok {
		t.Error("a copy that wrote no points recorded a fingerprint")
	}
	// And the collection must still be untouched.
	if got := len(fq.projectPoints("code/wt/")); got != 0 {
		t.Errorf("worktree points: %d, want 0", got)
	}
}

// TestAdoptResolvesProjectNamesFromTheRegistry pins the contract that a
// basename guess gets wrong.
//
// Measured against the live registry (342 projects): 15 of 173 worktrees are
// registered under a name that is NOT their path basename, because discovery
// qualifies a colliding basename with parent segments. Two worktrees named
// tagcli-20261129 exist under different parents; four "structured-69e3a7ea"
// differ only by the components path. Deriving the child name from the path
// writes vectors under a project nothing will ever search, and deriving the
// parent name from a "-worktrees" suffix takes 3 worktrees that live under a
// stale path to a same-named project at a different path.
//
// The registry is authoritative in both directions: the child name comes from
// its existing entry, and the parent from the worktree's own .git pointer.
func TestAdoptResolvesProjectNamesFromTheRegistry(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "components", "answer-contracts")
	mkRepoTree(t, parent, 2)
	wt := filepath.Join(t.TempDir(), "handlebar-worktrees", "renovate-69e3a7ea")
	mkRepoTree(t, wt, 2)
	// A real worktree points at its parent's git dir; adopt must follow it
	// rather than trusting the directory name, which here says "handlebar".
	gitdir := filepath.Join(parent, ".git", "worktrees", "renovate-69e3a7ea")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	// mkRepoTree makes .git a directory; a real worktree has a FILE pointing at
	// the parent's git dir, so replace it.
	if err := os.RemoveAll(filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fq := &fakeQdrant{pageLimit: 5}
	for i := 0; i < 2; i++ {
		h, err := fileContentHash(filepath.Join(parent, fmt.Sprintf("f%d.go", i)))
		if err != nil {
			t.Fatal(err)
		}
		fq.seed(map[string]any{
			"id": fmt.Sprintf("p%d", i), "file_path": fmt.Sprintf("code/components-answer-contracts-7be4fb23/f%d.go", i),
			"file_hash": h, "start_line": 0, "end_line": 4,
		})
	}
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	// The registry names both by qualification; neither name is a basename, so
	// resolving either from the path is caught.
	regPath := filepath.Join(dir, "workspace.yaml")
	doc := &registryDoc{Version: 1, Workspaces: map[string]registryWS{"code": {Name: "code", Projects: []registryProj{
		{Name: "components-answer-contracts-7be4fb23", Path: parent},
		{Name: "answer-contracts-worktrees-renovate-69e3a7ea", Path: wt},
	}}}}
	if err := writeRegistry(regPath, doc); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Workspace: "code", QdrantEndpoint: srv.URL, QdrantPort: 6334,
		IndexedPath: filepath.Join(dir, "m.json"), StateRecordPath: filepath.Join(dir, "s.json"),
		ExcludeDirs: DefaultExcludeDirs, RegistryPath: regPath,
	}
	ix := &Indexer{cfg: cfg, qd: newQdrantClient(cfg.QdrantEndpoint, cfg.QdrantPort)}

	res, err := ix.AdoptWorktree(wt, "")
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.ParentName != "components-answer-contracts-7be4fb23" {
		t.Errorf("parent name: got %q want %q (registry entry at the .git-resolved path, not the basename)", res.ParentName, "components-answer-contracts-7be4fb23")
	}
	if res.ChildName != "answer-contracts-worktrees-renovate-69e3a7ea" {
		t.Errorf("child name: got %q want %q (from the registry, not the basename)", res.ChildName, "answer-contracts-worktrees-renovate-69e3a7ea")
	}
	if res.Copied != 2 {
		t.Errorf("copied: got %d want 2", res.Copied)
	}
	// The vectors must land under the name search will use.
	if got := len(fq.projectPoints("code/answer-contracts-worktrees-renovate-69e3a7ea/")); got != 2 {
		t.Errorf("points under the registry name: %d, want 2", got)
	}
	if got := len(fq.projectPoints("code/renovate-69e3a7ea/")); got != 0 {
		t.Errorf("points under the basename guess: %d, want 0", got)
	}
	// The parent must be untouched.
	if got := len(fq.projectPoints("code/components-answer-contracts-7be4fb23/")); got != 2 {
		t.Errorf("parent points changed: %d, want 2", got)
	}
}

// TestAdoptRefusesAnUnregisteredParent pins that a missing registry entry is an
// error, not a guess.
//
// Falling through to the basename would copy under a project nothing searches
// when the parent is unregistered, and the copy would still stamp the worktree
// indexed - the silent empty index again, one step earlier. Measured live, 6 of
// 173 worktrees have a parent that is not in the registry (a repo outside every
// configured root), so this is a reachable state rather than a hypothetical.
func TestAdoptRefusesAnUnregisteredParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "unregistered-repo")
	mkRepoTree(t, parent, 1)
	wt := filepath.Join(t.TempDir(), "unregistered-repo-worktrees", "topic")
	mkRepoTree(t, wt, 1)
	gitdir := filepath.Join(parent, ".git", "worktrees", "topic")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fq := &fakeQdrant{pageLimit: 5}
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	regPath := filepath.Join(dir, "workspace.yaml")
	// The worktree is registered; its parent is not.
	doc := &registryDoc{Version: 1, Workspaces: map[string]registryWS{"code": {Name: "code", Projects: []registryProj{
		{Name: "topic", Path: wt},
	}}}}
	if err := writeRegistry(regPath, doc); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Workspace: "code", QdrantEndpoint: srv.URL, QdrantPort: 6334,
		IndexedPath: filepath.Join(dir, "m.json"), StateRecordPath: filepath.Join(dir, "s.json"),
		ExcludeDirs: DefaultExcludeDirs, RegistryPath: regPath,
	}
	ix := &Indexer{cfg: cfg, qd: newQdrantClient(cfg.QdrantEndpoint, cfg.QdrantPort)}

	_, err := ix.AdoptWorktree(wt, "")
	if err == nil {
		t.Fatal("adopt accepted a parent that is not registered; it would copy under a name search never uses")
	}
	if !strings.Contains(err.Error(), "not a registered project") {
		t.Errorf("error should name the cause, got: %v", err)
	}
	// Nothing may be written or stamped.
	if got := len(fq.projectPoints("code/topic/")); got != 0 {
		t.Errorf("points written for a refused adopt: %d, want 0", got)
	}
	indexed, _ := readIndexed(cfg.IndexedPath)
	if _, ok := indexed[wt]; ok {
		t.Error("a refused adopt recorded pass completion")
	}
}

// TestAdoptRefusesAPathThatIsNotAWorktree pins the entry-point check: a plain
// checkout has no worktree parent, and adopting it would copy a repository onto
// itself.
func TestAdoptRefusesAPathThatIsNotAWorktree(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain-repo")
	mkRepoTree(t, plain, 1)

	// Register the checkout AND its parent directory, so a resolver that fell
	// back to "the enclosing directory is the parent" would resolve both names
	// and get past every other check. The refusal must come from the worktree
	// test itself, and must say so: the alternative is a wrapper that reports a
	// confusing downstream fault for a path the operator simply got wrong.
	regPath := filepath.Join(dir, "workspace.yaml")
	doc := &registryDoc{Version: 1, Workspaces: map[string]registryWS{"code": {Name: "code", Projects: []registryProj{
		{Name: "plain-repo", Path: plain},
		{Name: "containing-dir", Path: dir},
	}}}}
	if err := writeRegistry(regPath, doc); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Workspace: "code", QdrantEndpoint: "http://127.0.0.1:1", QdrantPort: 6334,
		IndexedPath: filepath.Join(dir, "m.json"), StateRecordPath: filepath.Join(dir, "s.json"),
		ExcludeDirs: DefaultExcludeDirs, RegistryPath: regPath,
	}
	ix := &Indexer{cfg: cfg, qd: newQdrantClient(cfg.QdrantEndpoint, cfg.QdrantPort)}

	_, err := ix.AdoptWorktree(plain, "")
	if err == nil {
		t.Fatal("adopt accepted a plain checkout")
	}
	if !strings.Contains(err.Error(), "is not a worktree") {
		t.Errorf("refusal should name the worktree cause, got: %v", err)
	}
}

// TestAdoptLeavesDivergentFilesForTheNextPass is the property the copy path
// cannot satisfy on its own.
//
// adopt copies only the files whose bytes equal the parent's and reports the
// rest as need_embedding, but it stamped the WHOLE-tree fingerprint and
// recorded the worktree as indexed. Measured: after adopting a tree with one
// diverged file, stale() returned false - so the drift sweep saw nothing to do
// and the divergent file was embedded by NO pass, ever. The worktree looked
// indexed and answered searches with the parent's vectors for text it did not
// contain, which is exactly the failure the per-file identity check exists to
// prevent, moved one step later.
//
// The stamp has to mean "the copy ran", not "the tree is current": the copy is
// by construction partial. Recording no fingerprint leaves the worktree stale
// with the unrecorded reason ("stale-baseline"), so the next reconcile picks it
// up at a backfill rank rather than ahead of proven drift.
func TestAdoptLeavesDivergentFilesForTheNextPass(t *testing.T) {
	_, cfg, wt := adoptFixture(t, 2, 2)
	// Diverge one file: same path, different bytes.
	if err := os.WriteFile(filepath.Join(wt, "f1.go"), []byte("package main\n\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.Embedded != 1 {
		t.Fatalf("expected 1 file needing embedding, got %d", res.Embedded)
	}

	// Re-read from disk, as the next reconcile does. Checking the in-memory
	// store would pass even if forget() never saved, which is the difference
	// between "the copy cleared the record" and "the process happens to remember".
	state, err := loadIndexState(cfg.StateRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, stillThere := state.Repos[fingerprintKey(wt)]; stillThere {
		t.Error("the stale fingerprint survived adopt; the next reconcile would read the worktree as current")
	}
	isStale, why, err := state.stale(wt, cfg.ExcludeDirs)
	if err != nil {
		t.Fatal(err)
	}
	if !isStale {
		t.Error("adopt left no drift for the sweep to find, so the divergent file would never be embedded")
	}
	if why != whyUnrecorded {
		t.Errorf("stale reason: got %q want %q (a copy is not a completed pass)", why, whyUnrecorded)
	}
	// The queue reason follows from the verdict: a worktree with a partial copy
	// is unproven baseline work, not proven drift, so it must not outrank a
	// repository whose tree provably moved.
	if got := (StaleRepo{Path: wt, Why: why}).queueReason(); got != "stale-baseline" {
		t.Errorf("queue reason: got %q want %q", got, "stale-baseline")
	}
	// Completion is still recorded: the copy does mean "this project has been
	// looked at", and that is what stops it being queued as brand-new work.
	indexed, err := readIndexed(cfg.IndexedPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := indexed[wt]; !ok {
		t.Error("adopt must still record pass completion")
	}
}

// TestReconcileCompletesAWorktreeAdoptLeftPartiallyCopied is the hand-off test,
// and it exists because the two halves live in different packages of logic.
//
// adopt can only make the worktree's state honest (it clears the fingerprint).
// It must NOT also write the queue: reconcile owns that file and writes it
// under queueMu, and adopt runs inside reconcile, so a second unlocked
// read-modify-write would be a real lost-update window rather than a
// theoretical one. The risk of splitting it this way is that the hand-off is
// silently missing - adopt clears the record, nobody ever queues the worktree,
// and the divergent file is still never embedded. That is what this pins: a
// reconcile AFTER an incomplete adopt must queue the worktree for the pass that
// finishes it.
func TestReconcileCompletesAWorktreeAdoptLeftPartiallyCopied(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	mkRepoTree(t, parent, 2)
	wt := filepath.Join(root, "parent-worktrees", "FEATURE-1")
	mkRepoTree(t, wt, 2)

	// Real worktree pointer, so name resolution follows the same path it does
	// in production rather than a test-only shortcut. mkRepoTree made .git a
	// DIRECTORY (the plain-checkout shape), so it is replaced by the pointer
	// file a worktree actually has.
	if err := os.MkdirAll(filepath.Join(parent, ".git", "worktrees", "FEATURE-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	pointer := "gitdir: " + filepath.Join(parent, ".git", "worktrees", "FEATURE-1") + "\n"
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}

	fq := &fakeQdrant{}
	for i := 0; i < 2; i++ {
		h, err := fileContentHash(filepath.Join(parent, fmt.Sprintf("f%d.go", i)))
		if err != nil {
			t.Fatal(err)
		}
		fq.seed(map[string]any{
			"id": fmt.Sprintf("p%d", i), "file_path": fmt.Sprintf("code/parent/f%d.go", i), "file_hash": h,
		})
	}
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	// Discover first, because the registry adopt resolves names from is
	// populated by reconcile - the same order production follows when a
	// worktree appears under a watched root.
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}

	// Diverge one file: the copy cannot cover it.
	if err := os.WriteFile(filepath.Join(wt, "f1.go"), []byte("package main\n\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ix.AdoptWorktree(wt, "")
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.Embedded == 0 {
		t.Fatalf("setup wrong: expected a divergent file, got a complete copy")
	}

	// The hand-off: adopt cleared the fingerprint, so the worktree must read as
	// unproven rather than current, and the pass that finishes it must actually
	// run. Asserting "an item sits in the queue" would be weaker and wrong: a
	// reconcile that is free to run the pass consumes the entry immediately, so
	// the queue is empty again and the work has been done rather than skipped.
	st, err := loadIndexState(ix.cfg.StateRecordPath)
	if err != nil {
		t.Fatalf("load index state: %v", err)
	}
	if _, stillCurrent := st.Repos[fingerprintKey(wt)]; stillCurrent {
		t.Fatalf("adopt left the worktree recorded as current, so the pass that embeds the divergent file is never owed")
	}
	isStale, why, err := st.stale(wt, ix.cfg.ExcludeDirs)
	if err != nil {
		t.Fatalf("stale verdict: %v", err)
	}
	if !isStale || why != whyUnrecorded {
		t.Fatalf("after a partial adopt: stale=%v why=%q, want stale with %q", isStale, why, whyUnrecorded)
	}

	res2, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("reconcile after adopt: %v", err)
	}
	if !res2.Indexed || filepath.Clean(res2.PassIndexed) != filepath.Clean(wt) {
		t.Fatalf("the pass after a partial adopt ran for %q (indexed=%v), want the worktree: the file adopt could not copy is otherwise never embedded",
			res2.PassIndexed, res2.Indexed)
	}

	// And the pass that ran must have been recorded, so the worktree is not
	// re-embedded forever.
	after, err := loadIndexState(ix.cfg.StateRecordPath)
	if err != nil {
		t.Fatalf("load index state after pass: %v", err)
	}
	if _, recorded := after.Repos[fingerprintKey(wt)]; !recorded {
		t.Error("the completing pass recorded no fingerprint, so the worktree stays stale and re-embeds on every sweep")
	}
}

// TestAdoptThatCopiesEverythingIsCurrent is the other half of the staleness
// contract, and the reason the stamp is conditional rather than simply dropped.
//
// Forgetting the fingerprint on every copy would be easier and wrong: a worktree
// whose files are all identical to the parent is fully indexed by the copy, and
// recording it as never-current would re-embed that whole tree for nothing -
// the exact cost adopt exists to avoid. So the stamp must mean "no pass is
// owed", which is true here and false the moment one file diverges.
func TestAdoptThatCopiesEverythingIsCurrent(t *testing.T) {
	_, cfg, wt := adoptFixture(t, 3, 2)
	// Identical trees: nothing diverges, so the copy is complete.
	res, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.Embedded != 0 {
		t.Fatalf("expected a complete copy, got %d file(s) needing embedding", res.Embedded)
	}

	state, err := loadIndexState(cfg.StateRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	isStale, why, err := state.stale(wt, cfg.ExcludeDirs)
	if err != nil {
		t.Fatal(err)
	}
	if isStale {
		t.Errorf("a complete copy was left stale (%s), so the next pass re-embeds a tree the copy already indexed", why)
	}

	// And it must not be queued behind its own complete copy.
	queue, err := readQueue(cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range queue.Items {
		if filepath.Clean(item.Path) == filepath.Clean(wt) {
			t.Errorf("a complete copy was queued for work it does not need: %+v", item)
		}
	}
}

// TestAdoptClearsAFingerprintAPreviousRunWrote covers the sequence, not the
// single call: adopt completely, then diverge a file, then adopt again.
//
// This is the case that makes the clear load-bearing. The first adopt recorded a
// whole-tree fingerprint because the copy was complete. The second cannot, and
// must actively remove the earlier record - otherwise the honest verdict is
// overridden by a stale line of JSON that nothing rewrites. It is also the
// ordinary history of a worktree: it is created, adopted, and worked in.
func TestAdoptClearsAFingerprintAPreviousRunWrote(t *testing.T) {
	fq, cfg, wt := adoptFixture(t, 2, 2)

	first, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("first adopt: %v", err)
	}
	if first.Embedded != 0 {
		t.Fatalf("expected a complete first copy, %d file(s) needed embedding", first.Embedded)
	}
	// The complete copy is recorded current, so a record exists on disk.
	if state, _ := loadIndexState(cfg.StateRecordPath); state.Repos[fingerprintKey(wt)].Digest == "" {
		t.Fatal("setup wrong: the complete copy recorded no fingerprint")
	}

	// Now the worktree is worked in.
	if err := os.WriteFile(filepath.Join(wt, "f1.go"), []byte("package main\n\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second, err := adoptWorktreeIndex(cfg, "parent", "wt", wt)
	if err != nil {
		t.Fatalf("second adopt: %v", err)
	}
	if second.Embedded != 1 {
		t.Fatalf("second adopt: %d file(s) needing embedding, want 1", second.Embedded)
	}

	state, err := loadIndexState(cfg.StateRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, stillThere := state.Repos[fingerprintKey(wt)]; stillThere {
		t.Error("the earlier fingerprint survived, so the diverged file reads as current and is never embedded")
	}
	isStale, why, err := state.stale(wt, cfg.ExcludeDirs)
	if err != nil {
		t.Fatal(err)
	}
	if !isStale || why != whyUnrecorded {
		t.Errorf("after a partial re-adopt: stale=%v why=%q, want stale with %q", isStale, why, whyUnrecorded)
	}
	// The copied files are still there - clearing the record must not undo the copy.
	// 2 files at 2 chunks each, all transferred by the first adopt.
	if got := len(fq.projectPoints("code/wt/")); got != 4 {
		t.Errorf("points under the worktree: %d, want 4", got)
	}
}

// adoptFixture builds a parent with files x chunksPerFile points, an identical
// worktree, and a config pointing at a fake collection.
func adoptFixture(t *testing.T, files, chunksPerFile int) (*fakeQdrant, Config, string) {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "parent")
	mkRepoTree(t, parent, files)
	wt := filepath.Join(t.TempDir(), "wt")
	mkRepoTree(t, wt, files)

	fq := &fakeQdrant{pageLimit: 3}
	for i := 0; i < files; i++ {
		h, err := fileContentHash(filepath.Join(parent, fmt.Sprintf("f%d.go", i)))
		if err != nil {
			t.Fatal(err)
		}
		for c := 0; c < chunksPerFile; c++ {
			fq.seed(map[string]any{
				"id": fmt.Sprintf("p%d-%d", i, c), "file_path": fmt.Sprintf("code/parent/f%d.go", i),
				"file_hash": h, "start_line": c * 10, "end_line": c*10 + 9,
			})
		}
	}

	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	cfg := Config{
		Workspace: "code", QdrantEndpoint: srv.URL, QdrantPort: 6334,
		IndexedPath: filepath.Join(dir, "m.json"), StateRecordPath: filepath.Join(dir, "s.json"),
		QueuePath:   filepath.Join(dir, "q.json"),
		ExcludeDirs: DefaultExcludeDirs,
	}
	return fq, cfg, wt
}

// TestWorktreeParentByConvention covers the fallback used only when a worktree
// has no usable .git pointer (3 of 173 live worktrees).
//
// The .git path is the normal one and is covered by
// TestAdoptResolvesProjectNamesFromTheRegistry; this pins what happens when it is
// unavailable, including the two shapes that must NOT be read as a worktree: a
// bare "...-worktrees" directory holding no worktree yet, and a repository
// checked out inside a worktrees directory.
func TestWorktreeParentByConvention(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string
		ok   bool
	}{
		{"/proj/x/interface-worktrees/FEATURE-1", "/proj/x/interface", true},
		{"/proj/x/interface-worktree/branch", "/proj/x/interface", true},
		{"/proj/x/interface", "", false},
		{"/proj/x/a-worktrees/b/c", "", false},
		{"/proj/x/a-worktrees", "", false},
	} {
		got, ok := worktreeParentByConvention(tc.path)
		if ok != tc.ok || got != tc.want {
			t.Errorf("worktreeParentByConvention(%q) = %q,%v want %q,%v", tc.path, got, ok, tc.want, tc.ok)
		}
	}
}

// mustJSON renders v as JSON for the fake qdrant handler.
func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(raw)
}

// decodeJSON reads a request body into v.
func decodeJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(v)
}
