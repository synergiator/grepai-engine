# grepai-engine

Experimental single-container appliance for [grepai](https://github.com/yoanbernabeu/grepai): Ollama, a small shared embedding gateway, and a host CLI wrapper. It is not affiliated with the upstream project. This is an early CPU-first scaffold, not a production release.

## What works and what does not

- One persistent container runs Ollama and a Go HTTP reverse proxy under Supervisor. Ollama model files persist in a named volume; grepai project state and indexes stay in each repository's `.grepai/` directory.
- The gateway paces `/api/embed` and `/api/embeddings` globally, bounds concurrent and queued requests, cancels waiting requests, and exposes basic Prometheus-format metrics. Full queues and queue timeouts return HTTP 503; upstream/client timeouts may be shorter than the configured wait. Canceled rate reservations can leave gaps. Scheduling is not guaranteed FIFO.
- The host wrapper uses `docker exec -i`, preserves the physical working directory and forwards arguments, including `mcp-serve`; it does not allocate a TTY. Only directories below the mounted workspace are available. Run from a real directory (not an unmatched symlink). The host Docker daemon needs access to the bind source.
- Not implemented: automatic watcher management, priorities, caching, scheduled rate profiles, external provider translation, GPU setup, arbitrary dynamic mounts, or automatic configuration changes. Native grepai watchers may be started manually. `HOME=/tmp` inside wrapper sessions is ephemeral; workspace-level user configuration does not persist. CLI processes run with the invoking UID/GID to avoid root-owned project files; Ollama and Supervisor run as root inside the container. Index only trusted repositories.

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

The wrapper lives in this checkout; keep `bin` on your PATH or symlink both scripts with care (the management script expects its original location). Each invocation needs the engine running and the current directory under `GREPAI_WORKSPACE`. `./bin/grepai-engine status`, `logs`, `metrics`, `stop` manage the appliance. `stop` retains the named model volume. The management commands can be called from anywhere via PATH; keep `GREPAI_WORKSPACE` set for start/stop.

## Configuration

Set environment variables before starting: `GATEWAY_RPM` (default 60), `GATEWAY_CONCURRENCY` (2), `GATEWAY_QUEUE_SIZE` (128), `GATEWAY_QUEUE_TIMEOUT` (30s), `GREPAI_CONTAINER` (grepai-engine), and `GREPAI_WORKSPACE` (required). Changes require recreating the container via `start`. Metrics and Ollama endpoints bind to container loopback only; no ports are published. Gateway rate and concurrency limits apply only to requests routed through it, not direct Ollama access.

## Publish and use an image

In GitHub: **Actions → Build and publish image → Run workflow**. The manual workflow tests the gateway, builds an amd64 image, smoke-tests the grepai binary and the Ollama/gateway startup, and publishes `ghcr.io/synergiator/grepai-engine:sha-<12-char-commit>` with the built-in `GITHUB_TOKEN`. Only runs on the default branch also update `:latest`. No custom registry secret is required if repository/package settings permit writing. On first publication check package visibility under the package settings; GitHub may default new packages to private. To use a published image with this checkout, set `GREPAI_IMAGE=ghcr.io/synergiator/grepai-engine:latest` and run `docker compose -f compose.yaml up -d --no-build` with `GREPAI_WORKSPACE` set. First make the package public if anonymous pulls are desired.

## Development

The initial GitHub commit stores shell scripts without executable bits; run the `chmod` command above after cloning. To record the modes in Git on a future commit, use `git update-index --chmod=+x bin/grepai bin/grepai-engine tests/wrapper.sh`.

`cd gateway && go test -race ./...` runs the gateway tests. `docker compose config` validates the Compose configuration when `GREPAI_WORKSPACE` is set. The image build pins grepai 1.2.0 and verifies its release archive SHA-256; update checksums intentionally when upgrading. Ollama is pinned to 0.12.9. CI currently builds Linux amd64 only. Do not treat the scaffold as security-hardened or a tested GPU deployment.
