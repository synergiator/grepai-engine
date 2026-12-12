package indexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Indexer reconciles the workspace with the repositories on disk.
type Indexer struct {
	cfg Config
	qd  *qdrantClient

	grepaiBin string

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

	lastErr error
	lastRun time.Time
	current string
}

// setRunState records the outcome of a reconcile under stateMu, so a status
// scrape never blocks on the reconcile itself.
func (ix *Indexer) setRunState(err error, current string) {
	ix.stateMu.Lock()
	defer ix.stateMu.Unlock()
	ix.lastErr = err
	ix.current = current
	if current != "" {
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
	if cfg.MaxPassAttempts < 1 {
		return nil, fmt.Errorf("max pass attempts must be positive")
	}
	return &Indexer{
		cfg:       cfg,
		qd:        newQdrantClient(cfg.QdrantEndpoint, cfg.QdrantPort),
		grepaiBin: bin,
	}, nil
}

// ReconcileResult describes what one reconcile changed.
type ReconcileResult struct {
	Discovered  int
	Admitted    int
	Added       []string
	Removed     []string
	Indexed     bool
	QueueDepth  int
	PassIndexed string
	PassFailed  string
}

// Reconcile updates the search registry and runs at most one pending pass.
func (ix *Indexer) Reconcile(ctx context.Context) (res ReconcileResult, runErr error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	defer func() { ix.setRunState(runErr, "") }()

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

	_, err = SetProjects(ix.cfg.RegistryPath, ix.cfg.Workspace, repos, store, embedder)
	if err != nil {
		return res, fmt.Errorf("write registry: %w", err)
	}

	res.Added, res.Removed = diffPaths(before, repos)
	res.Admitted = len(repos)

	indexed, err := readIndexed(ix.cfg.IndexedPath)
	if err != nil {
		return res, fmt.Errorf("read pass completion: %w", err)
	}
	queue, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		return res, fmt.Errorf("read index queue: %w", err)
	}
	admitted := make(map[string]Repo, len(repos))
	for _, repo := range repos {
		admitted[repo.Path] = repo
	}
	oldDepth := len(queue.Items)
	queue.Items = slices.DeleteFunc(queue.Items, func(item QueueItem) bool {
		if _, ok := admitted[item.Path]; ok {
			return false
		}
		log.Printf("indexer: dropping queued %s: repository no longer discovered or admitted", item.Path)
		return true
	})
	queueChanged := len(queue.Items) != oldDepth
	indexedChanged := false
	for path := range indexed {
		if _, ok := admitted[path]; !ok {
			delete(indexed, path)
			indexedChanged = true
		}
	}
	if indexedChanged {
		if err := writeIndexJSON(ix.cfg.IndexedPath, indexed); err != nil {
			return res, fmt.Errorf("remove stale pass completion: %w", err)
		}
	}
	for _, repo := range repos {
		if _, ok := indexed[repo.Path]; !ok && queue.enqueue(repo.Path, "discover") {
			queueChanged = true
		}
	}
	// Persist ranks before starting a pass so a shutdown can't lose pending work.
	if queueChanged {
		if err := writeQueue(ix.cfg.QueuePath, queue); err != nil {
			return res, fmt.Errorf("persist pending index passes: %w", err)
		}
	}
	res.QueueDepth = len(queue.Items)
	item, ok := queue.head()
	if !ok {
		if len(res.Added)+len(res.Removed) > 0 {
			return res, recordCompletion(ix.cfg.StatePath, fingerprint(repos))
		}
		return res, nil
	}

	// The collection must exist at the right width BEFORE grepai is invoked,
	// or grepai creates it at 1536 and every write fails.
	ix.setRunState(nil, item.Path)
	if err := ix.qd.ensureCollection(collectionNameFor(ix.cfg.Workspace), ix.cfg.VectorSize); err != nil {
		return res, err
	}

	if err := ix.runPass(ctx, admitted[item.Path]); err != nil {
		// A cancelled pass is a fault of the repository, not of the process.
		// Before this distinction existed, a hung child produced no error at
		// all and the loop stalled; a child killed at the deadline produces
		// this error, and it must take the same retry/defer path a failing
		// child takes. Only a cancelled parent is a genuine shutdown, and the
		// pass deadline is derived from ctx, so the two are distinguishable.
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		res.PassFailed = item.Path
		queue.deferToTail(item.Path, err, ix.cfg.MaxPassAttempts)
		if writeErr := writeQueue(ix.cfg.QueuePath, queue); writeErr != nil {
			return res, fmt.Errorf("pass failed (%v); persist its retry: %w", err, writeErr)
		}
		return res, fmt.Errorf("index %s: %w", item.Path, err)
	}

	indexed[item.Path] = time.Now()
	if err := writeIndexJSON(ix.cfg.IndexedPath, indexed); err != nil {
		return res, fmt.Errorf("record pass completion: %w", err)
	}
	if len(queue.Items) == 1 {
		if err := recordCompletion(ix.cfg.StatePath, fingerprint(repos)); err != nil {
			return res, fmt.Errorf("record workspace completion: %w", err)
		}
	}
	queue.remove(item.Path)
	if err := writeQueue(ix.cfg.QueuePath, queue); err != nil {
		return res, fmt.Errorf("remove completed pass from queue: %w", err)
	}
	res.QueueDepth = len(queue.Items)
	res.Indexed = true
	res.PassIndexed = item.Path
	return res, nil
}

func (ix *Indexer) invokeGrepaiIndex(ctx context.Context, home string, own Ownership) error {
	cmd := exec.CommandContext(ctx, ix.grepaiBin, "index", "--workspace", ix.cfg.Workspace)
	// Kill the whole process group, not just the direct child. grepai spawns
	// helpers, and signalling only the parent leaves them running while the
	// parent's exit is reported as success, so the pass reports a timeout and
	// the children keep consuming CPU. A dedicated group also stops the signal
	// from reaching this process, which shares no group with it.
	//
	// The group and the ownership credential are the SAME field, so they are
	// composed in one assignment below, after own is known. Writing them as two
	// assignments silently drops the first: that is how this fix was reverted
	// once by a git merge that reported "Automatic merge went well".
	cmd.Cancel = func() error { return killProcessGroup(cmd.Process) }
	// Cancel is asynchronous: give the group a bounded window to die before
	// Wait gives up, or a child that ignores the signal hangs the pass again.
	cmd.WaitDelay = 10 * time.Second
	cmd.Env = append(os.Environ(), "HOME="+home)
	// Run as the repository's owner so the index and locks this writes stay
	// usable by that user. See owner.go for why this cannot be a chown. The
	// process group is applied at the same time because SysProcAttr holds both
	// and only one assignment can win.
	cmd.SysProcAttr = withProcessGroup(own.credential())
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 800 {
			msg = msg[len(msg)-800:]
		}
		// A deadline is the only failure that leaves no output from the child,
		// so name it explicitly rather than reporting a bare "signal: killed".
		// Distinguish it from a parent shutdown: the pass context derives from
		// the parent, so both cancellations land here, and telling an operator
		// that a shutdown "exceeded the deadline" sends them hunting a timeout
		// that never fired.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("grepai index for %s exceeded its %s deadline and was killed: %w",
				ix.cfg.Workspace, ix.cfg.PassTimeout, ctx.Err())
		}
		if ctx.Err() != nil {
			return fmt.Errorf("grepai index for %s was cancelled: %w", ix.cfg.Workspace, ctx.Err())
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

// Prioritise moves a repository to the head of the index queue, admitting it
// first when it is under a request-mode root.
//
// It reports whether the path is queued. A path outside every configured root
// is refused, and so is a path that is no longer on disk: both would otherwise
// sit at the head as an item no pass can complete, spending an attempt on every
// reconcile and stalling every repository behind them.
//
// Refusing with a nil error is deliberate. "Not eligible" is a fact the caller
// must report, not a failure of the call, and conflating the two leaves a human
// waiting on a request that can never be honoured.
func (ix *Indexer) Prioritise(path string) (bool, error) {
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

	// A queued path that has since been deleted cannot be indexed, so a jump
	// would only move an unrunnable item to the front.
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}

	if _, err := ix.Admit(path); err != nil {
		return false, err
	}

	queue, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		return false, err
	}
	queue.prioritise(path, "priority")
	if err := writeQueue(ix.cfg.QueuePath, queue); err != nil {
		return false, err
	}
	return true, nil
}

// Position reports the 1-based place of path in the queue. The second result
// is false when the path is not queued, which is the difference between "waiting
// at position 12" and "not queued at all".
func (ix *Indexer) Position(path string) (int, bool) {
	path = strings.TrimRight(path, "/")
	queue, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		return 0, false
	}
	idx := queue.index(path)
	if idx < 0 {
		return 0, false
	}
	return idx + 1, true
}

// Queue returns a copy of the pending passes, head first.
func (ix *Indexer) Queue() []QueueItem {
	queue, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		return nil
	}
	return slices.Clone(queue.Items)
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
	Current    string
	QueueDepth int
	Interval   time.Duration
	VectorSize int
}

func (ix *Indexer) Status() Status {
	// Deliberately does NOT take ix.mu: that is held for the whole duration of
	// a reconcile, which is exactly when status is most wanted. This reads the
	// registry from disk, which is written atomically by the reconcile, so a
	// concurrent reader sees either the old or the new file and never a torn
	// one.
	projs, registryErr := ProjectsOf(ix.cfg.RegistryPath, ix.cfg.Workspace)
	queue, queueErr := readQueue(ix.cfg.QueuePath)

	ix.stateMu.Lock()
	lastRun, lastErr, current := ix.lastRun, ix.lastErr, ix.current
	ix.stateMu.Unlock()

	s := Status{
		Workspace:  ix.cfg.Workspace,
		Roots:      ix.cfg.Roots,
		Projects:   projs,
		LastRun:    lastRun,
		Indexing:   current != "",
		Current:    current,
		Interval:   ix.cfg.ReconcileInterval,
		VectorSize: ix.cfg.VectorSize,
	}
	if lastErr != nil {
		s.LastError = lastErr.Error()
	} else if registryErr != nil {
		s.LastError = registryErr.Error()
	} else if queueErr != nil {
		s.LastError = queueErr.Error()
	}
	if queue != nil {
		s.QueueDepth = len(queue.Items)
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
	ticker := time.NewTicker(ix.cfg.ReconcileInterval)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil && ix.reconcileAndLog(ctx) {
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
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
		}
	}
}

func (ix *Indexer) reconcileAndLog(ctx context.Context) bool {
	res, err := ix.Reconcile(ctx)
	if err != nil {
		log.Printf("indexer: reconcile failed: %v", err)
		return false
	}
	if len(res.Added) == 0 && len(res.Removed) == 0 && !res.Indexed {
		return false
	}
	log.Printf("indexer: %d projects, +%d -%d, indexed=%q queue=%d",
		res.Admitted, len(res.Added), len(res.Removed), res.PassIndexed, res.QueueDepth)
	for _, p := range res.Added {
		log.Printf("indexer: added %s", p)
	}
	for _, p := range res.Removed {
		log.Printf("indexer: removed %s", p)
	}
	return res.QueueDepth > 0
}
