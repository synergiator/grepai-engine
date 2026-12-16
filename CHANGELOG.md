# Changelog

Notable changes to this project. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[semantic versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.2.0] - 2026-12-16

Roughly 45 changes since `0.1.1`, landing the indexing lifecycle, automatic
worktree adoption, and a second service for provider failover.

### Added

- **Worktree adoption.** A git worktree of an already-indexed repository copies
  its parent's vectors on its first pass instead of embedding the whole tree
  again. Adoption is gated on "this worktree has never been passed", runs before
  the pass, and is best-effort: any failure is logged and the pass embeds
  normally. Copy identity is per-file `sha256`, and copied points get fresh ids,
  so the parent's chunks are never disturbed.
- **Background indexer** with a persistent ranked queue: each pass indexes one
  repository, ordered by priority, then worktree, then staleness. Includes
  `/status`, `/queue` and priority endpoints, and a pass deadline that kills hung
  grepai process groups.
- **Stale detection.** A repository edited since its last pass is re-enqueued,
  ranked ahead of the un-fingerprinted backfill. A drift reason that later
  evidence contradicts is corrected and the correction persisted.
- **Provider adapter** (`gateway/adapter`), a second service alongside the
  gateway: per-provider selection, automatic in-run failover to a fallback,
  request pacing with a DST-correct schedule, and `SIGHUP` reload of the pacer
  without a restart. Each pass records which provider served it and reports a
  mixed pass as an observation rather than a fault.
- `bin/grepai-state` — reports whether an index is ready to search, and exits
  non-zero for anything else, so a caller can distinguish "nothing relevant" from
  "could not search".
- `bin/grepai-ws` — workspace-level operations across the registry.
- `docs/pacer.example.yaml` — the pacer schedule format, with an example.
- `scripts/purge-excluded-vectors.py` — removes vectors left behind by a
  directory that has since been excluded.
- `grepai-ctx` gained a documented exit-code contract: `3` refresh failed (never
  search the stale index), `4` no index, `5` the provider rejected the request.

### Fixed

- **Adoption could not succeed on any substantial worktree.** The copy was
  serialised into a single upsert; a 6,375-chunk parent produced a ~520 MB body
  against Qdrant's 32 MiB limit, so the request was refused, the error was
  swallowed by the best-effort path, and the pass embedded the entire tree. Writes
  are now bounded by serialised size, and the limit is learned from the server's
  own refusal rather than hardcoded.
- **`/status` reported adoption misleadingly.** `pass_embedded` was the count of
  files still needing a pass after a copy, which is zero for every repository
  that is not a worktree — so an ordinary pass reported embedding nothing while
  embedding everything. Adoption is now stated explicitly (`pass_adopted`) with
  counts named for their units (`pass_copied_points`, `pass_adopt_pending_files`),
  and a non-adopting pass publishes no counts rather than zeroes that read as a
  measurement.
- A partial adopt is left stale so the remainder still gets embedded.
- The pass uses the fingerprint's exclusion list, so an excluded directory cannot
  make a repository permanently stale.
- `file_path` is indexed on the collection; without it every filtered scroll was a
  full scan and large passes stalled near completion.
- A priority jump that races a reconcile is kept, and the pre-pass queue write is
  interlocked with prioritise.
- Paths below a root that is itself a checkout are refused.
- The adapter reads the response body inside the attempt that produced it.

### Changed

- **Multi-arch images.** Tags now publish `linux/amd64` and `linux/arm64` to
  GHCR, each built and smoke-tested on a native runner. Previously amd64 only.
- Each repository is indexed as the uid that owns its `.grepai/` directory, so an
  index and its locks stay usable by the account that reads them.
- Wrappers wait for adapter readiness instead of failing on connection refused.
- `.gitignore` never commits Python bytecode.

## [0.1.1] - 2026-12-09

Multi-arch images.

## [0.1.0] - 2026-12-08

First tagged state.
