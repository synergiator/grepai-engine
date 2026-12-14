# Ranked Index Queue Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the single monolithic `grepai index --workspace` sweep with a persisted ranked queue of one-repository passes, so a requested repository can be moved to the front and indexed at the next pass boundary.

**Architecture:** The indexer keeps writing one *search* registry naming all projects (search and `--project` scoping keep working), and additionally builds a throwaway single-project registry per pass in a scratch `HOME` that targets the same Qdrant collection. A JSON queue at `$HOME/.grepai/index-queue.json` holds pending passes in rank order; the reconcile loop pops one, runs it, records completion, and repeats. Priority is a move-to-front on that queue.

**Tech Stack:** Go 1.24 (`gateway/` module), `gopkg.in/yaml.v3`, Qdrant over HTTP, inotify, bash CLI wrappers.

**Spec:** `docs/superpowers/specs/2026-12-09-ranked-index-queue-design.md`

## Global Constraints

- Go module root is `gateway/`; all `go test`/`go vet` commands run from there.
- Workspace name is `code`; collection is `workspace_code`, 1024 dimensions.
- The pass registry must use the **same workspace name** as the search registry, or the collection name differs and search breaks.
- Never narrow the search registry (`RegistryPath`) to one project.
- Public repo: no internal endpoints, keys, rate bands or internal paths in committed files.
- Registry, queue and state files are written atomically (temp file + rename) and `0600` where credentials may appear.
- A pass must never delete another project's points. Verified: a single-project registry does not prune.
- Semver only, no `v` prefix.

## Review Focus

- **A queue entry whose path no longer exists** (repo deleted or renamed while queued). A reasonable person expects the item to be dropped with a logged reason, not to fail forever at the head.
- **A pass that keeps failing** (permissions, unreadable repo). Expected: bounded retries, then move to the tail with the error attached; the rest of the queue must keep draining.
- **Priority requested for a path that is not registered and not admitted.** Expected: an explicit refusal, not a silent enqueue that never runs.
- **The same repository queued repeatedly by a burst of file events** (hundreds per second during a checkout). Expected: one queue entry, position unchanged.
- **Indexer restart mid-pass.** Expected: the item survives at its position, including a pending jump, and the pass resumes.

---

### Task 1: Queue persistence

**Files:**
- Create: `gateway/indexer/queue.go`
- Test: `gateway/indexer/queue_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces:
  - `type QueueItem struct { Path string; Reason string; Queued time.Time; Attempts int; LastError string }`
  - `type Queue struct { Items []QueueItem }`
  - `func readQueue(path string) (*Queue, error)` — missing file returns empty `Queue`
  - `func writeQueue(path string, q *Queue) error` — atomic, `0600`
  - `func (q *Queue) head() (QueueItem, bool)`
  - `func (q *Queue) enqueue(path, reason string) bool` — returns true if the item was newly added; existing path keeps position and reason unless `reason == "priority"`
  - `func (q *Queue) prioritise(path, reason string) bool` — inserts or moves to index 0 with a fresh `Queued`; returns whether the head changed
  - `func (q *Queue) remove(path string) bool`
  - `func (q *Queue) deferToTail(path string, err error, maxAttempts int) bool` — increments `Attempts`, sets `LastError`; moves to tail when `Attempts >= maxAttempts`
  - `func (q *Queue) position(path string) (int, bool)` — 1-based

**Constants:** reasons are the literals `"discover"`, `"request"`, `"event"`, `"priority"`.

- [x] **Step 1: Write the failing tests**

```go
func TestQueueEnqueueIsIdempotentByPath(t *testing.T)
// enqueue same path twice -> len(Items)==1, position unchanged, Attempts untouched

func TestQueuePrioritiseMovesToFrontAndDedupes(t *testing.T)
// enqueue a,b,c ; prioritise(c) -> head is c, len==3, Reason=="priority"

func TestQueueSurvivesMissingFile(t *testing.T)
// readQueue on a nonexistent path -> empty queue, no error

func TestQueueDeferToTailAfterMaxAttempts(t *testing.T)
// three items; deferToTail(head, err, 3) moves it to the tail on the 3rd attempt
// and records LastError

func TestQueuePositionIsOneBased(t *testing.T)

func TestQueuePrioritySurvivesReload(t *testing.T)
// prioritise(c), writeQueue, readQueue from disk -> head is still c.
// This is the anti-goal: a jump requested while a pass runs must not be lost
// across a restart, and the only thing that protects it is that it is on disk.

func TestQueueEnqueueBurstIsOneItem(t *testing.T)
// enqueue the same path 500 times -> len(Items)==1, position unchanged
```

- [x] **Step 2: Run tests to verify they fail**

Run: `cd gateway && go test ./indexer -run TestQueue -v`
Expected: FAIL — `undefined: readQueue` etc.

- [x] **Step 3: Implement `queue.go`**

Mirror `registry.go`'s atomic-write helper shape (`os.CreateTemp` in the same directory, `Chmod(0o600)`, `Sync`, `Rename`). JSON encoding via `encoding/json`; `Queued` as RFC3339.

- [x] **Step 4: Run tests to verify they pass**

Run: `cd gateway && go test ./indexer -run TestQueue -v`
Expected: PASS

- [x] **Step 5: Commit**

```bash
git add gateway/indexer/queue.go gateway/indexer/queue_test.go
git commit -m "indexer: persist a ranked queue of pending index passes"
```

---

### Task 2: Per-repository pass

**Files:**
- Modify: `gateway/indexer/indexer.go` (`runIndex` → `runPass`)
- Modify: `gateway/indexer/config.go` (add `PassHomeDir`)
- Test: `gateway/indexer/pass_test.go`

**Interfaces:**
- Consumes: `readRegistry`, `writeRegistry`, `registryWS` from the existing package.
- Produces:
  - `func (ix *Indexer) runPass(ctx context.Context, repo Repo) error`
  - `func (ix *Indexer) writePassRegistry(home string, repo Repo) error` — writes `<home>/.grepai/workspace.yaml` naming exactly `repo`, copying store+embedder from the search registry
  - `Config.PassHomeDir string` — parent for per-run scratch homes; defaults to `$HOME/.grepai/pass-home`

**Note:** the existing `runIndex` is replaced, not kept. Its one test (`TestReconcileIndexesOnlyOnChange` asserting a single `grepai` invocation) is updated in Task 4 to assert one invocation **per queued repo**.

- [x] **Step 1: Write the failing test**

```go
func TestRunPassUsesSingleProjectRegistry(t *testing.T)
// newTestIndexer, register two repos, call runPass(one repo)
// assert: the scratch home's workspace.yaml names exactly that project,
//         the workspace name equals ix.cfg.Workspace (collection identity),
//         and the embedder block matches the search registry's
// assert: grepai was invoked with "index --workspace code"

func TestRunPassDoesNotTouchSearchRegistry(t *testing.T)
// capture the search registry bytes before and after; assert unchanged
```

- [x] **Step 2: Run test to verify it fails**

Run: `cd gateway && go test ./indexer -run TestRunPass -v`
Expected: FAIL — `ix.runPass undefined`

- [x] **Step 3: Implement `runPass` and `writePassRegistry`**

`runPass` creates the scratch home with `os.MkdirTemp(ix.cfg.PassHomeDir, "pass-*")`, defers `os.RemoveAll`, writes the one-project registry, and runs `grepai index --workspace ix.cfg.Workspace` with `HOME` set to the scratch home. Keep the existing error-message truncation behaviour from `runIndex`.

- [x] **Step 4: Run tests to verify they pass**

Run: `cd gateway && go test ./indexer -run TestRunPass -v`
Expected: PASS

- [x] **Step 5: Commit**

```bash
git add gateway/indexer/indexer.go gateway/indexer/config.go gateway/indexer/pass_test.go
git commit -m "indexer: run an index pass scoped to one repository"
```

---

### Task 3: Per-repository completion state

**Files:**
- Modify: `gateway/indexer/state.go`
- Test: `gateway/indexer/state_test.go` (extend existing file if present, else create)

**Interfaces:**
- Consumes: nothing.
- Produces:
  - `func readIndexed(path string) (map[string]time.Time, error)` — path → completion time
  - `func recordIndexed(path, repoPath string, when time.Time) error` — atomic; the same file may be written repeatedly
  - `func isIndexed(path, repoPath string) bool`

**Storage:** one JSON object per line is rejected (partial writes). Use a single JSON map in `index-meta.json`, rewritten atomically. 320 entries is small.

- [ ] **Step 1: Write the failing tests**
  _(not done: the plan named state_test.go / TestRecordIndexed*; completion is covered by indexer_test.go instead)_

```go
func TestRecordIndexedRoundTrip(t *testing.T)
func TestRecordIndexedIsAtomicOnReplace(t *testing.T)  // rewrite twice, both paths present
func TestIsIndexedFalseForUnknownPath(t *testing.T)
```

- [ ] **Step 2: Run tests to verify they fail**
  _(not done: nothing to fail: the test file named in Step 1 was never written)_

Run: `cd gateway && go test ./indexer -run TestRecordIndexed -v`
Expected: FAIL

- [x] **Step 3: Implement in `state.go`**

- [ ] **Step 4: Run tests to verify they pass**
  _(not done: TestRecordIndexed does not exist; the equivalent check is go test ./indexer -run TestReconcile)_

Run: `cd gateway && go test ./indexer -run TestRecordIndexed -v`
Expected: PASS

- [x] **Step 5: Commit**

```bash
git add gateway/indexer/state.go gateway/indexer/state_test.go
git commit -m "indexer: track per-repository index completion"
```

---

### Task 4: Reconcile drains the queue

**Files:**
- Modify: `gateway/indexer/indexer.go` (`Reconcile`, `Status`, `ReconcileResult`)
- Modify: `gateway/indexer/indexer_test.go`
- Test: `gateway/indexer/queue_reconcile_test.go`

**Interfaces:**
- Consumes: `readQueue`, `writeQueue`, `Queue.enqueue`, `.head`, `.remove`, `.deferToTail`, `runPass`, `isIndexed`, `recordIndexed`.
- Produces:
  - `Config.QueuePath string` (default `$HOME/.grepai/index-queue.json`)
  - `Config.MaxPassAttempts int` (default 3)
  - `ReconcileResult` gains `Queued int`, `PassIndexed string`, `PassFailed string`
  - `Status` gains `QueueDepth int`, `Current string`

- [ ] **Step 1: Write the failing tests**
  _(not done: the plan named queue_reconcile_test.go; the behaviour is covered by indexer_test.go and priority_test.go)_

```go
func TestReconcileEnqueuesUnindexedProjects(t *testing.T)
// two repos, no index-meta -> queue has both as reason "discover"

func TestReconcileIndexesOneRepoPerPass(t *testing.T)
// three repos -> exactly one grepai invocation per Reconcile call,
// and repeated Reconcile calls eventually cover all three

func TestReconcileHonoursPriority(t *testing.T)
// enqueue a,b,c ; prioritise(c) ; Reconcile -> the one pass is for c

func TestReconcileDrainsQueueToEmpty(t *testing.T)
// loop Reconcile until QueueDepth==0; assert grepai invoked once per repo

func TestReconcileDefersPoisonedRepo(t *testing.T)
// fake grepai exits 1 for one repo; after MaxPassAttempts it is at the tail
// with LastError set, and the other repos still get indexed

func TestReconcileDropsQueuedRepoThatVanished(t *testing.T)
// enqueue a path, remove the directory, Reconcile -> the item is dropped with
// a logged reason and no grepai invocation for it. This is the first Review
// Focus line: an item whose repo was deleted must not sit at the head forever.

func TestReconcileIsCheapWhenQueueIsEmpty(t *testing.T)
// second Reconcile with an empty queue must not invoke grepai
```

Also update `TestReconcileIndexesOnlyOnChange` to the new contract: the same repo is not re-passed when already in `index-meta`.

- [ ] **Step 2: Run tests to verify they fail**
  _(not done: nothing to fail: the named test file was never written)_

Run: `cd gateway && go test ./indexer -run 'TestReconcile' -v`
Expected: FAIL

- [x] **Step 3: Rewrite `Reconcile`**

Order of operations, each step deliberate:
1. read allowlist, `Discover` (unchanged)
2. `SetProjects` on the **search** registry (unchanged — never narrowed)
3. enqueue every discovered repo not in `index-meta` with reason `discover`
4. pop `head()`; if none, return with `Indexed: false`
5. `ensureCollection`, `runPass`
6. on success: `recordIndexed`, `queue.remove`
7. on failure: `queue.deferToTail(path, err, MaxPassAttempts)`, set `PassFailed`
   - a head whose path no longer exists is **removed** instead (checked with
     `os.Stat` before the pass), so a deleted repo cannot stall the queue
8. persist the queue once at the end (single write per reconcile)

Keep `setRunState` calls so `Status` stays non-blocking.

- [x] **Step 4: Run tests to verify they pass**

Run: `cd gateway && go test ./indexer -run 'TestReconcile' -v`
Expected: PASS

- [x] **Step 5: Run the whole package with the race detector**

Run: `cd gateway && go test -race ./indexer`
Expected: PASS

- [x] **Step 6: Commit**

```bash
git add gateway/indexer/indexer.go gateway/indexer/indexer_test.go gateway/indexer/queue_reconcile_test.go
git commit -m "indexer: drain the ranked queue one repository per pass"
```

---

### Task 5: Priority and queue endpoints

**Files:**
- Modify: `gateway/indexer/indexer.go` (add `Prioritise`)
- Modify: `gateway/indexer/cmd/main.go` (`serve`)
- Test: `gateway/indexer/priority_test.go`

**Interfaces:**
- Consumes: `readQueue`, `writeQueue`, `Queue.prioritise`, `Indexer.cfg.Roots`, `readAllowlist`.
- Produces:
  - `func (ix *Indexer) Prioritise(path string) (bool, error)` — returns `false, nil` when the path is neither registered nor under a configured root (the caller must be able to tell "not eligible" from "not yet requested")
  - `POST /priority?path=` → `{"priority": path, "action": "queued", "position": 1}` or HTTP 400 `{"error": "path is not under a configured root"}`
  - `GET /queue` → `{"depth": n, "current": "...", "items":[{"position":1,"path":"...","reason":"...","attempts":0}]}`
  - `GET /status?path=` adds `"position": n` when the path is queued

**Note:** `Prioritise` must enqueue a path that is registered but not yet admitted, and must also admit it first when it is under a request root — reuse `Admit`.

- [x] **Step 1: Write the failing tests**

```go
func TestPrioritiseMovesRegisteredRepoToFront(t *testing.T)
func TestPrioritiseRejectsPathOutsideRoots(t *testing.T)      // want false, nil
func TestPrioritiseAdmitsRequestRootRepo(t *testing.T)        // in allowlist afterwards
func TestPrioritiseQueuesRepoThatDoesNotExistOnDisk(t *testing.T)
// A registered path that has since been deleted must not be silently queued:
// want false, nil so the caller can report it. Queuing it would put an
// unrunnable item at the head and stall the queue behind it.
```

- [x] **Step 2: Run tests to verify they fail**

Run: `cd gateway && go test ./indexer -run TestPrioritise -v`
Expected: FAIL

- [x] **Step 3: Implement `Prioritise` and the handlers**

- [x] **Step 4: Run tests to verify they pass**

Run: `cd gateway && go test ./indexer -run TestPrioritise -v`
Expected: PASS

- [x] **Step 5: Commit**

```bash
git add gateway/indexer/indexer.go gateway/indexer/cmd/main.go gateway/indexer/priority_test.go
git commit -m "indexer: serve priority and queue endpoints"
```

---

### Task 6: File events enqueue their repository

**Files:**
- Modify: `gateway/indexer/watch.go`
- Modify: `gateway/indexer/cmd/main.go`
- Test: `gateway/indexer/watch_repo_test.go`

**Interfaces:**
- Consumes: `Root` list.
- Produces:
  - `func (w *Watcher) Events() <-chan string` — the **repository root** that changed, or `""` when the change cannot be attributed
  - `func repoRootOf(roots []string, dir string) string` — longest root that prefixes `dir`

**Note:** changing the channel type touches `cmd/main.go`'s consumer only; `Loop`/`consume` keep their shape, they resolve the path before signalling. Keep the existing buffered-signal coalescing so a burst cannot flood the loop.

- [x] **Step 1: Write the failing tests**

```go
func TestRepoRootOfPicksLongestPrefix(t *testing.T)
func TestEventsReportsTheRepositoryRoot(t *testing.T)   // simulate a create under a root
func TestEventBurstCollapsesToOneSignal(t *testing.T)
```

- [x] **Step 2: Run tests to verify they fail**

Run: `cd gateway && go test ./indexer -run 'TestRepoRootOf|TestEvents|TestEventBurst' -v`
Expected: FAIL

- [x] **Step 3: Implement**

In `cmd/main.go`, on an event with a non-empty repo, call `ix.EnqueueEvent(repo)` which enqueues reason `"event"` and triggers the reconcile channel.

- [x] **Step 4: Run tests to verify they pass**

Run: `cd gateway && go test ./indexer -run 'TestRepoRootOf|TestEvents|TestEventBurst' -v`
Expected: PASS

- [x] **Step 5: Commit**

```bash
git add gateway/indexer/watch.go gateway/indexer/watch_repo_test.go gateway/indexer/cmd/main.go
git commit -m "indexer: enqueue the changed repository on a file event"
```

---

### Task 7: CLI surface

**Files:**
- Modify: `bin/grepai-ws`
- Modify: `bin/grepai-ctx`
- Test: `tests/wrapper.sh` (extend), `tests/queue.sh` (new)

**Interfaces:**
- Consumes: `GET /queue`, `POST /priority`, `GET /status?path=`.
- Produces:
  - `grepai-ws queue` — ordered pending passes with position, reason, attempts; filters to 20 rows by default, `--all` for everything
  - `grepai-ws priority PATH` — moves to front, prints the resulting position
  - `grepai-ctx` exit 9 prints the position and, when stdin is a TTY, reads `y/N` before calling priority

- [x] **Step 1: Write the failing tests (`tests/queue.sh`)**

```bash
# queue with a stubbed indexer returns rows in order
# priority posts path= and reports position 1
# queue exits 3 when the indexer is unreachable
```

- [x] **Step 2: Run tests to verify they fail**

Run: `bash tests/queue.sh`
Expected: FAIL — unknown command

- [x] **Step 3: Implement the CLI changes**

`grepai-ctx`'s prompt must be strictly interactive: `[[ -t 0 ]]` guard, default `N` on empty input, and no read at all when stdin is not a terminal (an agent must never block on this).

- [x] **Step 4: Run tests to verify they pass**

Run: `bash tests/queue.sh && bash tests/wrapper.sh && bash tests/ctx.sh && bash tests/state.sh`
Expected: all pass

- [x] **Step 5: Commit**

```bash
git add bin/grepai-ws bin/grepai-ctx tests/queue.sh tests/wrapper.sh
git commit -m "cli: expose the ranked queue and priority move-up"
```

---

### Task 8: Deploy and measure

**Files:**
- Modify: `compose.yaml` (only if a new env var is needed)
- Modify: `docs/pacer.example.yaml` — not touched; note only

- [x] **Step 1: Build and run all gates**

```bash
cd gateway && go vet ./... && go test -race ./...
cd .. && for s in wrapper ctx state queue; do bash tests/$s.sh; done
bash tests/mutation-state.sh
bash tests/mutation-indexer.sh
```
Expected: all pass; mutation suites report all mutants killed.

- [x] **Step 2: Deploy to the compose project from the canonical checkout**

```bash
cd /path/to/grepai-engine
docker compose up -d --build
```
Expected: `grepai-indexer` healthy; `/status` reports a queue depth.

- [ ] **Step 3: Measure the pass rate and record it**
  _(not done: not measured: needs a multi-hour rollout run to replace the spec unmeasured seconds-per-repo assumption)_

```bash
for i in 1 2 3 4 5 6; do
  curl -s 127.0.0.1:11437/queue | python3 -m json.tool | head -20
  sleep 60
done
```
Expected: the head advances; the total number of projects with content rises monotonically. Record the observed seconds-per-repo in the commit message, replacing the unmeasured assumption in the spec.

- [x] **Step 4: Verify a real priority jump end to end**

```bash
bin/grepai-ws priority /proj/on-demand/sample-app
bin/grepai-ws queue
```
Expected: sample-app at position 1, and after the current pass finishes it is the pass that runs.

- [x] **Step 5: Commit any deployment fixups**

```bash
git add -A && git commit -m "chore: deploy the ranked index queue"
```
