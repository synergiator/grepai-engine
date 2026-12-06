#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd -P)
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
cat > "$tmp/docker" <<'MOCK'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$CAPTURE"
MOCK
chmod +x "$tmp/docker"
export PATH="$tmp:$PATH" CAPTURE="$tmp/args"
(cd "$tmp" && "$root/bin/grepai" mcp-serve)
grep -Fx -- '-i' "$CAPTURE" >/dev/null
grep -Fx -- 'mcp-serve' "$CAPTURE" >/dev/null
if grep -Fx -- '-t' "$CAPTURE" >/dev/null; then echo 'wrapper allocated a TTY' >&2; exit 1; fi
