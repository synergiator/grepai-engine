#!/usr/bin/env bash
# Mutation checks for the embedding adapter.
#
# Every case here is a change that SHOULD break the suite. A test that cannot
# fail is not a test, and these are the behaviours most likely to be
# "simplified" back out by a later edit: single-flight probing, the derived
# degraded gauge, the 429 pass-through, the model rewrite, the body cap.
#
# This exists instead of go-mutesting because that tool does not build on
# current Go (syscall.Dup2 was removed for arm64), and a CI gate that cannot
# install is worse than no gate.
#
# Each mutant is applied to a copy of the real file, the named test is run, and
# the mutant must be killed. Any surviving mutant fails this script.
set -uo pipefail

root=$(cd "$(dirname "$0")/.." && pwd -P)
pkg="$root/gateway/adapter"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0

# mutate <file> <python-replacement-script> <test-name> <description>
mutate() {
  local file=$1 script=$2 test=$3 desc=$4
  local target="$pkg/$file"
  cp "$target" "$work/backup"
  python3 -c "$script" "$target" || { echo "  !! mutation script failed: $desc"; failures=$((failures+1)); cp "$work/backup" "$target"; return; }

  if (cd "$pkg" && go test -run "$test" ./ >/dev/null 2>&1); then
    echo "  SURVIVED: $desc"
    echo "            ($test passed with the mutation applied)"
    failures=$((failures+1))
  else
    echo "  killed:   $desc"
  fi
  cp "$work/backup" "$target"
}

echo "adapter mutation checks"

mutate adapter.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	a.probeMu.Lock()
	defer a.probeMu.Unlock()

	if r, ok := a.probes[p.Name]; ok && time.Since(r.at) < a.cfg.ProbeTTL {
		return r.healthy
	}

	healthy := a.probe(ctx, p)"""
new="""	a.probeMu.Lock()
	if r, ok := a.probes[p.Name]; ok && time.Since(r.at) < a.cfg.ProbeTTL {
		a.probeMu.Unlock()
		return r.healthy
	}
	a.probeMu.Unlock()

	healthy := a.probe(ctx, p)
	a.probeMu.Lock()
	defer a.probeMu.Unlock()"""
assert old in t, "probe lock shape not found"
open(p,"w").write(t.replace(old,new))
' TestConcurrentColdProbeIsSingleFlight "probe performed outside the cache lock"

mutate metrics.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	degraded := 0
	if a.degraded() {
		degraded = 1
	}"""
assert old in t, "degraded computation not found"
open(p,"w").write(t.replace(old,"	degraded := 0"))
' TestDegradedGaugeReflectsProbeCache "degraded gauge hardcoded to zero"

mutate adapter.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	case status == http.StatusUnauthorized:
		a.counters.credReject[p.Name]++
		a.counters.errors[p.Name]++"""
assert old in t, "credential case not found"
open(p,"w").write(t.replace(old,"""	case status == http.StatusUnauthorized:
		a.counters.errors[p.Name]++"""))
' TestCredentialRejectionIsCountedSeparately "credential rejection not counted separately"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="		body = rewriteModel(body, clientModel)"
assert old in t, "rewrite call not found"
open(p,"w").write(t.replace(old,"		_ = clientModel"))
' TestEmbeddingsForwardedAndModelRewrittenBothWays "response model not restored to the caller name"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="	outBody, err := withModel(body, p.Model)"
assert old in t, "outbound rewrite not found"
open(p,"w").write(t.replace(old,"	outBody, err := body, error(nil)"))
' TestEmbeddingsForwardedAndModelRewrittenBothWays "outbound model not rewritten to the provider name"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="	if int64(len(body)) > a.cfg.MaxBody {"
assert old in t, "body cap not found"
open(p,"w").write(t.replace(old,"	if false {"))
' TestBodyOverCapIsRejected "request body cap removed"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		next, ok := a.nextProvider(p)
		if !ok {
			break
		}"""
assert old in t, "failover step not found"
open(p,"w").write(t.replace(old,"""		next, ok := a.nextProvider(p)
		if !ok || true {
			break
		}"""))
' TestFailoverOnTransportError "failover step removed (no second provider)"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	resp, err := a.forward(attemptCtx, p, body, clientModel)"""
assert old in t, "forward call not found"
open(p,"w").write(t.replace(old,"""	resp, err := a.forward(attemptCtx, p, nil, clientModel)"""))
' TestFailoverReplaysBody "request body not replayed on the second attempt"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		failover: resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode >= 500,"""
assert old in t, "failover classification not found"
open(p,"w").write(t.replace(old,"""		failover: resp.StatusCode >= 500,"""))
' TestFailoverOn401IsCountedAsCredentialRejection "401 no longer fails over"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		failover: resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode >= 500,"""
assert old in t, "failover classification not found"
open(p,"w").write(t.replace(old,"""		failover: true,"""))
' TestNonRetryable4xxDoesNotFailOver "every status fails over, including a malformed request"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	if all429 {"""
assert old in t, "all429 branch not found"
open(p,"w").write(t.replace(old,"""	if false {"""))
' TestBoth429KeepsQuotaSignal "total quota exhaustion reported as a generic failure"

mutate adapter.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	until, ok := a.cooldowns[p.Name]
	return ok && time.Now().Before(until)"""
assert old in t, "cooldown check not found"
open(p,"w").write(t.replace(old,"""	_, _ = a.cooldowns[p.Name]
	return false"""))
' Test429CooldownSkipsProviderNextTime "Retry-After cooldown ignored"

mutate handler.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		body, readErr := io.ReadAll(io.LimitReader(resp.Body, responseBufferLimit+1))
		resp.Body.Close()"""
assert old in t, "in-attempt body read not found"
open(p,"w").write(t.replace(old,"""		body, readErr := []byte{}, error(nil)
		_ = resp"""))
' TestSuccessfulBodyIsReadableAfterAttempt "response body read outside the attempt (context already cancelled)"

if [[ $failures -ne 0 ]]; then
  echo "mutation checks FAILED: $failures surviving or broken mutant(s)" >&2
  exit 1
fi
echo "mutation checks passed"
