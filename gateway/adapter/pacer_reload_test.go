package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writePacerFile writes a pacer config to path, so a reload test can replace the
// file between reads the way an operator would.
func writePacerFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// pacerYAML is a whole-week single band so a reload test is not coupled to the
// clock it runs at.
func pacerYAML(mode string, rpm int) string {
	return `mode: ` + mode + `
bands:
  - name: all
    days: [sun, mon, tue, wed, thu, fri, sat]
    start: "00:00"
    end: "00:00"
    rpm: ` + itoa(rpm) + `
    target: 1.0
`
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestReloadAppliesANewCeiling: the operator edits the file and asks for a
// reload; the next admission uses the new rate. This is the whole point of the
// feature - a band change must not need a container recreate.
func TestReloadAppliesANewCeiling(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pacer.yaml")
	writePacerFile(t, path, pacerYAML("on", 10))

	p, err := NewPacer(PacerConfig{}, "UTC")
	if err != nil {
		t.Fatalf("NewPacer: %v", err)
	}
	if err := p.LoadFrom(path); err != nil {
		t.Fatalf("initial load: %v", err)
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Snapshot().EffectiveRPM; got != 10 {
		t.Fatalf("before reload: effective rpm = %d, want 10", got)
	}

	writePacerFile(t, path, pacerYAML("on", 100))
	if err := p.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	// Advance past the slot the old ceiling reserved, so the next Wait is
	// admitting rather than honouring a stale reservation.
	now = now.Add(2 * time.Minute)
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Snapshot().EffectiveRPM; got != 100 {
		t.Fatalf("after reload: effective rpm = %d, want 100", got)
	}
}

// TestReloadCanSwitchModeToEnforcing: the live pacer runs in observe mode until
// the operator trusts the numbers. Flipping to on must be possible without a
// restart, because that is exactly the decision this feature exists to unblock.
func TestReloadCanSwitchModeToEnforcing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pacer.yaml")
	writePacerFile(t, path, pacerYAML("observe", 60))

	p, err := NewPacer(PacerConfig{}, "UTC")
	if err != nil {
		t.Fatalf("NewPacer: %v", err)
	}
	if err := p.LoadFrom(path); err != nil {
		t.Fatalf("initial load: %v", err)
	}
	p.now = func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) }

	if got := p.Snapshot().Mode; got != PaceObserve {
		t.Fatalf("before reload: mode = %q, want observe", got)
	}

	writePacerFile(t, path, pacerYAML("on", 60))
	if err := p.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := p.Snapshot().Mode; got != PaceOn {
		t.Fatalf("after reload: mode = %q, want on", got)
	}

	// And it must actually enforce: two admissions back to back cannot both be
	// immediate at one request per second.
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = p.Wait(ctx)
	if err == nil {
		t.Fatalf("second admission was immediate (%.0fms); enforcing mode did not delay it", time.Since(start).Seconds()*1000)
	}
}

// TestReloadKeepsTheOldConfigWhenTheNewOneIsInvalid: a typo must not silently
// disable pacing or fall back to an unthrottled default. The running pacer
// keeps serving the last good config and the error names the file.
func TestReloadKeepsTheOldConfigWhenTheNewOneIsInvalid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pacer.yaml")
	writePacerFile(t, path, pacerYAML("on", 25))

	p, err := NewPacer(PacerConfig{}, "UTC")
	if err != nil {
		t.Fatalf("NewPacer: %v", err)
	}
	if err := p.LoadFrom(path); err != nil {
		t.Fatalf("initial load: %v", err)
	}
	p.now = func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) }
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}

	// An overlap: the validator refuses it, so this is a startup-style refusal
	// arriving at reload time.
	writePacerFile(t, path, `mode: on
bands:
  - name: a
    days: [mon]
    start: "00:00"
    end: "12:00"
    rpm: 10
    target: 1.0
  - name: b
    days: [mon]
    start: "06:00"
    end: "18:00"
    rpm: 20
    target: 1.0
`)
	if err := p.Reload(); err == nil {
		t.Fatal("reload accepted an overlapping schedule")
	}

	if got := p.Snapshot().EffectiveRPM; got != 25 {
		t.Fatalf("a rejected reload changed the ceiling to %d, want 25 (the last good config)", got)
	}
}

// TestReloadOfAMissingFileIsAnError: deleting the pacer file must be reported,
// not read as "no pacing configured". Silence here would turn a deleted file
// into an unpaced production endpoint.
func TestReloadOfAMissingFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pacer.yaml")
	writePacerFile(t, path, pacerYAML("on", 10))

	p, err := NewPacer(PacerConfig{}, "UTC")
	if err != nil {
		t.Fatalf("NewPacer: %v", err)
	}
	if err := p.LoadFrom(path); err != nil {
		t.Fatalf("initial load: %v", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := p.Reload(); err == nil {
		t.Fatal("reload of a deleted file returned nil; it must be an error")
	}
	// The last good config must survive.
	if got := p.Snapshot().EffectiveRPM; got != 10 {
		t.Fatalf("ceiling = %d after a failed reload, want 10", got)
	}
}

// TestReloadWithoutAPathIsAnError: a pacer built with no file has nothing to
// reload. It must say so rather than silently succeed, or a SIGHUP would look
// like it worked while changing nothing.
func TestReloadWithoutAPathIsAnError(t *testing.T) {
	p, err := NewPacer(PacerConfig{}, "UTC")
	if err != nil {
		t.Fatalf("NewPacer: %v", err)
	}
	if err := p.Reload(); err == nil {
		t.Fatal("Reload with no configured file returned nil")
	}
}

// TestReloadErrorNamesTheFileOnce: the operator reads this message in a log
// line. It has to name the file so the typo is findable, but a doubled path
// ("reload X: X: ...") reads as two nested failures when there is one.
func TestReloadErrorNamesTheFileOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pacer.yaml")
	writePacerFile(t, path, pacerYAML("on", 10))

	p, err := NewPacer(PacerConfig{}, "UTC")
	if err != nil {
		t.Fatalf("NewPacer: %v", err)
	}
	if err := p.LoadFrom(path); err != nil {
		t.Fatalf("initial load: %v", err)
	}

	writePacerFile(t, path, pacerYAML("sideways", 10)) // invalid mode
	err = p.Reload()
	if err == nil {
		t.Fatal("reload accepted an invalid mode")
	}
	if n := strings.Count(err.Error(), path); n != 1 {
		t.Fatalf("error names the path %d times, want 1: %v", n, err)
	}
}
