package indexer

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// Indexer reconciles the workspace with the repositories on disk.
type Indexer struct {
	cfg Config
	qd  *qdrantClient

	// grepaiBin and grepaiHome describe how to invoke grepai so it sees the
	// same registry this process writes. grepai resolves its registry from
	// $HOME, so both must agree or the index run reads a different file.
	grepaiBin  string
	grepaiHome string

	// mu serialises reconciles. Two concurrent runs would race on the
	// registry and on the same Qdrant collection.
	mu sync.Mutex

	// stateMu guards the status fields below, and is held only for the short
	// assignments that update them.
	//
	// It is separate from mu because a reconcile holds mu for its whole
	// duration - minutes, while a large project is embedded. Status() taking mu
	// made /status hang for exactly as long as the operation an operator most
	// wants to observe, which reads as a broken service at the worst moment.
	stateMu sync.Mutex

	// lastIndexed records when each project path was last processed, for the
	// status surface.
	lastIndexed map[string]time.Time
	lastErr     error
	lastRun     time.Time
	// indexing reports whether a pass is in progress, so status can say so
	// instead of appearing stalled.
	indexing bool
}

// setRunState records the outcome of a reconcile under stateMu, so a status
// scrape never blocks on the reconcile itself.
func (ix *Indexer) setRunState(err error, indexing bool) {
	ix.stateMu.Lock()
	defer ix.stateMu.Unlock()
	ix.lastErr = err
	ix.indexing = indexing
	if indexing {
		return
	}
	ix.lastRun = time.Now()
}

// New builds an indexer and resolves the grepai binary once, failing early if
// it is missing: a reconciler that cannot index would otherwise report success
// for every reconcile while changing nothing.
func New(cfg Config) (*Indexer, error) {
	bin, err := exec.LookPath("grepai")
	if err != nil {
		return nil, fmt.Errorf("grepai not found in PATH: %w", err)
	}
	home := os.Getenv("HOME")
	if home == "" {
		return nil, fmt.Errorf("HOME is not set: grepai would read a different registry")
	}
	return &Indexer{
		cfg:         cfg,
		qd:          newQdrantClient(cfg.QdrantEndpoint, cfg.QdrantPort),
		grepaiBin:   bin,
		grepaiHome:  home,
		lastIndexed: map[string]time.Time{},
	}, nil
}

// ReconcileResult describes what one reconcile changed.
type ReconcileResult struct {
	Discovered int
	Admitted   int
	Added      []string
	Removed    []string
	Indexed    bool
}

// Reconcile brings the workspace in line with disk.
//
// The registry is rewritten only when the project set actually changed, and
// indexing runs only when the registry changed. That is what makes a
// high-frequency reconcile cheap: on a quiet tree it costs one directory walk
// and no embedding work.
func (ix *Indexer) Reconcile(ctx context.Context) (ReconcileResult, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()

	var res ReconcileResult

	allow, err := readAllowlist(ix.cfg.AllowlistPath)
	if err != nil {
		return res, fmt.Errorf("read allowlist: %w", err)
	}
	repos, err := Discover(ix.cfg.Roots, allow, ix.cfg.ExcludeDirs)
	if err != nil {
		return res, fmt.Errorf("discover repositories: %w", err)
	}
	res.Discovered = len(repos)

	before, err := ProjectsOf(ix.cfg.RegistryPath, ix.cfg.Workspace)
	if err != nil {
		return res, fmt.Errorf("read registry: %w", err)
	}

	store := registryStore{Backend: "qdrant", Qdrant: registryQdrant{
		Endpoint: ix.cfg.QdrantEndpoint,
		Port:     ix.cfg.QdrantPort,
	}}
	embedder := registryEmbedder{
		Provider:    ix.cfg.Embedder.Provider,
		Model:       ix.cfg.Embedder.Model,
		Endpoint:    ix.cfg.Embedder.Endpoint,
		APIKey:      ix.cfg.Embedder.APIKey,
		Parallelism: ix.cfg.Embedder.Parallelism,
	}

	changed, err := SetProjects(ix.cfg.RegistryPath, ix.cfg.Workspace, repos, store, embedder)
	if err != nil {
		return res, fmt.Errorf("write registry: %w", err)
	}

	res.Added, res.Removed = diffPaths(before, repos)
	res.Admitted = len(repos)

	// A pass is needed when the set changed OR the current set has never been
	// indexed to the end. The second condition is what makes an interrupted
	// backfill resume: without it the registry is already correct, so every
	// reconcile reports no change and a half-indexed workspace stays that way
	// while looking healthy.
	want := fingerprint(repos)
	needIndex := changed || completedFingerprint(ix.cfg.StatePath) != want
	if !needIndex {
		ix.setRunState(nil, false)
		return res, nil
	}

	// From here the pass may take minutes. Status reports "indexing" rather
	// than blocking, so an operator can see progress instead of a hung call.
	ix.setRunState(nil, true)

	// The collection must exist at the right width BEFORE grepai is invoked,
	// or grepai creates it at 1536 and every write fails.
	if err := ix.qd.ensureCollection(collectionNameFor(ix.cfg.Workspace), ix.cfg.VectorSize); err != nil {
		ix.setRunState(err, false)
		return res, err
	}

	if err := ix.runIndex(ctx); err != nil {
		ix.setRunState(err, false)
		return res, err
	}
	// Only now is the set indexed to the end. Recorded after the pass, so an
	// interrupted run leaves the previous fingerprint in place and is retried.
	if err := recordCompletion(ix.cfg.StatePath, want); err != nil {
		ix.setRunState(err, false)
		return res, fmt.Errorf("record completion: %w", err)
	}

	now := time.Now()
	ix.stateMu.Lock()
	for _, r := range repos {
		ix.lastIndexed[r.Path] = now
	}
	ix.stateMu.Unlock()
	ix.setRunState(nil, false)
	res.Indexed = true
	return res, nil
}

// runIndex invokes grepai to update the workspace index.
//
// It runs as a subprocess rather than reimplementing chunking, and it inherits
// this process's HOME so grepai reads the registry written just above.
func (ix *Indexer) runIndex(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, ix.grepaiBin, "index", "--workspace", ix.cfg.Workspace)
	cmd.Env = append(os.Environ(), "HOME="+ix.grepaiHome)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 800 {
			msg = msg[len(msg)-800:]
		}
		return fmt.Errorf("grepai index failed: %w: %s", err, msg)
	}
	return nil
}

// Admit adds a path to the allowlist, so a request root admits it on the next
// reconcile. It reports whether the path is under any configured root at all,
// which is the difference between "not yet requested" and "not eligible".
func (ix *Indexer) Admit(path string) (bool, error) {
	path = strings.TrimRight(path, "/")
	eligible := false
	for _, r := range ix.cfg.Roots {
		if strings.HasPrefix(path+"/", strings.TrimRight(r.Path, "/")+"/") {
			eligible = true
			break
		}
	}
	if !eligible {
		return false, nil
	}
	allow, err := readAllowlist(ix.cfg.AllowlistPath)
	if err != nil {
		return true, err
	}
	if allow[path] {
		return true, nil
	}
	allow[path] = true
	return true, writeAllowlist(ix.cfg.AllowlistPath, allow)
}

// Status is the operator-facing view of the indexer.
type Status struct {
	Workspace string
	Roots     []Root
	Projects  []string
	LastRun   time.Time
	LastError string
	// Indexing is true while a pass is running, so a caller can tell a long
	// pass from a stalled one.
	Indexing   bool
	Interval   time.Duration
	VectorSize int
}

func (ix *Indexer) Status() Status {
	// Deliberately does NOT take ix.mu: that is held for the whole duration of
	// a reconcile, which is exactly when status is most wanted. This reads the
	// registry from disk, which is written atomically by the reconcile, so a
	// concurrent reader sees either the old or the new file and never a torn
	// one.
	projs, _ := ProjectsOf(ix.cfg.RegistryPath, ix.cfg.Workspace)

	ix.stateMu.Lock()
	lastRun, lastErr, indexing := ix.lastRun, ix.lastErr, ix.indexing
	ix.stateMu.Unlock()

	s := Status{
		Workspace:  ix.cfg.Workspace,
		Roots:      ix.cfg.Roots,
		Projects:   projs,
		LastRun:    lastRun,
		Indexing:   indexing,
		Interval:   ix.cfg.ReconcileInterval,
		VectorSize: ix.cfg.VectorSize,
	}
	if lastErr != nil {
		s.LastError = lastErr.Error()
	}
	return s
}

// diffPaths reports which repository paths were added and removed.
func diffPaths(before []string, after []Repo) (added, removed []string) {
	was := make(map[string]bool, len(before))
	for _, p := range before {
		was[p] = true
	}
	now := make(map[string]bool, len(after))
	for _, r := range after {
		now[r.Path] = true
		if !was[r.Path] {
			added = append(added, r.Path)
		}
	}
	for _, p := range before {
		if !now[p] {
			removed = append(removed, p)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

// Run reconciles immediately and then on every trigger, with a periodic
// safety net so an out-of-band change cannot go unnoticed forever.
func (ix *Indexer) Run(ctx context.Context, trigger <-chan struct{}) {
	ix.reconcileAndLog(ctx)
	ticker := time.NewTicker(ix.cfg.ReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ix.reconcileAndLog(ctx)
		case <-trigger:
			// Coalesce a burst into one reconcile: a checkout produces
			// hundreds of events and each reconcile walks the tree.
			if ix.cfg.Debounce > 0 {
				timer := time.NewTimer(ix.cfg.Debounce)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			ix.reconcileAndLog(ctx)
		}
	}
}

func (ix *Indexer) reconcileAndLog(ctx context.Context) {
	res, err := ix.Reconcile(ctx)
	if err != nil {
		log.Printf("indexer: reconcile failed: %v", err)
		return
	}
	if len(res.Added) == 0 && len(res.Removed) == 0 && !res.Indexed {
		return
	}
	log.Printf("indexer: %d projects, +%d -%d, indexed=%v",
		res.Admitted, len(res.Added), len(res.Removed), res.Indexed)
	for _, p := range res.Added {
		log.Printf("indexer: added %s", p)
	}
	for _, p := range res.Removed {
		log.Printf("indexer: removed %s", p)
	}
}
