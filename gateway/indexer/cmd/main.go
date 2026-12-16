// Command grepai-indexer keeps a grepai Qdrant workspace in step with the
// repositories on disk, and answers the two questions an operator asks about
// the index: what is in it, and how do I put something in it.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/synergiator/grepai-engine/gateway/indexer"
)

func main() {
	log.SetFlags(log.LstdFlags)

	cfg, err := indexer.LoadConfig(os.Getenv)
	if err != nil {
		// Fail closed: an indexer that cannot index would report success for
		// every reconcile while changing nothing.
		log.Fatalf("indexer: %v", err)
	}

	ix, err := indexer.New(cfg)
	if err != nil {
		log.Fatalf("indexer: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	trigger := make(chan struct{}, 1)
	var watcher *indexer.Watcher
	if cfg.WatchRoots {
		// Only auto roots are watched. A request-mode root admits nothing by
		// appearing, so an event there can only cause a reconcile that finds
		// no change; watching it costs tens of thousands of inotify watches
		// against a 65536 kernel limit, which starves the root that matters.
		// Measured 2026-12-09: both roots need 84k watches, /proj/repos alone
		// needs 45k, and the surplus made 36,536 directories unwatchable.
		roots := make([]string, 0, len(cfg.Roots))
		for _, r := range cfg.Roots {
			if r.Mode == indexer.ModeAuto {
				roots = append(roots, r.Path)
			}
		}
		watcher, err = indexer.NewWatcher(roots, cfg.ExcludeDirs)
		if err != nil {
			// The fast path is optional: the periodic reconcile still works,
			// so a kernel without inotify must not stop the service.
			log.Printf("indexer: filesystem watching unavailable, relying on the %s reconcile: %v",
				cfg.ReconcileInterval, err)
			watcher = nil
		} else {
			defer watcher.Close()
			go watcher.Loop(ctx.Done())
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case repo := <-watcher.Events():
						// The event names the repository that changed, when it
						// could be attributed. Queueing that pass is what turns
						// a file event into "index this repository soon" instead
						// of "walk every root and find out", but the trigger is
						// fired either way: an unattributed event is how a
						// repository appearing or vanishing is noticed, and the
						// reconcile is what confirms it.
						if repo != "" {
							if _, err := ix.EnqueueEvent(repo); err != nil {
								log.Printf("indexer: queue event for %s: %v", repo, err)
							}
						}
						select {
						case trigger <- struct{}{}:
						default:
						}
					}
				}
			}()
		}
	}

	go serve(cfg, ix, ctx)

	log.Printf("indexer: workspace=%q roots=%v reconcile=%s debounce=%s vector_size=%d",
		cfg.Workspace, cfg.Roots, cfg.ReconcileInterval, cfg.Debounce, cfg.VectorSize)

	ix.Run(ctx, trigger)
	log.Printf("indexer: stopped")
}

// newMux wires the operator endpoints. It is separate from serve so the routes
// can be exercised without binding the loopback port.
func newMux(ix *indexer.Indexer) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		s := ix.Status()
		type rootsJSON struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
		}
		out := map[string]any{
			"workspace":   s.Workspace,
			"projects":    len(s.Projects),
			"vector_size": s.VectorSize,
			"interval":    s.Interval.String(),
			"indexing":    s.Indexing,
			"queue_depth": s.QueueDepth,
			// stale_count is always present and the list only when non-empty:
			// an operator needs to see the number even on a healthy index (an
			// absent key reads as "the check is not running"), while an empty
			// array on every scrape is noise.
			"stale_count": s.StaleCount,
		}
		// pass_known is always present, and the counts only once a pass has run.
		// Zero is a real answer for a non-worktree, so an absent-vs-zero
		// distinction is what keeps "adopt has not run" from reading as
		// "adopt copied nothing".
		out["pass_known"] = s.PassCopyKnown
		if s.PassCopyKnown {
			out["pass_adopted"] = s.PassAdopted
			// Reported in POINTS, under a name that says so: a count of 900 here
			// and a count of 100 files beside it invites a comparison that is not
			// meaningful. Both are adopt's own numbers, so a non-worktree pass
			// reports adopted=false and neither count pretends to describe it.
			if s.PassAdopted {
				out["pass_copied_points"] = s.PassCopiedPoints
				out["pass_adopt_pending_files"] = s.PassAdoptPendingFiles
			}
		}
		if s.Current != "" {
			out["current"] = s.Current
		}
		if len(s.StaleRepos) > 0 {
			out["stale"] = s.StaleRepos
		}
		var roots []rootsJSON
		for _, rt := range s.Roots {
			roots = append(roots, rootsJSON{Path: rt.Path, Mode: string(rt.Mode)})
		}
		out["roots"] = roots
		if !s.LastRun.IsZero() {
			out["last_run"] = s.LastRun.UTC().Format(time.RFC3339)
		}
		if s.LastError != "" {
			out["last_error"] = s.LastError
		}
		// Attribution answers "was this index assembled from more than one
		// provider". Known=false is reported explicitly: an unmeasured split
		// and a clean single-provider pass look identical otherwise, and only
		// one of them is good news.
		switch {
		case s.Attribution.Known && s.Attribution.Total() > 0:
			out["attribution"] = map[string]any{
				"providers": s.Attribution.Providers,
				"mixed":     s.Attribution.Mixed(),
				"total":     s.Attribution.Total(),
			}
		case s.Attribution.Known:
			// Measured, but the pass embedded nothing. Reported as its own
			// state so it cannot be read as a clean single-provider pass.
			out["attribution"] = map[string]any{"known": true, "total": 0, "embedded": false}
		case !s.LastRun.IsZero():
			out["attribution"] = map[string]any{"known": false}
		}
		if path := strings.TrimSpace(r.URL.Query().Get("path")); path != "" {
			if pos, ok := ix.Position(path); ok {
				out["position"] = pos
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("/projects", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"projects": ix.Status().Projects})
	})

	// POST /request?path=/proj/on-demand/foo admits a repository under a request-mode
	// root. The path must already exist and be under a configured root: an
	// allowlist entry for a path nothing will ever discover is a silent no-op.
	mux.HandleFunc("/request", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		path := strings.TrimSpace(r.URL.Query().Get("path"))
		if path == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
			return
		}
		if _, err := os.Stat(path); err != nil {
			writeJSON(w, http.StatusBadRequest,
				map[string]string{"error": fmt.Sprintf("path does not exist: %v", err)})
			return
		}
		eligible, err := ix.Admit(path)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !eligible {
			writeJSON(w, http.StatusBadRequest,
				map[string]string{"error": "path is not under a configured root"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"admitted": path,
			"note":     "indexed on the next reconcile",
		})
	})

	// POST /adopt?path=<worktree> copies an existing parent index onto a fresh
	// worktree, so a checkout created for divergent work is searchable without
	// paying for embeddings the parent already computed.
	//
	// This is a copy, not an index: it writes vectors and the two bookkeeping
	// records that keep the drift sweep from immediately re-embedding the
	// result. Files the worktree changed are deliberately left out and reported,
	// because their parent vectors describe content that is not there.
	mux.HandleFunc("/adopt", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		path := strings.TrimSpace(r.URL.Query().Get("path"))
		if path == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
			return
		}
		res, err := ix.AdoptWorktree(path, strings.TrimSpace(r.URL.Query().Get("name")))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"parent":         res.ParentName,
			"worktree":       res.ChildName,
			"points_copied":  res.Copied,
			"files_reviewed": res.FilesReviewed,
			"need_embedding": res.Embedded,
			"note":           "changed files are indexed on the next reconcile",
		})
	})

	// POST /priority?path= moves a repository to the head of the queue, so a
	// human who needs a checkout searchable now does not wait behind a
	// background sweep that is hundreds of projects deep.
	mux.HandleFunc("/priority", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		path := strings.TrimSpace(r.URL.Query().Get("path"))
		if path == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
			return
		}
		queued, err := ix.Prioritise(path)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !queued {
			// Name the real reason. Reporting "not under a configured root" for
			// a path that is under a root but deleted (or not a repository)
			// sends the operator to check the wrong thing.
			reason, rerr := ix.Eligibility(path)
			if rerr != nil || reason == "" {
				reason = "path is not eligible for indexing"
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": reason})
			return
		}
		position := 1
		if pos, ok := ix.Position(path); ok {
			position = pos
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"priority": path,
			"action":   "queued",
			"position": position,
		})
	})

	// GET /queue reports the ordered pending passes, so an operator can see
	// what is ahead of the repository they care about.
	mux.HandleFunc("/queue", func(w http.ResponseWriter, r *http.Request) {
		s := ix.Status()
		items := ix.Queue()
		type itemJSON struct {
			Position int    `json:"position"`
			Path     string `json:"path"`
			Reason   string `json:"reason"`
			Attempts int    `json:"attempts"`
		}
		out := make([]itemJSON, 0, len(items))
		for n, it := range items {
			out = append(out, itemJSON{Position: n + 1, Path: it.Path,
				Reason: it.Reason, Attempts: it.Attempts})
		}
		body := map[string]any{"depth": len(items), "items": out}
		if s.Current != "" {
			body["current"] = s.Current
		}
		writeJSON(w, http.StatusOK, body)
	})

	return mux
}

// serve exposes status and the on-request admission endpoint.
//
// These are for a human or a script on the same machine, never a public
// surface, so the listener is loopback-only by construction.
func serve(cfg indexer.Config, ix *indexer.Indexer, ctx context.Context) {
	mux := newMux(ix)

	srv := &http.Server{Addr: "127.0.0.1:11437", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("indexer: status server: %v", err)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
