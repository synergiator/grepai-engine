package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeGrepai writes an executable that records each invocation, so a reconcile
// can be shown to either run grepai or not.
func fakeGrepai(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "grepai")
	log := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + log + "\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake grepai: %v", err)
	}
	return bin
}

func readCalls(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "calls.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// newTestIndexer builds an Indexer pointed at a fake grepai and a fake qdrant.
func newTestIndexer(t *testing.T, root string, mode Mode) (*Indexer, string) {
	t.Helper()
	dir := t.TempDir()
	bin := fakeGrepai(t, dir)

	// A qdrant that reports the collection as already correct.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"result":{"config":{"params":{"vectors":{"size":1024}}}}}`)
	}))
	t.Cleanup(srv.Close)

	reg := filepath.Join(dir, "state", "workspace.yaml")
	ix := &Indexer{
		cfg: Config{
			Workspace: "code",
			Embedder: EmbedderConfig{
				Provider: "openai", Model: "m", Endpoint: "http://127.0.0.1:11436/v1",
				APIKey: "placeholder", Parallelism: 4,
			},
			Roots:             []Root{{Path: root, Mode: mode}},
			RegistryPath:      reg,
			AllowlistPath:     filepath.Join(dir, "state", "allow"),
			StatePath:         filepath.Join(dir, "state", "completed"),
			QdrantEndpoint:    srv.URL,
			QdrantPort:        6334,
			VectorSize:        1024,
			ReconcileInterval: 1000,
			ExcludeDirs:       DefaultExcludeDirs,
		},
		qd:          newQdrantClient(srv.URL, 6334),
		grepaiBin:   bin,
		grepaiHome:  dir,
		lastIndexed: map[string]time.Time{},
	}
	return ix, dir
}

// TestReconcileIndexesOnlyOnChange is what makes a frequent reconcile cheap:
// a second pass over an unchanged tree must not invoke grepai at all.
func TestReconcileIndexesOnlyOnChange(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	ix, dir := newTestIndexer(t, root, ModeAuto)

	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if !res.Indexed || len(res.Added) != 1 {
		t.Fatalf("first reconcile should index one project: %+v", res)
	}
	if calls := readCalls(t, dir); len(calls) != 1 {
		t.Fatalf("grepai invoked %d times, want 1: %v", len(calls), calls)
	}

	res, err = ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if res.Indexed {
		t.Fatal("an unchanged tree triggered an index run")
	}
	if calls := readCalls(t, dir); len(calls) != 1 {
		t.Fatalf("grepai invoked again on an unchanged tree: %v", calls)
	}
}

// TestReconcilePicksUpNewRepository: a repository appearing on disk is
// registered and indexed on the next pass.
func TestReconcilePicksUpNewRepository(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	ix, _ := newTestIndexer(t, root, ModeAuto)
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}

	mkRepo(t, filepath.Join(root, "two"))
	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 1 || !strings.HasSuffix(res.Added[0], "/two") {
		t.Fatalf("new repository not added: %+v", res)
	}
	if !res.Indexed {
		t.Fatal("adding a repository must trigger an index run")
	}
}

// TestReconcileDropsRemovedRepository: a deleted repository leaves the
// workspace, so its stale vectors stop answering searches.
func TestReconcileDropsRemovedRepository(t *testing.T) {
	root := t.TempDir()
	gone := filepath.Join(root, "gone")
	mkRepo(t, filepath.Join(root, "stays"))
	mkRepo(t, gone)
	ix, _ := newTestIndexer(t, root, ModeAuto)
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || !strings.HasSuffix(res.Removed[0], "/gone") {
		t.Fatalf("removed repository not dropped: %+v", res)
	}
}

// TestReconcileFailureIsReported: a grepai failure must surface in status
// rather than leaving a green service that indexes nothing.
func TestReconcileFailureIsReported(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	ix, dir := newTestIndexer(t, root, ModeAuto)

	// Replace the fake with one that fails.
	if err := os.WriteFile(filepath.Join(dir, "grepai"), []byte("#!/bin/sh\necho boom >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Reconcile(context.Background()); err == nil {
		t.Fatal("grepai failure was not reported")
	}
	if ix.Status().LastError == "" {
		t.Fatal("failure not visible in status")
	}
}

// TestAdmitRejectsPathOutsideRoots: an allowlist entry for a path nothing will
// discover is a silent no-op, so it is refused instead.
func TestAdmitRejectsPathOutsideRoots(t *testing.T) {
	root := t.TempDir()
	ix, _ := newTestIndexer(t, root, ModeRequest)

	eligible, err := ix.Admit("/somewhere/else")
	if err != nil {
		t.Fatal(err)
	}
	if eligible {
		t.Fatal("a path outside every root was accepted")
	}
}

// TestAdmitMakesRequestRepoDiscoverable is the on-request half of the
// lifecycle: after admission the repository is indexed like any other.
func TestAdmitMakesRequestRepoDiscoverable(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "wanted")
	mkRepo(t, repo)
	ix, _ := newTestIndexer(t, root, ModeRequest)

	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Admitted != 0 {
		t.Fatalf("request-mode root admitted %d before being asked", res.Admitted)
	}

	eligible, err := ix.Admit(repo)
	if err != nil || !eligible {
		t.Fatalf("Admit: eligible=%v err=%v", eligible, err)
	}
	res, err = ix.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Admitted != 1 || !res.Indexed {
		t.Fatalf("admitted repository not indexed: %+v", res)
	}
}

// TestFreshRegistryGetsUsableEmbedder is a regression test for a real
// deployment failure: on a fresh registry there is nothing to preserve, so an
// empty embedder was written and grepai failed with "unknown embedding
// provider" while the service reported healthy. A fresh registry must be
// seeded from config.
func TestFreshRegistryGetsUsableEmbedder(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	ix, _ := newTestIndexer(t, root, ModeAuto)

	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	doc, err := readRegistry(ix.cfg.RegistryPath)
	if err != nil {
		t.Fatalf("readRegistry: %v", err)
	}
	ws := doc.Workspaces["code"]
	if ws.Embedder.Provider == "" {
		t.Fatal("fresh registry written with an empty embedder: grepai would index nothing")
	}
	if ws.Embedder.Endpoint == "" {
		t.Fatal("embedder has no endpoint: grepai would bypass the adapter")
	}
	if ws.Store.Backend != "qdrant" {
		t.Fatalf("store backend %q, want qdrant", ws.Store.Backend)
	}
}

// TestInterruptedBackfillResumes is a regression test for a real deployment
// failure: indexing ran only when the project set changed, so an interrupted
// backfill was never retried. The registry was already correct, every reconcile
// reported "no change", and the workspace sat at 1 of 320 projects through four
// redeploys while the service reported healthy.
func TestInterruptedBackfillResumes(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	mkRepo(t, filepath.Join(root, "two"))
	ix, dir := newTestIndexer(t, root, ModeAuto)

	// First reconcile completes the pass and records it.
	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if !res.Indexed {
		t.Fatal("the first pass did not index")
	}
	runs := len(readCalls(t, dir))

	// Now simulate an interruption: no recorded completion, same project set.
	if err := os.Remove(ix.cfg.StatePath); err != nil {
		t.Fatalf("remove completion state: %v", err)
	}

	res, err = ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if !res.Indexed {
		t.Fatal("an incomplete pass was not retried: the workspace can never finish indexing")
	}
	if len(readCalls(t, dir)) != runs+1 {
		t.Fatalf("index ran %d times, want %d", len(readCalls(t, dir)), runs+1)
	}

	// And once completed, an unchanged set must NOT re-index: that is the
	// behaviour the original guard was protecting, and it must survive.
	before := len(readCalls(t, dir))
	res, err = ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("third Reconcile: %v", err)
	}
	if res.Indexed {
		t.Fatal("an unchanged, completed set was re-indexed")
	}
	if len(readCalls(t, dir)) != before {
		t.Fatalf("index ran again on an unchanged completed set: %d -> %d", before, len(readCalls(t, dir)))
	}
}

// TestCompletionIsNotRecordedWhenThePassFails: recording completion after a
// failed pass would permanently mark a half-indexed set as done.
func TestCompletionIsNotRecordedWhenThePassFails(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	ix, dir := newTestIndexer(t, root, ModeAuto)
	// Make the fake grepai fail, as a provider outage would.
	bin := filepath.Join(dir, "grepai")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := ix.Reconcile(context.Background()); err == nil {
		t.Fatal("a failing index run reported success")
	}
	if got := completedFingerprint(ix.cfg.StatePath); got != "" {
		t.Fatalf("a failed pass recorded completion: %q", got)
	}
}

// TestStatusAnswersDuringAReconcile is a regression test for a real deployment
// failure: Status() took the same mutex a reconcile holds for its whole
// duration, so /status hung for minutes while a large project was indexed -
// exactly when an operator most needs it. It read as a broken service.
func TestStatusAnswersDuringAReconcile(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	ix, dir := newTestIndexer(t, root, ModeAuto)

	// Replace the fake grepai with one that blocks until the test releases it,
	// so the reconcile is definitely still in progress when Status is called.
	gate := filepath.Join(dir, "release")
	ready := filepath.Join(dir, "running")
	t.Setenv("PASS_GATE", gate)
	t.Setenv("PASS_READY", ready)
	script := "#!/bin/sh\n" +
		": > \"$PASS_READY\"\n" +
		"while [ ! -f \"$PASS_GATE\" ]; do sleep 0.02; done\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "grepai"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		_, _ = ix.Reconcile(ctx)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !os.IsNotExist(err) || time.Now().After(deadline) {
			t.Fatalf("fake grepai did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	answered := make(chan Status, 1)
	go func() { answered <- ix.Status() }()

	select {
	case s := <-answered:
		if !s.Indexing {
			t.Fatal("status answered but did not report the pass as in progress")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Status() blocked while a reconcile was in progress: /status would hang during an index run")
	}

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-done
}
