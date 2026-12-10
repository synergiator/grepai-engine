package adapter

import (
	"context"
	"testing"
	"time"
)

// allWeek is a single band covering the whole week, so scheduler tests are not
// coupled to the time of day they happen to run at.
func allWeek(rpm int) PacerConfig {
	return PacerConfig{
		Mode: PaceOn,
		Bands: []Band{{
			Name: "all", Days: []Weekday{0, 1, 2, 3, 4, 5, 6},
			Start: ClockTime{Hour: 0}, End: ClockTime{Hour: 0},
			RPM: rpm, Target: 1.0,
		}},
	}
}

// newTestPacer builds a pacer with a controllable clock.
func newTestPacer(t *testing.T, cfg PacerConfig) (*Pacer, *time.Time) {
	t.Helper()
	p, err := NewPacer(cfg, "UTC")
	if err != nil {
		t.Fatalf("NewPacer: %v", err)
	}
	// Freeze at a Wednesday noon so band selection is deterministic.
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	return p, &now
}

// TestPacerSpacesSequentialAdmissions: the second request waits one interval
// after the first, so a caller cannot exceed the ceiling by calling in a loop.
func TestPacerSpacesSequentialAdmissions(t *testing.T) {
	cfg := allWeek(60) // one per second
	p, now := newTestPacer(t, cfg)

	if err := p.Wait(context.Background()); err != nil {
		t.Fatalf("first Wait: %v", err)
	}
	// Immediately again: this must wait about one interval. Use a short
	// context to prove the wait happens without sleeping for a second.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := p.Wait(ctx)
	if err == nil {
		t.Fatal("a second immediate admission did not wait")
	}
	if err != context.DeadlineExceeded {
		t.Fatalf("wait returned %v, want DeadlineExceeded", err)
	}
	_ = now

	snap := p.Snapshot()
	if snap.Delayed != 1 {
		t.Fatalf("delayed counter %d, want 1", snap.Delayed)
	}
}

// TestObserveModeDelaysNothing: the whole point of observe is to measure what a
// schedule would cost without paying it.
func TestObserveModeDelaysNothing(t *testing.T) {
	cfg := allWeek(60)
	cfg.Mode = PaceObserve
	p, _ := newTestPacer(t, cfg)

	for i := 0; i < 20; i++ {
		// A tight context would fail if observe actually waited.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		err := p.Wait(ctx)
		cancel()
		if err != nil {
			t.Fatalf("observe mode delayed request %d: %v", i, err)
		}
	}
	snap := p.Snapshot()
	if snap.Delayed != 0 {
		t.Fatalf("observe mode recorded %d delays, want 0", snap.Delayed)
	}
	if snap.WouldDelay == 0 {
		t.Fatal("observe mode recorded nothing: it would be measuring nothing")
	}
}

// TestOffModeAdmitsAndCountsNothing: off is the default, and it must be a true
// bypass rather than a very high ceiling.
func TestOffModeAdmitsAndCountsNothing(t *testing.T) {
	p, _ := newTestPacer(t, PacerConfig{Mode: PaceOff})
	for i := 0; i < 50; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		err := p.Wait(ctx)
		cancel()
		if err != nil {
			t.Fatalf("off mode delayed: %v", err)
		}
	}
	snap := p.Snapshot()
	if snap.Delayed != 0 || snap.WouldDelay != 0 {
		t.Fatalf("off mode counted: %+v", snap)
	}
}

// TestRateLimitHalvesAndRecovers is the AIMD requirement: the pacer must be
// safe when the declared ceiling is wrong.
func TestRateLimitHalvesAndRecovers(t *testing.T) {
	p, _ := newTestPacer(t, allWeek(50))
	// Establish the effective rate.
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Snapshot().EffectiveRPM; got != 50 {
		t.Fatalf("effective rpm %d, want 50", got)
	}

	p.NoteRateLimited(0)
	if got := p.Snapshot().Backoff; got != 0.5 {
		t.Fatalf("backoff %v after one 429, want 0.5", got)
	}
	// The ceiling in force is halved, not the configured value.
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Snapshot().EffectiveRPM; got != 25 {
		t.Fatalf("effective rpm %d after a 429, want 25", got)
	}

	for i := 0; i < 8; i++ {
		p.Recover()
	}
	if got := p.Snapshot().Backoff; got != 1.0 {
		t.Fatalf("backoff %v after recovery, want 1.0 (clamped)", got)
	}
	if got := p.Snapshot().RateLimited; got != 1 {
		t.Fatalf("429 counter %d, want 1", got)
	}
}

// TestRetryAfterPushesTheNextSlot: a provider saying "not for 90 seconds" is
// the most precise statement available about its ceiling.
func TestRetryAfterPushesTheNextSlot(t *testing.T) {
	// 6000 rpm is a 10ms interval, so a 100ms context would normally admit the
	// next request easily. That is what makes this test able to fail: the only
	// reason it can time out is the provider's Retry-After floor. At 600 rpm the
	// interval equals the timeout and the test would pass even with the floor
	// removed, which is how this mutant survived once already.
	p, _ := newTestPacer(t, allWeek(6000))
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.NoteRateLimited(90 * time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := p.Wait(ctx)
	if err == nil {
		t.Fatal("a request was admitted inside the provider's Retry-After window")
	}
	if err != context.DeadlineExceeded {
		t.Fatalf("wait returned %v, want DeadlineExceeded", err)
	}

	// Guard the premise: without the floor this rate admits well inside 100ms.
	fast, _ := newTestPacer(t, allWeek(6000))
	if err := fast.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	okCtx, okCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer okCancel()
	if err := fast.Wait(okCtx); err != nil {
		t.Fatalf("a 6000 rpm pacer should admit inside 100ms without a floor: %v", err)
	}
}

// TestUncoveredTimeUsesTheSlowestBand: a hole must degrade to the slowest
// configured rate, never to unthrottled.
func TestUncoveredTimeUsesTheSlowestBand(t *testing.T) {
	mon := Weekday(1)
	cfg := PacerConfig{
		Mode: PaceOn,
		Bands: []Band{
			{Name: "weekday", Days: []Weekday{mon}, Start: ClockTime{Hour: 0}, End: ClockTime{Hour: 12}, RPM: 100, Target: 1.0},
		},
	}
	p, now := newTestPacer(t, cfg)
	*now = time.Date(2026, 12, 9, 12, 30, 0, 0, time.UTC) // Wednesday, uncovered
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Snapshot().EffectiveRPM; got != 100 {
		// The slowest configured band is 100 here (only one band), so this is
		// the expected fallback; the assertion guards against 0/unlimited.
		t.Fatalf("effective rpm %d, want the slowest band (100)", got)
	}
}

// TestBandChangeTakesEffectOnNextAdmission: no cached window, so a boundary
// crossing is visible immediately rather than after a TTL.
func TestBandChangeTakesEffectOnNextAdmission(t *testing.T) {
	mon := Weekday(1)
	cfg := PacerConfig{
		Mode: PaceOn,
		Bands: []Band{
			{Name: "slow", Days: []Weekday{mon}, Start: ClockTime{Hour: 0}, End: ClockTime{Hour: 12}, RPM: 10, Target: 1.0},
			{Name: "fast", Days: []Weekday{mon}, Start: ClockTime{Hour: 12}, End: ClockTime{Hour: 0}, RPM: 100, Target: 1.0},
		},
	}
	p, now := newTestPacer(t, cfg)
	*now = time.Date(2026, 12, 7, 11, 59, 0, 0, time.UTC) // Monday, still slow
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Snapshot(); got.Band != "slow" || got.EffectiveRPM != 10 {
		t.Fatalf("before the boundary: band=%q rpm=%d", got.Band, got.EffectiveRPM)
	}
	*now = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC) // exactly the boundary
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Snapshot(); got.Band != "fast" || got.EffectiveRPM != 100 {
		t.Fatalf("at the boundary: band=%q rpm=%d", got.Band, got.EffectiveRPM)
	}
}

// TestSnapshotReportsTheCeilingBeforeTraffic: a fresh scrape read
// effective_rpm=0, which is indistinguishable from pacing being disabled. The
// gauge must report what the band in force would admit.
func TestSnapshotReportsTheCeilingBeforeTraffic(t *testing.T) {
	p, _ := newTestPacer(t, allWeek(50))
	snap := p.Snapshot()
	if snap.Admitted != 0 {
		t.Fatalf("premise broken: %d admissions recorded", snap.Admitted)
	}
	if snap.EffectiveRPM != 50 {
		t.Fatalf("fresh snapshot reported effective_rpm=%d, want the band ceiling 50", snap.EffectiveRPM)
	}
	if snap.Band != "all" {
		t.Fatalf("fresh snapshot reported band %q, want \"all\"", snap.Band)
	}
}

// TestSnapshotReportsTheBackedOffCeilingBeforeTraffic: after a 429 and before
// the next admission, the reported ceiling must already reflect the backoff, or
// an operator watching the gauge sees the rate it is no longer using.
func TestSnapshotReportsTheBackedOffCeilingBeforeTraffic(t *testing.T) {
	p, _ := newTestPacer(t, allWeek(50))
	p.NoteRateLimited(0)
	if got := p.Snapshot().EffectiveRPM; got != 25 {
		t.Fatalf("effective_rpm %d after a 429 and before traffic, want 25", got)
	}
}
