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
printf '%s\n' "\$@" > "\$CAPTURE"
MOCK
chmod +x "$tmp/docker"
export PATH="$tmp:$PATH" CAPTURE="$tmp/args"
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

# The engine wrapper is documented as symlinkable onto PATH. Through a symlink
# it must still locate the REAL checkout's compose.yaml, one level above the
# symlink's parent. Assert the exact path: a negative check is easy to write
# one directory level off and then passes vacuously.
ln -s "$root/bin/grepai-engine" "$tmp/grepai-engine"
GREPAI_WORKSPACE="$tmp" "$tmp/grepai-engine" start
grep -Fx -- "$root/compose.yaml" "$CAPTURE" >/dev/null || {
  echo "engine wrapper did not resolve the real compose.yaml through a symlink: $(cat "$CAPTURE")" >&2
  exit 1
}
