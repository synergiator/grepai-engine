# Ranked index queue: one pass per repository, ordered, movable

Date: 2026-12-09
Status: proposed
Supersedes: `2026-12-09-priority-queue-design.md` (position-in-registry; rejected
because it could only take effect after the whole workspace sweep finished)

## Intent

Today indexing is one monolithic pass: `grepai index --workspace code` walks all
320 registered projects alphabetically and returns when the last one is done.
Measured today it had run 3h45m to reach 44 of 320, so a repository late in the
alphabet waits hours with no way to say "me next". sample-app has 123 registered
projects ahead of it.

What the operator asked for: events already create passes; put those passes in a
**ranked queue**, and let a given repository be moved in front of that queue. The
pass currently running finishes normally and the worker then picks the top of the
queue.

## Verified mechanics

Three measurements decide the shape. All were run today against the live qdrant
and grepai binary, in scratch workspaces that were then removed.

1. **grepai indexes in registry order.** A scratch workspace listing `zzz-first`
   before `aaa-second` indexed `zzz-first` first. It does not re-sort.
2. **A single-project workspace does not prune other projects.** With the
   registry listing only `A`, `B`'s points survived; collection total stayed 2.
   So a scoped per-repo pass is safe against the shared collection.
3. **A scoped pass must not share the live writer locks.** The running workspace
   pass holds all 320 `writer.lock` files, so any concurrent second writer fails
   with `another writer is active`. The queue worker is therefore the *only*
   indexer, not a companion to the sweep.

## Goals

- Indexing progress is per repository: a repo is indexed, marked done, and the
  next is chosen.
- A queue of pending passes, ordered, with each item carrying why it was queued.
- `grepai-ws priority PATH` moves that repository's pass to the front.
- Move-up is honoured at the next pass boundary. The running pass is never
  killed, so no work is discarded and no restart penalty exists.
- The queue survives an indexer restart: a jump requested while a pass runs must
  not be lost.
- Search keeps working across all 320 projects at all times.

## Non-goals

- Killing or preempting a running pass.
- Multiple named priorities or numeric ranks the operator assigns. One ordered
  list; a priority request moves to the front, newest first.
- Concurrency. One worker, one repo at a time. The lock model forbids more and
  there is no quota benefit, since the bottleneck is file walking and hashing.
- Changing chunking, ignore rules, or embedder configuration.

## Anti-goals

- A queue that silently loses a priority request across a restart.
- A queue item that reports success while the repository was not actually
  indexed (the "looks healthy, indexed nothing" failure seen earlier).
- Search degrading because the search registry was narrowed to one project.

## Design

### Two registries, one collection

This separation is what makes per-repo passes possible without breaking search.

- **Search registry** — `$HOME/.grepai/workspace.yaml` (`/proj/.grepai/…`).
  Keeps listing **all** registered projects. grepai reads it for
  `search --workspace code`, and `--project NAME` scoping depends on it. It is
  never narrowed.
- **Pass registry** — a scratch `HOME` (`/proj/.grepai/pass-home/`) holding a
  registry with the **same workspace name** and exactly **one** project, plus
  the same qdrant collection and the same embedder block. Because the workspace
  name matches, the collection name matches, and measurement 2 shows nothing is
  pruned.

`runIndex` becomes `runPass(repo)`: builds the one-project registry, runs
`grepai index --workspace <ws>` with `HOME` pointed at the scratch home, and
returns. The live `HOME=/proj` is used only for search and for registry writes.

### The queue

A persisted ordered list at `/proj/.grepai/index-queue.json`:

```json
{"items": [
  {"path": "/proj/on-demand/sample-app", "reason": "request", "queued": "2026-12-09T20:11:04Z"},
  {"path": "/proj/repos/sample-library", "reason": "event",  "queued": "2026-12-09T20:09:51Z"}
]}
```

- Written atomically (temp file + rename), like the registry and allowlist.
- **Enqueue is idempotent by path**: an existing item keeps its position unless
  the new reason outranks it. A burst of file events must not flood the head.
- **Priority moves the item to index 0**, stamped with a fresh `queued` time.
  Newest priority wins, which is the behaviour a human expects from "me next".
- Removed when its pass completes. A pass that fails leaves the item in place
  with an `attempts` counter and a `last_error`, so a poisoned repository cannot
  spin forever and cannot vanish silently.

### What feeds the queue

- **Discovery**: a project in the registry that has never been indexed is
  enqueued as `reason: discover`. This subsumes the current backfill resume.
- **Requests**: `POST /request` admits a path *and* enqueues it as `request`.
- **File events**: a filesystem event enqueues the repository it happened in.
  The watcher currently reports only *that* something changed, not what, so the
  builder extends it to report the affected repository root. Until then, an
  event enqueues the repositories whose newest file mtime is later than their
  last completed pass — a stat walk, no embedding.
- **Priority**: `POST /priority?path=` enqueues if absent, then moves to 0.

### The worker

Replaces the monolithic pass in `Reconcile`.

```
loop:
  item = queue.head()
  if none:                                         -> sleep until trigger/tick
  ensureCollection(...)                            -> once, as today
  err = runPass(item.path)
  if err:  item.attempts++, item.last_error = err  -> stays queued
  else:    queue.remove(item.path); recordIndexed(item.path)
```

- The queue is consulted **between** passes, never during. Nothing is killed.
- `Status()` reports: the current item, queue depth, and the head's position, so
  "where am I" is answerable without parsing files.
- The existing completion fingerprint stays for the *set*; per-repo completion is
  additionally tracked so a repo that keeps failing does not block the rest.

### CLI

```
grepai-ws queue              ordered pending passes, with reason and attempts
grepai-ws priority PATH      move PATH's pass to the front (enqueue if absent)
```

`grepai-ctx` exit 9 (queued, not indexed) prints the position and offers the
move-up, which is the interaction the operator sketched:

```
grepai-ctx: sample-app is queued for indexing (position 124 of 320).
  Move it to the front? [y/N]
```

Interactive only: when stdin is not a terminal it prints the command and exits 9
without reading, so an agent is never blocked on a prompt.

### Failure behaviour

- A pass already running when a priority arrives is not interrupted. The queue
  head changes immediately and is honoured at the next boundary. On the slow
  embedding backends that boundary is minutes; that is the accepted cost of not
  discarding work.
- If the process dies mid-pass, the item remains at its position, so the jump is
  not lost and the pass resumes on restart.
- `attempts` above a threshold (say 3) moves the item to the tail with the error
  attached, so one broken repository cannot starve the queue.

## Migration

The first run of the new worker sees 320 registered projects with no per-repo
completion record, so it enqueues all of them as `discover` and drains the queue
in registry order — behaviour identical to today's sweep, except that it is now
observable and interruptible between repos. No data migration and no reindex.

## What is left to the builder

- Whether the per-repo completion record is a separate file or extra fields in
  the existing state file. (Suggestion: reuse `index-meta` keyed by path.)
- Whether the watcher extension reports a repo root or a directory, and how it
  handles events arriving faster than passes complete.
- Whether `queue` pages or filters by default at 320 entries.
- The exact `y/N` wording, and whether `--yes` is offered for scripts.
- Whether the scratch pass home should be per-run (safer against a stale
  one-project registry) or a single reused file (fewer writes). Suggestion:
  per-run temp dir, removed after the pass.
