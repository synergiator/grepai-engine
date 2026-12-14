package adapter

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"sync"
	"time"
)

// Pacer admits requests at a time-banded rate.
//
// Admission is a reservation, not a sleep between calls: the caller takes the
// next free slot under a mutex, so concurrent requests are spaced rather than
// released together. A sleep-between-calls design lets N goroutines all pass
// at once and then all sleep, which produces exactly the burst a ceiling is
// meant to prevent.
//
// The rate is re-derived on every admission from the band in force, so no
// window is cached across a boundary. A band change takes effect on the next
// request.
type Pacer struct {
	cfg PacerConfig
	// loc resolves the band's days and hours. DST is handled by the tz
	// database rather than by arithmetic on a fixed offset.
	loc *time.Location
	// now is injectable so band selection can be tested at a boundary
	// instead of waiting for one.
	now func() time.Time

	mu sync.Mutex
	// next is the earliest instant the next request may start.
	next time.Time
	// effectiveRPM is the band ceiling currently in force, kept so a 429 can
	// halve what was actually being admitted rather than the configured value.
	effectiveRPM int
	// backoffFactor is the AIMD multiplier, 1 when nothing has been rate
	// limited. It halves on a 429 and recovers additively.
	backoffFactor float64

	// path is the pacer config this pacer reloads from. Empty means the config
	// came from the environment and there is nothing to reload: say so rather
	// than succeed silently, or a SIGHUP looks like it worked while changing
	// nothing.
	path string

	counters pacerCounters
}

// pacerCounters is what /metrics exposes. Throttling must be visible or it
// reads as the service being slow.
type pacerCounters struct {
	admitted    int64
	delayed     int64
	wouldDelay  int64
	byBand      map[string]int64
	rateLimited int64
}

// NewPacer builds a pacer. The location is resolved here so a bad tz is a
// startup refusal naming the zone, not a silent fallback to UTC that shifts
// every band by the operator's offset.
func NewPacer(cfg PacerConfig, tz string) (*Pacer, error) {
	loc := time.UTC
	if tz != "" {
		var err error
		loc, err = time.LoadLocation(tz)
		if err != nil {
			return nil, err
		}
	}
	p := &Pacer{
		cfg:           cfg,
		loc:           loc,
		now:           time.Now,
		backoffFactor: 1,
		counters:      pacerCounters{byBand: map[string]int64{}},
	}
	return p, nil
}

// Location is the resolved zone, for the startup log line. A wrong tz is then
// visible as a wrong offset rather than as bands that fire at odd hours.
func (p *Pacer) Location() *time.Location { return p.loc }

// File is the config path this pacer reloads from, empty when the schedule came
// from the environment.
func (p *Pacer) File() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.path
}

// LoadFrom reads the pacer config from path and adopts it, remembering the path
// so Reload can re-read the same file.
//
// This exists separately from NewPacer because the adapter is built before the
// supervisor's signal handler is installed: the initial configuration comes
// from the environment, and the file (when configured) is applied here.
func (p *Pacer) LoadFrom(path string) error {
	if path == "" {
		return errors.New("adapter: pacer file path is empty")
	}
	cfg, err := readPacerConfig(path)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg = cfg
	p.path = path
	// The reservation and the AIMD state belong to the OLD schedule. Carrying
	// them across a reload would delay the first request of a new, faster band
	// by the spacing of the old, slower one, which reads as the reload having
	// half-worked.
	p.next = time.Time{}
	p.effectiveRPM = 0
	p.backoffFactor = 1
	return nil
}

// Reload re-reads the pacer config from the path it was loaded from.
//
// The running config is REPLACED only after the new file validates, so a typo
// leaves the last good schedule in force instead of silently disabling pacing.
// An unparsable file, an overlapping schedule and a deleted file are all errors
// naming the cause; none of them falls back to an unthrottled default, because
// doing so would turn an operator typo into an over-quota production run.
func (p *Pacer) Reload() error {
	if p == nil {
		return errors.New("adapter: nil pacer")
	}
	p.mu.Lock()
	path := p.path
	p.mu.Unlock()
	if path == "" {
		return errors.New("adapter: no pacer file configured; nothing to reload")
	}
	// readPacerConfig already names the file in every error it returns, so
	// wrapping it again would only repeat the path.
	cfg, err := readPacerConfig(path)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg = cfg
	p.next = time.Time{}
	p.effectiveRPM = 0
	p.backoffFactor = 1
	return nil
}

// readPacerConfig loads and validates one file, so LoadFrom and Reload cannot
// diverge on how strict they are.
func readPacerConfig(path string) (PacerConfig, error) {
	cfg, found, err := LoadPacerFile(path)
	if err != nil {
		return PacerConfig{}, err
	}
	if !found {
		// Absence is not "no pacing wanted" at reload time: the file was there
		// before. Treating it as absent would quietly stop pacing a production
		// endpoint the moment someone deleted or renamed the file.
		return PacerConfig{}, fmt.Errorf("%s: file does not exist", path)
	}
	if err := cfg.Validate(); err != nil {
		return PacerConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Wait blocks until the caller may issue one provider request.
//
// It returns nil having admitted the request, or an error if the context ended
// first. In observe mode it returns immediately and records what it would have
// delayed, which is the whole point of that mode.
func (p *Pacer) Wait(ctx context.Context) error {
	if p == nil || p.cfg.Mode == PaceOff {
		return nil
	}

	p.mu.Lock()
	now := p.now()
	band, ok := p.cfg.BandAt(now.In(p.loc))
	bandName := "uncovered"
	rpm := 0
	if ok {
		bandName = band.Name
		rpm = band.EffectiveRPM()
	}
	// A schedule hole is not a licence to run unthrottled. The slowest band is
	// the safest approximation of "the operator did not intend this".
	if !ok {
		rpm = slowestRPM(p.cfg.Bands)
	}
	if rpm < 1 {
		rpm = 1
	}
	// AIMD: the ceiling in force is the band's rate reduced by any backoff,
	// never below 1.
	if p.backoffFactor < 1 {
		scaled := int(float64(rpm) * p.backoffFactor)
		if scaled < 1 {
			scaled = 1
		}
		rpm = scaled
	}
	p.effectiveRPM = rpm
	interval := time.Minute / time.Duration(rpm)

	start := now
	if p.next.After(start) {
		start = p.next
	}
	// Jitter the spacing between reservations, never the ceiling and never the
	// first slot: the point is to avoid a metronomic pattern against the
	// provider without making the very first request of a run sleep for no
	// reason, and without ever exceeding the declared rate.
	spacing := interval
	if interval > 1 {
		spacing += time.Duration(rand.Int63n(int64(interval/10) + 1))
	}
	p.next = start.Add(spacing)

	delay := start.Sub(now)
	mode := p.cfg.Mode
	p.counters.byBand[bandName]++
	if delay <= 0 {
		p.counters.admitted++
		p.mu.Unlock()
		return nil
	}
	if mode == PaceObserve {
		// Count it and proceed: delaying here would defeat the measurement.
		p.counters.wouldDelay++
		p.counters.admitted++
		p.mu.Unlock()
		return nil
	}
	p.counters.delayed++
	p.mu.Unlock()

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// NoteRateLimited halves the admission rate for the rest of the window and
// logs it.
//
// A declared ceiling is only as good as the operator's knowledge of it, so the
// pacer must be safe when that number is wrong. Halving on the provider's own
// signal is the cheapest correction; recovery is additive so it does not snap
// back to the ceiling that just failed.
func (p *Pacer) NoteRateLimited(retryAfter time.Duration) {
	if p == nil || p.cfg.Mode == PaceOff {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.counters.rateLimited++
	p.backoffFactor /= 2
	if p.backoffFactor < 0.0625 {
		p.backoffFactor = 0.0625
	}
	// A provider-supplied retry delay is a floor on how far ahead the next
	// admission may be: it is the provider telling us precisely when it is
	// willing to talk again.
	if retryAfter > 0 {
		until := p.now().Add(retryAfter)
		if until.After(p.next) {
			p.next = until
		}
	}
	log.Printf("adapter: provider rate limited, pacer backoff now %.3f of the band ceiling", p.backoffFactor)
}

// Recover adds back rate after a clean window, one step at a time.
func (p *Pacer) Recover() {
	if p == nil || p.cfg.Mode == PaceOff {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.backoffFactor += 0.125
	if p.backoffFactor > 1 {
		p.backoffFactor = 1
	}
}

// PacerSnapshot is the metrics view, taken under the lock so a scrape cannot
// observe a torn pair.
type PacerSnapshot struct {
	Mode         PaceMode
	EffectiveRPM int
	Band         string
	Target       float64
	Admitted     int64
	Delayed      int64
	WouldDelay   int64
	RateLimited  int64
	Backoff      float64
}

func (p *Pacer) Snapshot() PacerSnapshot {
	if p == nil {
		return PacerSnapshot{Mode: PaceOff}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	band, ok := p.cfg.BandAt(p.now().In(p.loc))
	s := PacerSnapshot{
		Mode: p.cfg.Mode,
		// The effective rate is derived from the band in force, not only from
		// the last admission: before any traffic the gauge read 0, which looks
		// like "pacing disabled" rather than "no requests yet".
		EffectiveRPM: p.effectiveRPM,
		Admitted:     p.counters.admitted,
		Delayed:      p.counters.delayed,
		WouldDelay:   p.counters.wouldDelay,
		RateLimited:  p.counters.rateLimited,
		Backoff:      p.backoffFactor,
	}
	if ok {
		s.Band = band.Name
		s.Target = band.Target
		if s.EffectiveRPM == 0 {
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
		}
	}
	return s
}

// slowestRPM is the lowest effective rate among the configured bands, used
// when a schedule hole is encountered at runtime.
func slowestRPM(bands []Band) int {
	lowest := 0
	for _, b := range bands {
		r := b.EffectiveRPM()
		if lowest == 0 || r < lowest {
			lowest = r
		}
	}
	return lowest
}
