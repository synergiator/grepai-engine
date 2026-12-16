package indexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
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

	// queueMu guards the queue file. It is held only for the read-modify-write
	// itself (microseconds), and must not be confused with mu.
	//
	// A reconcile reads the queue, then spends minutes indexing before writing
	// it back. A prioritise that edited the file in that window was overwritten
	// when the reconcile flushed its stale copy: the operator was told
	// "position 1" and lost the jump on the next pass. Holding queueMu for the
	// short edit, and re-reading the queue under it before every reconcile
	// write, is what makes a concurrent jump durable.
	//
	// Lock order everywhere is mu -> queueMu. Nothing takes queueMu then mu, so
	// this cannot deadlock. queueMu must never be held across a pass.
	queueMu sync.Mutex

	lastErr error
	lastRun time.Time
	current string
	// attribution is the provider split of the pass just finished, kept so the
	// status surface can answer "was this index assembled from more than one
	// source" without re-reading the adapter.
	attribution PassAttribution
	// stale is the repository set the last reconcile found drifted from its
	// recorded fingerprint, kept so /status can report drift without walking
	// 352k files on every scrape.
	stale []StaleRepo
	// staleDisabledLogged keeps a missing state path from logging on every
	// two-minute reconcile.
	staleDisabledLogged bool
	// copied, embedded are what the most recent pass got from adopt versus what
	// it had to embed. Kept for the same reason as attribution: a pass that
	// copied 900 files is the feature working, and it is otherwise
	// indistinguishable from a pass that embedded 900 files slowly.
	copiedPoints, adoptPendingFiles int
	adopted                         bool
	// copyKnown distinguishes "no pass yet" from "a pass that copied nothing".
	copyKnown bool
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

// setRunStateAttribution records the provider split of the pass that just ran.
func (ix *Indexer) setRunStateAttribution(a PassAttribution) {
	ix.stateMu.Lock()
	defer ix.stateMu.Unlock()
	ix.attribution = a
}

// setRunStateCopy records what the last pass copied versus embedded.
//
// Separate lock acquisition from the other setters because it is written at a
// different point in the pass (before grepai runs, when the copy is known).
func (ix *Indexer) setRunStateAdoption(adopted bool, copiedPoints, pendingFiles int) {
	ix.stateMu.Lock()
	defer ix.stateMu.Unlock()
	ix.adopted, ix.copiedPoints, ix.adoptPendingFiles = adopted, copiedPoints, pendingFiles
	ix.copyKnown = true
}

// setRunStateStale records the drifted repositories the last reconcile found.
// Kept separate from the pass outcome: a cycle can find drift and run no pass,
// or run a pass and find no further drift, and /status has to report both.
func (ix *Indexer) setRunStateStale(stale []StaleRepo) {
	ix.stateMu.Lock()
	defer ix.stateMu.Unlock()
	ix.stale = stale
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
	// Stale names the repositories whose working tree no longer matches the
	// fingerprint recorded at their last pass, and is the count behind the
	// status field of the same name. A stale repository is enqueued, so this
	// is what the reconcile noticed this cycle, not what will remain stale
	// after the passes run.
	Stale []StaleRepo
	// Attribution is which provider served the pass just run, measured by
	// diffing the adapter's cumulative counters around it. Unknown when no
	// pass ran or the adapter could not be scraped.
	Attribution PassAttribution
	// PassAdopted reports whether this pass copied a parent index at all.
	//
	// It exists because the two counts below are both zero for an ordinary
	// repository, and "adopt did not apply" and "adopt applied and had nothing
	// to do" are different facts about the engine.
	PassAdopted bool
	// PassCopiedPoints is how many POINTS adopt moved from the parent index.
	// Points, not files: a file with several chunks contributes several.
	PassCopiedPoints int
	// PassAdoptPendingFiles is how many worktree files still needed a real
	// embedding after the copy - adopt's own view, in FILES.
	//
	// Deliberately not called "embedded": it is not a count of what the pass
	// embedded. For a repository that is not a worktree it is always zero even
	// though the pass embeds the whole tree, so a field named for embedding
	// would report the opposite of the truth there.
	PassAdoptPendingFiles int
}

// Reconcile updates the search registry and runs at most one pending pass.
func (ix *Indexer) Reconcile(ctx context.Context) (res ReconcileResult, runErr error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	defer func() {
		// A no-op reconcile says nothing about which provider served the last
		// pass, so it must not erase that answer. Only an executed pass
		// replaces the recorded attribution - including with "unknown" when it
		// could not be measured, which is itself the finding.
		if res.Indexed {
			ix.setRunStateAttribution(res.Attribution)
			ix.setRunStateAdoption(res.PassAdopted, res.PassCopiedPoints, res.PassAdoptPendingFiles)
		}
		ix.setRunState(runErr, "")
	}()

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
		if _, ok := indexed[repo.Path]; ok {
			continue
		}
		if queue.enqueue(repo.Path, discoveryReason(repo.Path, indexed)) {
			queueChanged = true
		}
	}
	// A repository that has been indexed is not therefore current. Nothing else
	// in this process notices a file edited in place: the inotify fast path
	// watches directory boundaries and stops at each repository root, so an
	// edit inside a checkout produces no event at all, and the enqueue above
	// skips anything already in the completion map.
	//
	// Measured on the deploying estate before this existed: 25 of 51 files in
	// the grepai-engine checkout had drifted from what search answered with,
	// and passes recorded over 72 hours were almost entirely "repository
	// appeared" rather than "repository changed".
	//
	// The sweep costs one stat walk per repository - 2.3 s for 321
	// repositories and 352k files - so it fits inside a 2-minute reconcile.
	// Enqueuing only the changed ones keeps the cost of an unchanged estate at
	// the walk alone, because grepai then skips unchanged files by content
	// hash.
	// A detector that cannot remember what it saw is a reindex loop, not a
	// detector: every repository would read as permanently stale and be
	// re-embedded on every cycle. So the sweep runs only when the state can
	// actually be persisted, and says so in the log when it is disabled.
	state, err := loadIndexState(ix.cfg.StateRecordPath)
	if err != nil {
		return res, fmt.Errorf("read index state: %w", err)
	}
	staleRepos := make([]StaleRepo, 0)
	detectDrift := state.usable()
	if !detectDrift && !ix.staleDisabledLogged {
		log.Printf("indexer: drift detection disabled: no index-state path configured")
		ix.staleDisabledLogged = true
	}
	for _, repo := range repos {
		if !detectDrift {
			break
		}
		// A repository still waiting for its first pass has no fingerprint to
		// compare against; it is queued already and counting it as stale would
		// make the number measure the initial backfill instead of drift.
		if _, indexedAlready := indexed[repo.Path]; !indexedAlready {
			continue
		}
		isStale, why, staleErr := state.stale(repo.Path, ix.cfg.ExcludeDirs)
		if staleErr != nil {
			// One unreadable repository must not stop the sweep: it is reported
			// and the rest are still checked.
			log.Printf("indexer: fingerprint %s: %v", repo.Path, staleErr)
			continue
		}
		if !isStale {
			continue
		}
		verdict := StaleRepo{Path: repo.Path, Why: why}
		staleRepos = append(staleRepos, verdict)
		// A repository that has never been fingerprinted is stale-but-unproven:
		// nothing shows its tree changed, it is only missing a record. Queued
		// under its own reason so it can never outrank a tree that provably
		// moved. Without the distinction the first sweep after this feature
		// shipped queued all 322 already-indexed repositories and put a live
		// edit behind ~11 hours of passes that had nothing to do.
		if queue.enqueue(repo.Path, verdict.queueReason()) {
			queueChanged = true
		}
	}
	admittedPaths := make([]string, 0, len(repos))
	for _, repo := range repos {
		admittedPaths = append(admittedPaths, repo.Path)
	}
	if err := state.prune(admittedPaths); err != nil {
		return res, fmt.Errorf("prune index state: %w", err)
	}
	res.Stale = staleRepos
	ix.setRunStateStale(staleRepos)
	// Persist ranks before starting a pass so a shutdown can't lose pending work.
	//
	// This write is a full-file replace, so it must interlock with Prioritise:
	// the queue above was read before the delete/enqueue work, and a jump that
	// landed in that window would otherwise be clobbered by this write. The
	// window is short (no pass has run yet) but it is real, so take queueMu
	// rather than argue about the odds.
	// The gate is not "did anything get added" but "does this copy differ from
	// the file". A correction changes an item that is already there, so gating on
	// additions alone silently discards it and the engine keeps ranking backfill
	// as proven drift for as long as it runs.
	if queueChanged || queue.dirty {
		ix.queueMu.Lock()
		queue, err = readQueue(ix.cfg.QueuePath)
		if err == nil {
			// Re-derive the same edits against the fresh read: drop queued
			// entries that are no longer admitted, then admit anything not yet
			// indexed. This keeps a jump that landed in the window.
			queue.Items = slices.DeleteFunc(queue.Items, func(item QueueItem) bool {
				_, ok := admitted[item.Path]
				return !ok
			})
			for _, repo := range repos {
				if _, ok := indexed[repo.Path]; !ok {
					// Same reason as the pass above: this is a re-derivation of
					// the same edits against a fresh read, so a literal here
					// would silently downgrade a worktree queued as "worktree".
					queue.enqueue(repo.Path, discoveryReason(repo.Path, indexed))
				}
			}
			// Replay the stale verdicts onto the fresh read for the same
			// reason: a repository edited since its pass must be queued even
			// if a priority jump rewrote the file while this cycle was walking
			// fingerprints. Re-deciding is cheap (the fingerprints were just
			// computed) and avoids re-walking the estate a second time.
			for _, stale := range staleRepos {
				queue.enqueue(stale.Path, stale.queueReason())
			}
			err = writeQueue(ix.cfg.QueuePath, queue)
		}
		ix.queueMu.Unlock()
		if err != nil {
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

	// Bracket the pass with two reads of the adapter's cumulative counters so
	// the difference describes THIS pass rather than the process lifetime.
	//
	// Best-effort on purpose: attribution is an observation, and a pass that
	// built correctly must not be discarded because a metrics read failed. An
	// unknown read is reported as unknown, never as "single provider".
	var countsBefore providerCounts
	metricsAddr, addrErr := metricsURL(ix.cfg.Embedder.Endpoint)
	scrapeClient := attributionScrapeClient()
	if addrErr == nil {
		countsBefore, addrErr = scrapeProviders(ctx, scrapeClient, metricsAddr)
	}

	// A worktree is usually a byte-identical copy of its parent, so embedding it
	// from scratch pays again for vectors the collection already holds. adopt
	// copies what the parent has - measured on the live indexer, a pass over an
	// already-indexed repository reports "0 reindexed", so points that are
	// already there ARE skipped - which turns a fresh checkout's pass into
	// "embed only what diverged".
	//
	// Best-effort by construction: adopt is an optimisation, and a pass that
	// fails because a copy could not run would be strictly worse than the
	// behaviour before this existed. A non-worktree is refused by the same call,
	// which is why there is no separate is-a-worktree test here: the refusal IS
	// the check, and duplicating it would be a second source of truth.
	res.PassAdopted, res.PassCopiedPoints, res.PassAdoptPendingFiles = ix.adoptBeforePass(ctx, admitted[item.Path], indexed)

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
		// Do not defer the in-memory copy and write it back: the pass ran for
		// minutes and a priority jump may have landed on disk while it did.
		// Replaying this one outcome on a fresh read keeps that jump.
		if _, writeErr := ix.applyPassOutcomeLocked(passOutcome{
			deferPath: item.Path, deferErr: err,
		}); writeErr != nil {
			return res, fmt.Errorf("pass failed (%v); persist its retry: %w", err, writeErr)
		}
		queue.deferToTail(item.Path, err, ix.cfg.MaxPassAttempts)
		return res, fmt.Errorf("index %s: %w", item.Path, err)
	}

	indexed[item.Path] = time.Now()
	if err := writeIndexJSON(ix.cfg.IndexedPath, indexed); err != nil {
		return res, fmt.Errorf("record pass completion: %w", err)
	}
	// Record what the pass just indexed, so the next sweep compares against
	// this tree instead of reporting the same drift forever. The fingerprint is
	// taken AFTER the pass, from the tree grepai read: taking it before would
	// record a state the pass never saw, and taking it only on success keeps a
	// failed pass from claiming the tree is current.
	if passInfo, fpErr := fingerprintOf(item.Path, ix.cfg.ExcludeDirs); fpErr != nil {
		log.Printf("indexer: fingerprint after pass for %s: %v", item.Path, fpErr)
	} else {
		stateAfter, stateErr := loadIndexState(ix.cfg.StateRecordPath)
		if stateErr != nil {
			log.Printf("indexer: record fingerprint for %s: %v", item.Path, stateErr)
		} else if recErr := stateAfter.record(item.Path, passInfo); recErr != nil {
			// A failed record costs one extra refresh on the next sweep, which
			// is recoverable; failing the whole pass over it would spend an
			// attempt and delay the work that already succeeded.
			log.Printf("indexer: record fingerprint for %s: %v", item.Path, recErr)
		}
	}
	if len(queue.Items) == 1 {
		if err := recordCompletion(ix.cfg.StatePath, fingerprint(repos)); err != nil {
			return res, fmt.Errorf("record workspace completion: %w", err)
		}
	}
	// Same window as the failure path: replay only this removal onto a fresh
	// read, so a jump made during the pass survives and the item is not re-added.
	// The depth comes back from that read, so it counts the jump.
	depth, err := ix.applyPassOutcomeLocked(passOutcome{removePath: item.Path})
	if err != nil {
		return res, fmt.Errorf("remove completed pass from queue: %w", err)
	}
	res.QueueDepth = depth
	res.Indexed = true
	res.PassIndexed = item.Path

	if addrErr == nil {
		if after, scrapeErr := scrapeProviders(ctx, scrapeClient, metricsAddr); scrapeErr == nil {
			res.Attribution = attributePass(countsBefore, after)
		}
	}
	return res, nil
}

// discoveryReason is the queue reason for a repository that has never been
// indexed.
//
// A newly discovered worktree is queued at the worktree rank rather than as
// plain discovery, because the two cases differ in who is waiting: a worktree is
// someone who just created a checkout and is about to search it, while a
// discovery is usually just a root being rescanned. Without the distinction a
// new checkout waits behind the ~167-entry backfill like any other discovery.
//
// Shared by both enqueue sites in Reconcile - the initial pass and the
// re-derivation under queueMu - because they must agree: that pair already
// duplicates its filters, and a literal in one of them downgrades the other's
// decision.
func discoveryReason(path string, indexed map[string]time.Time) string {
	parent, isWorktree := worktreeParentPath(path)
	if !isWorktree {
		return "discover"
	}
	// The rank is only earned when there is something to copy. A worktree that
	// is discovered in the same sweep as its own parent has no vectors to adopt
	// yet, so jumping ahead of the parent would make adopt copy nothing and
	// then clear the fingerprint of a tree that was about to be indexed anyway -
	// strictly worse than plain discovery. Measured: ranking it top
	// unconditionally put the worktree ahead of the parent it copies FROM.
	if _, parentIndexed := indexed[parent]; !parentIndexed {
		return "discover"
	}
	return "worktree"
}

// adoptBeforePass copies an existing parent index onto a worktree before the
// pass that would otherwise re-embed the whole tree.
//
// Every outcome still ends in a pass that has to run - copied, partly copied, or
// refused as not-a-worktree - so a failure here is logged and swallowed rather
// than returned. The counts are reported for the status surface, where they are
// the only evidence that the saving is real: a pass that copied 900 files and
// embedded 100 looks identical, from outside, to one that embedded all 1000.
//
// The names come from the registry, so a worktree whose parent is not a known
// project is refused rather than guessed - the same rule the manual path uses.
func (ix *Indexer) adoptBeforePass(ctx context.Context, repo Repo, indexed map[string]time.Time) (adopted bool, copiedPoints, pendingFiles int) {
	if ctx.Err() != nil {
		return false, 0, 0
	}
	// Only the FIRST pass over a worktree can copy anything, and a repeat costs
	// a full scroll of the parent to learn that. Measured on the live index: one
	// 1000-point page with vectors takes ~0.9s and the largest parent holds
	// 13,468 points, so re-adopting a finished worktree would spend ~13s per
	// pass reproducing its own work. The completion record already answers
	// "has this worktree been passed" without asking the collection.
	//
	// The record is written after every pass, including one that was itself an
	// adopt, so this is exactly "no pass has run here yet" and not a proxy for
	// "nothing changed".
	if _, alreadyPassed := indexed[repo.Path]; alreadyPassed {
		return false, 0, 0
	}
	res, err := ix.AdoptWorktree(repo.Path, "")
	if err != nil {
		// Expected for the overwhelming majority of repositories: they are not
		// worktrees. Logged at one line so a real failure is still visible
		// without flooding the log with one entry per ordinary pass.
		if !isNotAWorktree(err) {
			log.Printf("indexer: adopt %s: %v", repo.Path, err)
		}
		return false, 0, 0
	}
	if res.Copied > 0 || res.Embedded > 0 {
		log.Printf("indexer: pass for %s starts from %d copied point(s), %d file(s) still to embed",
			repo.Path, res.Copied, res.Embedded)
	}
	// Adopted is true from here on even when nothing was copied: adopt ran,
	// resolved the parent, and compared real files. A worktree that diverged
	// completely copies zero points and that is a successful adopt, not an
	// absent one.
	return true, res.Copied, res.Embedded
}

// isNotAWorktree reports whether an adopt error is the ordinary "this is just a
// repository" refusal rather than a fault.
//
// Matched on the message because resolveProjectNames returns it as a plain
// error; a sentinel would be better and is a larger change than this feature
// warrants, so the coupling is named here rather than left implicit in a log
// filter somewhere else.
func isNotAWorktree(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is not a worktree")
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

// repoEligibility is why a path cannot be prioritised, so the caller can say
// which one it was. A single error string would force the HTTP layer to report
// the wrong reason, which is exactly what it used to do: a path under a root but
// deleted from disk was reported as "not under a configured root".
type repoEligibility int

const (
	eligible repoEligibility = iota
	notUnderRoot
	notOnDisk
	notARepository
	inExcludedDir
	nestedInRepository
)

func (e repoEligibility) String() string {
	switch e {
	case eligible:
		return ""
	case notUnderRoot:
		return "path is not under a configured root"
	case notOnDisk:
		return "path does not exist on disk"
	case notARepository:
		return "path is not a git repository (no .git)"
	case inExcludedDir:
		return "path is inside an excluded directory"
	case nestedInRepository:
		return "path is nested inside another repository, which already covers it"
	default:
		return "path is not eligible for indexing"
	}
}

// checkPrioritisable mirrors Discover's own rules for one path.
//
// Keeping this in step with Discover matters more than it looks. Discover only
// returns directories carrying a .git that are not inside an excluded directory
// and not nested inside a repository it already found. If Prioritise accepts
// anything Discover will not return, the jump puts an item at the HEAD that the
// next reconcile deletes before running it - the caller was told "indexed next",
// the repository is never indexed, and the only trace is a log line.
func (ix *Indexer) checkPrioritisable(path string) (repoEligibility, error) {
	// Clean first. The root gate is a string prefix, so "/proj/x/../secrets"
	// previously passed the "/proj/x/" prefix test while resolving outside the
	// root entirely, and was then enqueued under a key Discover never produces.
	cleaned := filepath.Clean(path)

	underRoot := false
	for _, r := range ix.cfg.Roots {
		if cleaned+"/" == filepath.Clean(r.Path)+"/" ||
			strings.HasPrefix(cleaned+"/", filepath.Clean(r.Path)+"/") {
			underRoot = true
			break
		}
	}
	if !underRoot {
		return notUnderRoot, nil
	}

	info, err := os.Stat(cleaned)
	if err != nil {
		// Missing is a fact the caller reports, not a failure of the call.
		return notOnDisk, nil
	}
	if !info.IsDir() {
		return notARepository, nil
	}

	// Every path component between the root and the target must be nonzero,
	// because Discover skips an excluded directory and its whole subtree - so a
	// path whose own basename is `node_modules` is never reached either. One
	// check over all components covers the target and its ancestors; a separate
	// basename test would be dead weight that can drift from this one.
	excluded := make(map[string]bool, len(ix.cfg.ExcludeDirs))
	for _, d := range ix.cfg.ExcludeDirs {
		excluded[d] = true
	}
	for _, r := range ix.cfg.Roots {
		rel, relErr := filepath.Rel(filepath.Clean(r.Path), cleaned)
		if relErr != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
			if excluded[part] {
				return inExcludedDir, nil
			}
		}
	}

	repoMarker := filepath.Join(cleaned, ".git")
	if _, statErr := os.Stat(repoMarker); statErr != nil {
		// No .git, so Discover would never return this directory as a
		// repository. It would still return an enclosing repository, so the
		// honest answer is "this is not a repository", not "queued".
		return notARepository, nil
	}

	// A nested repository is covered by its parent: Discover skips descending
	// into a repository it has found, so this path is never returned either.
	//
	// The walk includes the ROOT itself, not just the directories between it and
	// the target. When a configured root is itself a checkout, Discover's very
	// first walk entry is the root, which registers and SkipDirs it - so anything
	// below is never discovered. Stopping the walk one level short of the root
	// accepted exactly that case: queued at the head with a 200, deleted by the
	// next reconcile, and never re-queued (only discovered repos are enqueued).
	// Sorting a repository below its own root's checkout is still allowed.
	for _, r := range ix.cfg.Roots {
		rootPath := filepath.Clean(r.Path)
		if cleaned == rootPath {
			continue
		}
		for parent := filepath.Dir(cleaned); ; parent = filepath.Dir(parent) {
			if _, statErr := os.Stat(filepath.Join(parent, ".git")); statErr == nil {
				return nestedInRepository, nil
			}
			// Stop after testing the root, and never loop at the filesystem root.
			if parent == rootPath || parent == filepath.Dir(parent) {
				break
			}
		}
	}
	return eligible, nil
}

// Prioritise moves a repository to the head of the index queue, admitting it
// first when it is under a request-mode root.
//
// It reports whether the path is queued. Refusal returns (false, nil) with the
// reason available from the eligibility check: "not eligible" is a fact the
// caller must report, not a failure of the call, and conflating the two leaves
// a human waiting on a request that can never be honoured.
// passOutcome is what the one pass in flight did to the queue, replayed against
// the file after the pass finishes.
//
// The pass reads the queue, then spends minutes indexing before writing back. A
// priority jump made in that window is on disk but absent from the memory copy,
// so writing the memory copy back deletes it: the operator is told "position 1"
// and loses the jump on the next pass. Rather than merging two whole sets, which
// has to decide whose ordering wins and gets deferToTail wrong, this records the
// single mutation the pass performed and re-applies exactly that to a fresh read.
// Everything else the file holds - the jump included - is left untouched.
type passOutcome struct {
	// removePath is deleted from the queue (a pass that succeeded).
	removePath string
	// deferPath is moved to the tail with an incremented attempt count (a pass
	// that failed). Empty when the pass succeeded.
	deferPath string
	deferErr  error
}

// applyPassOutcomeLocked re-reads the queue under queueMu, applies the pass
// outcome, and writes it back. It returns the resulting depth, read from the
// file, so the caller reports the real queue length rather than the length of
// the copy it read before the pass started (a jump landing mid-pass makes those
// two different).
func (ix *Indexer) applyPassOutcomeLocked(out passOutcome) (int, error) {
	ix.queueMu.Lock()
	defer ix.queueMu.Unlock()

	q, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		return 0, err
	}
	if out.removePath != "" {
		q.remove(out.removePath)
	}
	if out.deferPath != "" {
		q.deferToTail(out.deferPath, out.deferErr, ix.cfg.MaxPassAttempts)
	}
	if err := writeQueue(ix.cfg.QueuePath, q); err != nil {
		return 0, err
	}
	return len(q.Items), nil
}

func (ix *Indexer) Prioritise(path string) (bool, error) {
	path = filepath.Clean(path)

	verdict, err := ix.checkPrioritisable(path)
	if err != nil {
		return false, err
	}
	if verdict != eligible {
		return false, nil
	}

	if _, err := ix.Admit(path); err != nil {
		return false, err
	}

	// queueMu, not mu: a reconcile holds mu for a whole pass (minutes), so
	// taking it here would block the operator's jump for exactly as long as the
	// operation they are trying to get ahead of. Lock order is mu -> queueMu
	// everywhere, so this cannot deadlock.
	ix.queueMu.Lock()
	defer ix.queueMu.Unlock()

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

// Eligibility reports why a path cannot be prioritised, or "" when it can.
// The HTTP layer uses this to name the real reason instead of guessing.
func (ix *Indexer) Eligibility(path string) (string, error) {
	verdict, err := ix.checkPrioritisable(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	return verdict.String(), nil
}

// EnqueueEvent queues the pass for a repository a filesystem event was seen in.
// It reports whether the repository was queued (or already was).
//
// It verifies the path rather than trusting the caller because this is the last
// place that can refuse an item Reconcile would drop. Reconcile deletes any
// queued path Discover does not return, so queueing a container directory, a
// nested checkout, an excluded path, or a repository under a request root that
// was never asked for produces an item that is accepted here and silently
// discarded moments later: the queue looks healthy, the repository is never
// indexed, and the only trace is a log line.
//
// It deliberately does NOT take ix.mu. That lock is held for a whole pass, which
// lasts minutes; the watcher would sit blocked for the length of the very work
// it is trying to add to, and the burst of events behind it would be lost. The
// only state to serialise is the queue file, and that is queueMu - the same
// interlock Prioritise uses, in the same lock order (mu -> queueMu).
//
// An event is background news and must not displace a human's jump, so it uses
// enqueue: an already-queued repository keeps its position and its attempt
// count.
func (ix *Indexer) EnqueueEvent(path string) (bool, error) {
	path = filepath.Clean(path)

	verdict, err := ix.checkPrioritisable(path)
	if err != nil {
		return false, err
	}
	if verdict != eligible {
		log.Printf("indexer: not queueing event for %s: %s", path, verdict)
		return false, nil
	}
	admitted, err := ix.admits(path)
	if err != nil {
		return false, err
	}
	if !admitted {
		// A request root admits nothing by a repository appearing, and a burst
		// of events is not a request: queueing one would be deleted by the very
		// next reconcile.
		return false, nil
	}

	ix.queueMu.Lock()
	defer ix.queueMu.Unlock()

	queue, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		return false, err
	}
	if !queue.enqueue(path, "event") {
		// Already queued, at whatever rank it holds.
		return true, nil
	}
	if err := writeQueue(ix.cfg.QueuePath, queue); err != nil {
		return false, err
	}
	return true, nil
}

// admits reports whether Discover would return this repository: it is under an
// auto root, or under a request root and on the allowlist.
//
// This is Discover's own admission filter, and keeping it here matters for the
// same reason checkPrioritisable mirrors the walk rules: anything this call
// accepts and Discover rejects is queued and then deleted, which reads as a
// healthy queue and an index that never advances.
func (ix *Indexer) admits(path string) (bool, error) {
	var requestUnder bool
	for _, r := range ix.cfg.Roots {
		root := filepath.Clean(r.Path)
		if path != root && !strings.HasPrefix(path, root+string(filepath.Separator)) {
			continue
		}
		if r.Mode == ModeAuto {
			return true, nil
		}
		requestUnder = true
	}
	if !requestUnder {
		// checkPrioritisable already proved it is under some root; reaching here
		// means the roots moved underneath the call.
		return false, nil
	}
	allow, err := readAllowlist(ix.cfg.AllowlistPath)
	if err != nil {
		return false, err
	}
	return allow[path], nil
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
	// Attribution is the provider split of the most recent completed pass.
	// Known is false when it could not be measured, which is deliberately
	// distinct from a single-provider pass.
	Attribution PassAttribution
	// PassAdopted reports whether the most recent pass copied a parent index.
	PassAdopted bool
	// PassCopiedPoints is the POINTS adopt moved from the parent index.
	PassCopiedPoints int
	// PassAdoptPendingFiles is how many worktree FILES still needed embedding
	// after the copy. See ReconcileResult for why this is not "embedded".
	PassAdoptPendingFiles int
	// PassCopyKnown is false until a pass has actually run in this process.
	//
	// It exists because zero is a legitimate answer: a non-worktree pass copies
	// nothing. Without this flag a fresh process (no pass yet) and a healthy
	// pass that copied nothing are both "0", and the first one means adopt has
	// not run at all - the exact thing an operator is checking for.
	PassCopyKnown bool
	// StaleCount and StaleRepos are what the last reconcile found drifted from
	// its recorded fingerprint. They answer "how much of this index no longer
	// describes what is on disk" - the question "322 projects, 1.06M points"
	// leaves open, and which an operator otherwise reads as "fresh".
	StaleCount int
	StaleRepos []StaleRepo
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
	lastRun, lastErr, current, attribution := ix.lastRun, ix.lastErr, ix.current, ix.attribution
	adopted, copiedPoints, pendingFiles, copyKnown := ix.adopted, ix.copiedPoints, ix.adoptPendingFiles, ix.copyKnown
	stale := ix.stale
	ix.stateMu.Unlock()

	s := Status{
		Workspace:             ix.cfg.Workspace,
		Roots:                 ix.cfg.Roots,
		Projects:              projs,
		LastRun:               lastRun,
		Indexing:              current != "",
		Current:               current,
		Interval:              ix.cfg.ReconcileInterval,
		VectorSize:            ix.cfg.VectorSize,
		Attribution:           attribution,
		PassAdopted:           adopted,
		PassCopiedPoints:      copiedPoints,
		PassAdoptPendingFiles: pendingFiles,
		PassCopyKnown:         copyKnown,
		StaleCount:            len(stale),
		StaleRepos:            stale,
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

// attributionLogField renders the pass attribution for the reconcile summary.
// It prints on every completed pass, including "attribution=unknown": a mixed
// index nobody logged is the failure this item exists to prevent, so logging
// only the measured case would hide exactly that.
func attributionLogField(res ReconcileResult) string {
	if !res.Indexed {
		return ""
	}
	if !res.Attribution.Known {
		return " attribution=unknown"
	}
	// A pass that embedded nothing is not the same as a pass served by one
	// provider: "mixed=false" would claim a clean measured run and hide the
	// fact that nothing was measured. Say which one it was.
	if res.Attribution.Total() == 0 {
		return " attribution=no-embeds"
	}
	var parts []string
	for _, name := range sortedStrings(res.Attribution.Providers) {
		parts = append(parts, fmt.Sprintf("%s:%d", name, res.Attribution.Providers[name]))
	}
	return fmt.Sprintf(" attribution={%s} mixed=%t", strings.Join(parts, ","), res.Attribution.Mixed())
}

// sortedStrings orders map keys so the log line is byte-stable across runs.
func sortedStrings(m map[string]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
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
	log.Printf("indexer: %d projects, +%d -%d, indexed=%q queue=%d%s",
		res.Admitted, len(res.Added), len(res.Removed), res.PassIndexed, res.QueueDepth,
		attributionLogField(res))
	for _, p := range res.Added {
		log.Printf("indexer: added %s", p)
	}
	for _, p := range res.Removed {
		log.Printf("indexer: removed %s", p)
	}
	return res.QueueDepth > 0
}
