#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd -P)
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
# A directory that is NOT below the mocked workspace. Used to prove the
# out-of-workspace refusal works without GREPAI_WORKSPACE being exported.
outside=$(mktemp -d); trap 'rm -rf "$tmp" "$outside"' EXIT
cat > "$tmp/docker" <<MOCK
#!/usr/bin/env bash
# The wrapper reads the bind mount back from the container when
# GREPAI_WORKSPACE is unset. Answer that the workspace is \$tmp.
if [ "\${1:-}" = inspect ]; then
  printf '%s\n' "$tmp"
  exit 0
fi
# Reload resolution: the adapter runs under supervisord as a child, so the
# signal must address that child. Answer one pid for the -x match, and record
# what was executed so the test can assert the exact verb.
if [ "\${1:-}" = exec ]; then
  case "\$*" in
    *pgrep*) printf '%s\n' "\$@" > "\$CAPTURE.pgrep"; printf '7\n'; exit 0 ;;
  esac
fi
# The readiness gate polls the adapter's health endpoint through docker exec.
# Answer healthy so the existing cases exercise the path they are about; the
# not-ready case below flips this.
if [ "\${1:-}" = exec ] && [ "\${MOCK_ADAPTER_DOWN:-}" != 1 ]; then
  case "\$*" in
    *healthz*) exit 0 ;;
  esac
fi
if [ "\${1:-}" = exec ] && [ "\${MOCK_ADAPTER_DOWN:-}" = 1 ]; then
  case "\$*" in
    *healthz*) exit 7 ;;
  esac
fi
printf '%s\n' "\$@" >> "\$CAPTURE.series"
printf '%s\n' "\$@" > "\$CAPTURE"
MOCK
chmod +x "$tmp/docker"
export PATH="$tmp:$PATH" CAPTURE="$tmp/args"
: > "$CAPTURE.series"
(cd "$tmp" && "$root/bin/grepai" mcp-serve)
grep -Fx -- '-i' "$CAPTURE" >/dev/null
grep -Fx -- 'mcp-serve' "$CAPTURE" >/dev/null
if grep -Fx -- '-t' "$CAPTURE" >/dev/null; then echo 'wrapper allocated a TTY' >&2; exit 1; fi

# GREPAI_WORKSPACE is only consulted by start/stop, so in normal use it is
# unset. The refusal must still fire, derived from the container's bind mount.
# Without that fallback the guard is skipped and docker emits its opaque
# "chdir to cwd ... failed" instead of a reason a user can act on.
if (cd "$outside" && env -u GREPAI_WORKSPACE "$root/bin/grepai" mcp-serve) 2>"$tmp/err"; then
  echo 'wrapper accepted a directory outside the mounted workspace' >&2
  exit 1
fi
grep -F 'outside the mounted workspace' "$tmp/err" >/dev/null || {
  echo "wrapper did not explain the workspace limit: $(cat "$tmp/err")" >&2
  exit 1
}
# A directory exactly at the workspace root, and any directory below it, must
# still be admitted.
(cd "$tmp" && env -u GREPAI_WORKSPACE "$root/bin/grepai" mcp-serve)
grep -Fx -- 'mcp-serve' "$CAPTURE" >/dev/null

# The workspace is a PATH prefix, not a string prefix: a sibling directory whose
# name merely starts with the same characters is outside it. A plain
# [[ $dir == $workspace* ]] check would wrongly admit this.
mkdir -p "$tmp-sibling"
if (cd "$tmp-sibling" && env -u GREPAI_WORKSPACE "$root/bin/grepai" mcp-serve) 2>"$tmp/err2"; then
  echo 'wrapper accepted a sibling directory sharing the workspace name prefix' >&2
  exit 1
fi
grep -F 'outside the mounted workspace' "$tmp/err2" >/dev/null || {
  echo "wrapper did not explain the workspace limit for a prefix sibling: $(cat "$tmp/err2")" >&2
  exit 1
}
rmdir "$tmp-sibling"

# --- supplementary groups: host access must survive into the container ------
# Exec'ing as uid:gid alone drops the caller's supplementary groups, so a
# directory writable only through group membership (every group-writable shared
# checkout) refuses `mkdir .grepai` inside the container while the identical
# mkdir succeeds on the host. `docker exec` has no --group-add, so the group set
# has to be applied inside the container. Assert the EXACT reuid/regid/groups so
# a wrapper that merely forwards the primary group cannot pass: that variant
# still fails for a caller whose access comes from a secondary group.
expect_contiguous() {
  local -n _hay=$1; shift
  local _needle=("$@") i j n=${#_hay[@]} m=$#
  for ((i = 0; i + m <= n; i++)); do
    for ((j = 0; j < m; j++)); do
      [[ "${_hay[i + j]}" == "${_needle[j]}" ]] || continue 2
    done
    return 0
  done
  printf 'expected contiguous argv: %s\nactual argv: %s\n' \
    "${_needle[*]}" "${_hay[*]}" >&2
  return 1
}
host_uid=$(id -u)
host_gid=$(id -g)
host_groups=$(id -G | tr ' ' ',')
(cd "$tmp" && "$root/bin/grepai" mcp-serve)
# shellcheck disable=SC2034  # read through the nameref inside expect_contiguous
mapfile -t argv < "$CAPTURE"
expect_contiguous argv setpriv --reuid "$host_uid" --regid "$host_gid" \
  --groups "$host_groups" -- /usr/local/bin/grepai mcp-serve || {
  echo "wrapper does not exec as the caller with the caller's supplementary groups" >&2
  exit 1
}
# setgroups(2) requires CAP_SETGID, which an exec started as the caller does not
# have. The exec must therefore start privileged and drop inside the container.
expect_contiguous argv --user 0:0 || {
  echo 'wrapper cannot apply supplementary groups: exec does not start privileged' >&2
  exit 1
}
# docker exec rejects --group-add ("unknown flag"); a fix that reintroduces it
# would break every call, so pin its absence.
if grep -Fxq -- '--group-add' "$CAPTURE"; then
  echo 'wrapper passed --group-add, which docker exec does not accept' >&2
  exit 1
fi

# The engine wrapper is documented as symlinkable onto PATH. Through a symlink
# it must still locate the REAL checkout's compose.yaml, one level above the
# symlink's parent. Assert the exact path: a negative check is easy to write
# one directory level off and then passes vacuously.
ln -s "$root/bin/grepai-engine" "$tmp/grepai-engine"
: > "$CAPTURE.series"
GREPAI_WORKSPACE="$tmp" "$tmp/grepai-engine" start
grep -Fx -- "$root/compose.yaml" "$CAPTURE.series" >/dev/null || {
  echo "engine wrapper did not resolve the real compose.yaml through a symlink: $(cat "$CAPTURE")" >&2
  exit 1
}

# --- adapter readiness gate -------------------------------------------------
# A missing provider configuration makes the adapter refuse to start, so the
# wrapper must fail with a message naming that cause. A bare "connection
# refused" from the first grepai call reads as a broken container.
if (cd "$tmp" && MOCK_ADAPTER_DOWN=1 "$root/bin/grepai" mcp-serve) 2>"$tmp/err3"; then
  echo 'wrapper ran grepai while the adapter was not ready' >&2
  exit 1
fi
grep -F 'embedding adapter is not ready' "$tmp/err3" >/dev/null || {
  echo "wrapper did not explain the readiness failure: $(cat "$tmp/err3")" >&2
  exit 1
}
if grep -Fq 'connection refused' "$tmp/err3"; then
  echo 'wrapper leaked a raw connection refusal instead of a reason' >&2
  exit 1
fi
# When the adapter is ready, the same call must reach grepai.
(cd "$tmp" && "$root/bin/grepai" mcp-serve)
grep -Fx -- 'mcp-serve' "$CAPTURE" >/dev/null

# --- reload targets the adapter, never PID 1 --------------------------------
# supervisord runs as PID 1 and treats SIGHUP as "restart everything". A reload
# that signalled the container (docker kill --signal=HUP) would therefore bounce
# ollama, the gateway and the indexer to change one schedule. It must address
# the adapter child by exact name.
"$root/bin/grepai-engine" reload
grep -Fx -- 'exec' "$CAPTURE" >/dev/null
grep -Fx -- 'kill' "$CAPTURE" >/dev/null || {
  echo "engine wrapper did not signal the adapter: $(cat "$CAPTURE")" >&2
  exit 1
}
grep -Fx -- '-HUP' "$CAPTURE" >/dev/null || {
  echo "engine wrapper did not send SIGHUP: $(cat "$CAPTURE")" >&2
  exit 1
}
grep -Fx -- '7' "$CAPTURE" >/dev/null || {
  echo "engine wrapper did not address the adapter pid resolved by pgrep: $(cat "$CAPTURE")" >&2
  exit 1
}
# The resolved pid must come from an exact-name match. A substring match would
# also catch grepai-gateway or the indexer's grepai child. Assert this on the
# pgrep invocation specifically: CAPTURE holds the later kill call, so reading
# it here would check the wrong command and pass vacuously.
grep -Fx -- '-x' "$CAPTURE.pgrep" >/dev/null || {
  echo 'engine wrapper matched a process name by substring, not exactly' >&2
  exit 1
}
grep -Fx -- 'grepai-adapter' "$CAPTURE.pgrep" >/dev/null || {
  echo "engine wrapper did not match on grepai-adapter: $(cat "$CAPTURE.pgrep")" >&2
  exit 1
}

# A container where the adapter is not running must say so instead of sending a
# signal to nothing (which would look like a successful reload).
cat > "$tmp/docker" <<'MOCK'
#!/usr/bin/env bash
if [ "${1:-}" = exec ]; then
  case "$*" in
    *pgrep*) exit 1 ;;  # no match: adapter is not running
  esac
fi
printf '%s\n' "$@" > "$CAPTURE"
MOCK
chmod +x "$tmp/docker"
if "$root/bin/grepai-engine" reload 2>"$tmp/err-reload"; then
  echo 'engine wrapper reported a reload while the adapter was not running' >&2
  exit 1
fi
grep -F 'not running' "$tmp/err-reload" >/dev/null || {
  echo "engine wrapper did not explain the missing adapter: $(cat "$tmp/err-reload")" >&2
  exit 1
}

echo 'wrapper.sh: all checks passed'

# --- start reclaims the previous image --------------------------------------
# Each build weighs 4.9GB and a deploy loop leaves one behind every time.
# Measured on the deploying host: 23 images, 112.9GB, one in use. The reclaim
# must be scoped to THIS tool's images: a `docker image prune -a` also removes
# other components' images, which on that host deleted a pinned sandbox image a
# systemd unit referenced. So start must prune by repository reference, not
# globally, and must never touch the image it just started.
cat > "$tmp/docker" <<MOCK
#!/usr/bin/env bash
printf '%s\n' "\$@" >> "\$CAPTURE.series"
case "\${1:-}" in
  images)
    # One old tag and the running one, so the test can assert the running image
    # was not selected for removal.
    case "\$*" in
      *"--format"*) printf 'grepai-engine:old-abc\ngrepai-engine:running-def\n' ;;
    esac
    exit 0 ;;
  inspect)
    case "\$*" in
      *".Config.Image"*|*"{{.Config.Image}}"*) printf 'grepai-engine:running-def\n' ;;
      *".Image"*|*"{{.Image}}"*) printf 'sha256:running\n' ;;
    esac
    exit 0 ;;
esac
printf '%s\n' "\$@" > "\$CAPTURE"
MOCK
chmod +x "$tmp/docker"
: > "$CAPTURE.series"
GREPAI_WORKSPACE="$tmp" "$root/bin/grepai-engine" start
grep -Fx -- 'rmi' "$CAPTURE.series" >/dev/null || {
  echo "start did not reclaim the previous image, so every deploy leaves 4.9GB behind: $(cat "$CAPTURE.series")" >&2
  exit 1
}
grep -q 'grepai-engine:old-abc' "$CAPTURE.series" || {
  echo "start did not remove the old tag: $(cat "$CAPTURE.series")" >&2
  exit 1
}
# 'prune' must never appear: a global prune also removes other components images.
if grep -Fx -- 'prune' "$CAPTURE.series" >/dev/null; then
  echo 'start pruned images globally, which removes other components images' >&2
  exit 1
fi
if grep -q 'grepai-engine:running-def' "$CAPTURE.series"; then
  echo 'start removed the image it is running' >&2
  exit 1
fi

# --- adopt reaches the copy endpoint and reports what it did ----------------
# adopt is the only command that writes points without embedding, so a silent
# failure here looks like a working copy: the worktree appears indexed and
# answers nothing. The wrapper must hit the dedicated endpoint (not search, not
# request) and must surface the two numbers an operator decides on: what was
# copied, and what the next reconcile still has to embed.
cat > "$tmp/docker" <<MOCK
#!/usr/bin/env bash
if [ "\${1:-}" = inspect ]; then printf '%s\n' "$tmp"; exit 0; fi
# Record first: the assertions read the series, and an early return in the
# exec branch would otherwise swallow the evidence the test depends on.
printf '%s\n' "\$@" >> "\$CAPTURE.series"
if [ "\${1:-}" = exec ]; then
  case "\$*" in
    *healthz*) exit 0 ;;
    *"/adopt"*)
      case "\$*" in
        *"not-a-worktree"*)
          printf '{"error":"adopt: /x/not-a-worktree is not a worktree (no .git pointer to <parent>/.git/worktrees/<name> and no <parent>-worktrees/<branch> path)"}'
          exit 0 ;;
      esac
      printf '{"parent":"interface","worktree":"FEATURE-1","points_copied":412,"files_reviewed":1192,"need_embedding":37,"note":"changed files are indexed on the next reconcile"}'
      exit 0 ;;
    *"/search"*)  printf '[]'; exit 0 ;;
  esac
fi
printf '%s\n' "\$@" >> "\$CAPTURE.series"
printf '%s\n' "\$@" > "\$CAPTURE"
MOCK
chmod +x "$tmp/docker"
: > "$CAPTURE.series"
mkdir -p "$tmp/interface-worktrees/FEATURE-1"
out="$(GREPAI_WORKSPACE="$tmp" "$root/bin/grepai-ws" adopt "$tmp/interface-worktrees/FEATURE-1")"
case "$out" in
  *"adopted: interface -> FEATURE-1"*) ;;
  *) echo "adopt did not report the copy: $out" >&2; exit 1 ;;
esac
case "$out" in
  *"points copied   : 412"*) ;;
  *) echo "adopt did not report the copied point count: $out" >&2; exit 1 ;;
esac
case "$out" in
  *"need embedding  : 37"*) ;;
  *) echo "adopt hid the files that still need embedding: $out" >&2; exit 1 ;;
esac
# The endpoint must be the copy, not a search: pointing adopt at /search would
# return results and silently copy nothing.
if grep -q '/search' "$CAPTURE.series"; then
  echo 'adopt called the search endpoint instead of the copy endpoint' >&2
  exit 1
fi
grep -q '/adopt' "$CAPTURE.series" || {
  echo "adopt did not call the copy endpoint: $(cat "$CAPTURE.series")" >&2
  exit 1
}

# A path that is not a worktree must be refused with a reason, not attempted.
if out2="$(GREPAI_WORKSPACE="$tmp" "$root/bin/grepai-ws" adopt "$tmp/not-a-worktree" 2>&1)"; then
  echo "adopt accepted a non-worktree path: $out2" >&2
  exit 1
fi
case "$out2" in
  *"is not a worktree"*) ;;
  *) echo "adopt did not explain the worktree requirement: $out2" >&2; exit 1 ;;
esac
# The hint is the operator-facing part: a refusal with no next step reads as a
# broken command.
case "$out2" in
  *"onto a git worktree"*) ;;
  *) echo "adopt did not say what adopt is for: $out2" >&2; exit 1 ;;
esac
echo 'wrapper.sh: adopt checks passed'
