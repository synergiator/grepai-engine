# grepai-engine

Experimental single-container appliance for [grepai](https://github.com/yoanbernabeu/grepai): Ollama, a small shared embedding gateway, and a host CLI wrapper. It is not affiliated with the upstream project. This is an early CPU-first scaffold, not a production release.

MIT licensed — see [LICENSE](LICENSE).

## What works and what does not

- One persistent container runs Ollama and a Go HTTP reverse proxy under Supervisor. Ollama model files persist in a named volume; grepai project state and indexes stay in each repository's `.grepai/` directory.
- The gateway paces `/api/embed` and `/api/embeddings` globally, bounds concurrent and queued requests, cancels waiting requests, and exposes basic Prometheus-format metrics. Full queues and queue timeouts return HTTP 503; upstream/client timeouts may be shorter than the configured wait. Canceled rate reservations can leave gaps. Scheduling is not guaranteed FIFO.
- The host wrapper uses `docker exec -i`, preserves the physical working directory and forwards arguments, including `mcp-serve`; it does not allocate a TTY. Only directories below the mounted workspace are available; anything else is refused with an explicit error rather than a container `chdir` failure. Run from a real directory (not an unmatched symlink). Both wrapper scripts may be symlinked onto `PATH` (for example into `~/.local/bin`): they resolve their own checkout through the symlink. The host Docker daemon needs access to the bind source.
- Two behaviours worth knowing before you rely on an index. `grepai search` answers from the **stored index**, not from disk, so a stale index returns code that no longer exists — run `grepai index` (0.5 s for one changed file) before trusting a result. And the `.grepai/*.lock` files are `flock`-based and **persist after a successful run by design**; "another writer is active" means the lock is genuinely held. Never delete a lock file: removing a held lock lets a second writer lock a different inode and index concurrently.
- Not implemented: automatic watcher management, priorities, caching, scheduled rate profiles, external provider translation, GPU setup, arbitrary dynamic mounts, or automatic configuration changes. Native grepai watchers may be started manually. `HOME=/tmp` inside wrapper sessions is ephemeral; workspace-level user configuration does not persist. CLI processes run with the invoking UID/GID to avoid root-owned project files; Ollama and Supervisor run as root inside the container. The **indexer** also avoids root-owned state, but per pass rather than per process: each repository is indexed as the uid that owns its `.grepai/` directory (falling back to the checkout root when no state exists yet), so an index and its locks stay readable and lockable by the account that uses them. A repository whose owner the indexer cannot become is still indexed, by the indexer's own uid, and fails with the same permission error it would have produced before. Index only trusted repositories.

## Prerequisites

Linux, Docker Engine and Compose plugin, Bash, an existing absolute repository parent directory, and enough memory and disk for the model. No Docker socket is mounted in the appliance. Network access is needed for the image build and model download. macOS/Windows path and permissions are not tested.

## Start locally

```bash
git clone https://github.com/synergiator/grepai-engine.git
cd grepai-engine
chmod +x bin/grepai bin/grepai-engine tests/wrapper.sh  # repository files initially lack executable bits
export GREPAI_WORKSPACE="$HOME/workspace"  # must exist, same path on host and container
./bin/grepai-engine start                # builds image on first start
./bin/grepai-engine pull nomic-embed-text
export PATH="$PWD/bin:$PATH"
cd "$GREPAI_WORKSPACE/your-repo"
grepai init --yes
```

Edit the generated `.grepai/config.yaml` to use the gateway **inside the container** (adjust model/dimensions if you choose another):

```yaml
embedder:
  provider: ollama
  model: nomic-embed-text
  endpoint: http://127.0.0.1:11435
  dimensions: 768
```

Then use `grepai index`, `grepai search "your query"`, or `grepai mcp-serve`. Consult the [upstream documentation](https://yoanbernabeu.github.io/grepai/) for command details and agent MCP configuration. Setting the endpoint is essential: the default Ollama endpoint bypasses this gateway. Changing the embedding model requires reindexing.

### Asking questions: `grepai-ctx`, and when to use `rg` instead

`grepai-ctx` refreshes the index and then searches, as one command:

```bash
grepai-ctx "how are writes refused when intake is paused"
```

Use it rather than `grepai search` whenever a caller might be an agent or a script. `search` alone answers from the **stored index**, so on a stale index it returns code that exists nowhere in the working tree, formatted with a `file:line` that makes it look authoritative; a caller cannot tell. `grepai-ctx` removes that failure mode by refreshing first (tens of milliseconds when nothing changed, about a second for one edited file) and by **refusing to search if the refresh fails** (exit 3) instead of falling back to the stale index. It is a plain shell command, not an MCP server, so an agent that already has a shell needs no extra process.

This is **semantic** search: it answers "where in this codebase is this idea handled?" and tolerates different wording. It is the wrong tool for exact strings, identifiers, config keys and error messages — use `rg` for those. Neither replaces the other.

Two things the output tells you, both because vector search never returns an empty set: every query returns *k* ranked chunks whether or not anything is relevant. So the wrapper prints the **scores**, and:

- below a threshold (default `0.52`, override with `GREPAI_CTX_THRESHOLD`) it says `NO CONFIDENT MATCH` and still lists the results, because suppressing them would hide the fact that a search ran;
- when the top two are within `0.02` it says the top hit is **not distinguished** from its neighbours, so you read the top few rather than only the first.

The threshold is measured, not principled, and it is worth understanding its limit. Across queries with no bearing on a repository the best score topped out at `0.4974`, while queries about concepts the repository genuinely implements started at `0.5617`; `0.52` sits in that gap. It does **not** separate a good answer from a merely related one: a query about a domain the repository happens to touch scored `0.5632` on a file that did not answer it. Treat the threshold as "this repository probably does not concern this at all", not as "this result is correct". Scores rank similarity to the question, not correctness — read the code.

#### Exit codes

Exit codes are the difference between "searched, nothing relevant" and "could not search". A script should branch on the status, not just on whether output is empty.

| Code | Meaning |
|---|---|
| `0` | Search ran. An indexed project that genuinely matches nothing is exit `0` with `no results`. |
| `1` | Search failed for a reason other than a provider rejection (typically a workspace search error), or the search output could not be parsed. |
| `2` | Usage error (unknown option or missing query). |
| `3` | Index refresh failed, or the index state could not be determined; search deliberately not run (never serve the stale index). |
| `4` | This project has no grepai index. |
| `5` | The search itself failed — the provider rejected the request (typically `401` or another `auth` error). |
| `6` | This checkout is being indexed by another writer right now and is not in the shared workspace index to fall back to. |
| `7` | This checkout has no index, and building one is a decision, not a silent refresh; no index was started. |
| `8` | The index refresh exceeded its time budget (`GREPAI_CTX_REFRESH_TIMEOUT`, default 30 s); search was not run. |
| `9` | This checkout was admitted from a request root but is still queued for indexing; search was not run. |

Why `5` exists separately: `grepai search --json` exits **0** while printing `{"error": ...}` to stdout, where the plain form exits non-zero on stderr. A caller branching only on the exit status would report a total embedder outage as an empty corpus. The wrapper reads the payload and fails instead.

`grepai-ws` uses `0` ok, `1` not found/not indexed, `2` usage, `3` indexer unreachable. `grepai-state` prints a one-line state and exits `0` project or workspace, `3` unindexed, `4` busy, `10` missing, `11` unknown, `12` admitted.

#### The wrapper

The wrapper lives in this checkout; keep `bin` on your PATH or symlink both scripts with care (the management script expects its original location). Each invocation needs the engine running and the current directory under `GREPAI_WORKSPACE`. `./bin/grepai-engine status`, `logs`, `metrics`, `stop` manage the appliance. `stop` retains the named model volume. The management commands can be called from anywhere via PATH; keep `GREPAI_WORKSPACE` set for start/stop.

## Configuration

Set environment variables before starting: `GATEWAY_RPM` (default 60), `GATEWAY_CONCURRENCY` (4), `GATEWAY_QUEUE_SIZE` (128), `GATEWAY_QUEUE_TIMEOUT` (300s), `GREPAI_CONTAINER` (grepai-engine), and `GREPAI_WORKSPACE` (required). Changes require recreating the container via `start`. Metrics and Ollama endpoints bind to container loopback only; no ports are published. Gateway rate and concurrency limits apply only to requests routed through it, not direct Ollama access. Directory checks happen on the host: a working directory outside the mounted workspace is refused with an explicit message and exit code 2, instead of Docker's opaque `chdir to cwd` failure. When `GREPAI_WORKSPACE` is unset, the wrapper reads the workspace back from the running container's bind mount, so the check works for callers who have never run `start` or `stop`.

`GATEWAY_QUEUE_TIMEOUT` must stay above the worst-case wait a patient caller can see, or a queue-timeout `503` silently drops a file from the index, which later looks like "no matches". Measured on CPU: a 24-request burst peaks near 30s of waiting, and at the original 30s timeout 5 of 24 requests failed with `503`; at 300s all 24 completed. Raising `GATEWAY_CONCURRENCY` does **not** raise throughput on CPU (measured flat at ~0.5 req/s from 1 to 8 parallel requests, because Ollama serialises embeddings) — it moves waiting inside Ollama, where the gateway timeout cannot cut it off. That is the reason to raise it.

## Publish and use an image

Pushing a tag matching `*.*.*` publishes a release image. The workflow runs
`go test -race ./...` and `go vet ./...`, builds `linux/amd64` and `linux/arm64`
**on native runners** (never under emulation, so the startup smoke test is
meaningful on both), smoke-tests each image, and then merges the per-architecture
manifests into one tag at `ghcr.io/synergiator/grepai-engine`. Nothing is pushed
by the per-architecture jobs, so a failing platform cannot leave a half-published
manifest behind.

```bash
docker pull ghcr.io/synergiator/grepai-engine:0.2.0
```

`sha-<12-char-commit>` and `:latest` are also published: the tag run updates both
when it is on the default branch. The image is anonymously pullable. To use it
with this checkout, set `GREPAI_IMAGE=ghcr.io/synergiator/grepai-engine:0.2.0`
and run `docker compose -f compose.yaml up -d --no-build` with `GREPAI_WORKSPACE`
set. The workflow can also be run manually from **Actions → Build and publish
image → Run workflow**; no custom registry secret is required, the built-in
`GITHUB_TOKEN` is used.

## Development

The initial GitHub commit stores shell scripts without executable bits; run the `chmod` command above after cloning. To record the modes in Git on a future commit, use `git update-index --chmod=+x bin/grepai bin/grepai-engine bin/grepai-ctx tests/wrapper.sh tests/ctx.sh`.

`tests/wrapper.sh` and `tests/ctx.sh` need no container, no embedding backend and no network: they drive the scripts against a mocked `grepai` and assert ordering, refusal and output contract. `cd gateway && go test -race ./...` runs the gateway tests. `docker compose config` validates the Compose configuration when `GREPAI_WORKSPACE` is set. The image build pins grepai 1.2.0 and verifies its release archive SHA-256; update checksums intentionally when upgrading. Ollama is pinned to 0.12.9. CI builds Linux amd64 and arm64. Do not treat the scaffold as security-hardened or a tested GPU deployment.
