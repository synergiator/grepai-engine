#!/usr/bin/env bash
# Mutation checks for the adapter pacer.
#
# Each case is a change that SHOULD break the suite. The behaviours chosen are
# the ones a later edit is most likely to "simplify" back out, and each is a
# quota or correctness hazard:
#
#   - overlap/coverage validation (a schedule decided by iteration order)
#   - the target ceiling (floor(rpm*target), never zero)
#   - the whole-week window (a band that silently admits nothing)
#   - observe mode delaying nothing (it would measure nothing)
#   - reservation spacing (N goroutines released together is the burst a
#     ceiling exists to prevent)
#   - AIMD halving on 429 (a wrong declared ceiling becomes unsafe)
#   - Retry-After as a floor (admitted inside a window the provider refused)
#   - the java-time fail-closed path (a bad tz silently shifts every band)
#   - SIGHUP reload adopting the new config (an edit that silently does nothing)
#   - a missing pacer file at reload (a deleted file stops pacing a live
#     endpoint instead of being reported)
#
# go-mutesting does not build on Go 1.25 (syscall.Dup2 removed for arm64), so
# this applies each mutant to a copy of the real file and requires the named
# test to fail.
set -uo pipefail

root=$(cd "$(dirname "$0")/.." && pwd -P)
pkg="$root/gateway/adapter"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0

mutate() {
  local file=$1 script=$2 test=$3 desc=$4
  local target="$pkg/$file"
  cp "$target" "$work/backup"
  python3 -c "$script" "$target" || {
    echo "  !! mutation script failed: $desc"
    failures=$((failures+1))
    cp "$work/backup" "$target"
    return
  }

  if (cd "$pkg" && go test -run "$test" . >/dev/null 2>&1); then
    echo "  SURVIVED: $desc"
    echo "            ($test passed with the mutation applied)"
    failures=$((failures+1))
  else
    echo "  killed:   $desc"
  fi
  cp "$work/backup" "$target"
}

echo "pacer mutation checks"

# Overlap detection removed: two bands claim one minute and the rate becomes
# whatever the selection order picks.
mutate pacer_config.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\t\t\t\tif owner[m] >= 0 {
\t\t\t\t\tother := bandName(c.Bands[owner[m]], owner[m])
\t\t\t\t\treturn fmt.Errorf(\"%s and %s both cover %s %02d:%02d: \"+
\t\t\t\t\t\t\"bands must tile the week exactly, with no overlap\",
\t\t\t\t\t\tother, bandName(b, i),
\t\t\t\t\t\tweekdayName(Weekday(m/1440)), (m%1440)/60, m%60)
\t\t\t\t}"""
assert old in t, "overlap guard not found"
open(p,"w").write(t.replace(old,"\t\t\t\t_ = b"))
' TestOverlapIsRefused "overlapping bands accepted"

# Gap detection removed: hours run unthrottled by accident.
mutate pacer_config.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\tfor m, o := range owner {
\t\tif o < 0 {
\t\t\treturn fmt.Errorf(\"no band covers %s %02d:%02d: the week must be tiled exactly, with no gap\",
\t\t\t\tweekdayName(Weekday(m/1440)), (m%1440)/60, m%60)
\t\t}
\t}"""
assert old in t, "gap guard not found"
open(p,"w").write(t.replace(old,"\t_ = owner"))
' TestGapIsRefusedAtStartup "schedule gap accepted"

# The target is ignored: the ceiling becomes the declared maximum, so the
# headroom the operator asked for disappears.
mutate pacer_config.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\tr := int(float64(b.RPM) * b.Target)
\tif r < 1 {
\t\treturn 1
\t}"""
assert old in t, "target scaling not found"
open(p,"w").write(t.replace(old,"\tr := b.RPM\n\tif false {\n\t\treturn 1\n\t}"))
' TestEffectiveRPMAppliesTarget "target utilisation ignored"

# A zero effective rate is allowed: the index silently stops instead of
# throttling, which reads as a hung service.
mutate pacer_config.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\tr := int(float64(b.RPM) * b.Target)
\tif r < 1 {
\t\treturn 1
\t}"""
assert old in t, "floor at 1 not found"
open(p,"w").write(t.replace(old,"\tr := int(float64(b.RPM) * b.Target)\n\tif false {\n\t\treturn 1\n\t}"))
' TestEffectiveRPMAppliesTarget "zero effective rpm admitted"

# Observe mode delays: it would then measure nothing at all.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\tif mode == PaceObserve {
\t\t// Count it and proceed: delaying here would defeat the measurement.
\t\tp.counters.wouldDelay++
\t\tp.counters.admitted++
\t\tp.mu.Unlock()
\t\treturn nil
\t}"""
assert old in t, "observe branch not found"
open(p,"w").write(t.replace(old,"\tif false {\n\t\tp.counters.wouldDelay++\n\t}"))
' TestObserveModeDelaysNothing "observe mode delays requests"

# Admission returns without reserving: concurrent callers all pass at once.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="\tp.next = start.Add(spacing)"
assert old in t, "reservation not found"
open(p,"w").write(t.replace(old,"\tp.next = now"))
' TestPacerSpacesSequentialAdmissions "admission does not reserve the next slot"

# The 429 signal is ignored: a wrong declared ceiling stays wrong, which is the
# exact condition the AIMD requirement exists to survive.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="\tp.backoffFactor /= 2"
assert old in t, "halving not found"
open(p,"w").write(t.replace(old,"\tp.backoffFactor = p.backoffFactor"))
' TestRateLimitHalvesAndRecovers "429 does not reduce the ceiling"

# Retry-After no longer pushes the next slot: a request is admitted inside the
# window the provider explicitly refused.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\tif retryAfter > 0 {
\t\tuntil := p.now().Add(retryAfter)
\t\tif until.After(p.next) {
\t\t\tp.next = until
\t\t}
\t}"""
assert old in t, "retry-after floor not found"
open(p,"w").write(t.replace(old,"\t_ = retryAfter"))
' TestRetryAfterPushesTheNextSlot "Retry-After ignored"

# A fresh scrape after a 429 reports the pre-backoff ceiling: the gauge shows a
# rate the pacer is not using.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		if s.EffectiveRPM == 0 {
			// Nothing admitted yet under this configuration: report the ceiling
			// the band would admit at, reduced by any backoff in force.
			s.EffectiveRPM = band.EffectiveRPM()
			if p.backoffFactor < 1 {
				scaled := int(float64(s.EffectiveRPM) * p.backoffFactor)
				if scaled < 1 {
					scaled = 1
				}
				s.EffectiveRPM = scaled
			}
		}"""
assert old in t, "snapshot ceiling fallback not found"
open(p,"w").write(t.replace(old,"		_ = band"))
' TestSnapshotReportsTheBackedOffCeilingBeforeTraffic "fresh scrape hides the backoff"

# Reload reads the file but never adopts it: the operator edits the schedule,
# sends SIGHUP, sees "reloaded" in the log, and nothing changes.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\tp.mu.Lock()
\tdefer p.mu.Unlock()
\tp.cfg = cfg
\tp.next = time.Time{}
\tp.effectiveRPM = 0
\tp.backoffFactor = 1
\treturn nil
}"""
assert old in t, "reload adopt block not found"
new="""\tp.mu.Lock()
\tdefer p.mu.Unlock()
\t_ = cfg
\tp.next = time.Time{}
\tp.effectiveRPM = 0
\tp.backoffFactor = 1
\treturn nil
}"""
open(p,"w").write(t.replace(old,new,1))
' TestReloadAppliesANewCeiling "reload does not adopt the new config"

# A rejected reload clears the running schedule: a typo in the file turns into
# a pacer that admits at whatever the zero value means.
#
# The anchor includes the function signature because the same block also appears
# in LoadFrom; targeting the bare block mutates LoadFrom instead, which the test
# never exercises and the mutant then survives.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
marker="func (p *Pacer) Reload() error {"
i=t.find(marker)
assert i >= 0, "Reload not found"
old="""\tcfg, err := readPacerConfig(path)
\tif err != nil {
\t\treturn err
\t}"""
j=t.find(old,i)
assert j >= 0, "reload error branch not found"
new="""\tcfg, err := readPacerConfig(path)
\tif err != nil {
\t\tcfg = PacerConfig{Mode: PaceOff}
\t}"""
open(p,"w").write(t[:j]+new+t[j+len(old):])
' TestReloadKeepsTheOldConfigWhenTheNewOneIsInvalid "failed reload drops the running config"

# A file that has gone missing reads as "no pacing wanted", which is the one
# interpretation that silently removes a ceiling from a live endpoint.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\tif !found {
\t\t// Absence is not "no pacing wanted" at reload time: the file was there
\t\t// before. Treating it as absent would quietly stop pacing a production
\t\t// endpoint the moment someone deleted or renamed the file.
\t\treturn PacerConfig{}, fmt.Errorf("%s: file does not exist", path)
\t}"""
assert old in t, "absence guard not found"
open(p,"w").write(t.replace(old,"""\tif !found {
\t\treturn PacerConfig{Mode: PaceOff}, nil
\t}"""))
' TestReloadOfAMissingFileIsAnError "deleted pacer file silently disables pacing"

# The zone resolves to a FIXED offset: every winter band is right and every
# summer band shifts by an hour. No boundary test written in UTC can see this,
# because BandAt reads whatever wall clock its caller supplies; the defect lives
# in zone RESOLUTION.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\t\tloc, err = time.LoadLocation(tz)
\t\tif err != nil {
\t\t\treturn nil, err
\t\t}"""
assert old in t, "tz resolution block not found"
new="""\t\tloc, err = time.LoadLocation(tz)
\t\tif err != nil {
\t\t\treturn nil, err
\t\t}
\t\tloc = time.FixedZone("fixed", 3600)"""
open(p,"w").write(t.replace(old,new,1))
' TestPacerLocationIsDSTAware "zone resolved as a fixed offset (DST-blind)"

# A misspelled zone falls back to UTC instead of refusing to start, so bands
# silently fire at the wrong local hour and nothing reports it.
mutate pacer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""\t\tloc, err = time.LoadLocation(tz)
\t\tif err != nil {
\t\t\treturn nil, err
\t\t}"""
assert old in t, "tz resolution block not found"
new="""\t\tloc, err = time.LoadLocation(tz)
\t\tif err != nil {
\t\t\tloc = time.UTC
\t\t}"""
open(p,"w").write(t.replace(old,new,1))
' TestPacerRefusesAnUnknownZone "unknown zone silently falls back to UTC"

if [[ $failures -ne 0 ]]; then
  echo "mutation checks FAILED: $failures surviving or broken mutant(s)"
  exit 1
fi
echo "mutation checks passed"
