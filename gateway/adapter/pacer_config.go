// Pacer: time-banded admission control for outbound provider requests.
//
// The adapter used to forward every request as fast as grepai produced them.
// Against a shared production endpoint that is both impolite and invisible:
// measured 2026-12-09, a first index of a 354 MB worktree issued 50 embedding
// requests in ten minutes unpaced, and nothing in the system could say at what
// rate. A declared ceiling is only as good as the operator's knowledge of it,
// so the pacer has to be safe when the number is wrong, and it has to be able
// to observe before it starts refusing.
//
// Two things are deliberate:
//
//   - Band selection is evaluated on EVERY admission. A cached window is a
//     correctness bug at a boundary: the band that admitted a request is not
//     necessarily the band in force when the next one arrives, and a cache
//     makes the transition invisible for up to its TTL.
//   - Overlap is a startup failure, not a resolved ambiguity. The recorded
//     near-miss on this ticket was a night band written Mo-Fr beside a weekend
//     band claiming Fri 17-24; both look reasonable, they double-claim a
//     window, and only a refusal catches it before it ships.
package adapter

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// PaceMode selects what the pacer does with a request it would have delayed.
type PaceMode string

const (
	// PaceOn delays the request until its slot. The default for a
	// quota-bearing provider.
	PaceOn PaceMode = "on"
	// PaceObserve counts what would have been delayed and delays nothing.
	// That is how a ceiling gets tuned against real demand instead of a guess.
	PaceObserve PaceMode = "observe"
	// PaceOff admits immediately and counts nothing.
	PaceOff PaceMode = "off"
)

// Weekday is a band's day, using the same numbering as time.Weekday.
type Weekday int

func (d *Weekday) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	*d = Weekday(-1)
	for i, name := range []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"} {
		if strings.EqualFold(strings.TrimSpace(s), name) {
			*d = Weekday(i)
			return nil
		}
	}
	return fmt.Errorf("unknown day %q (want one of sun mon tue wed thu fri sat)", s)
}

// ClockTime is a minute-of-day, parsed from "HH:MM".
type ClockTime struct {
	Hour, Minute int
	// raw preserves the operator's text for error messages.
	raw string
}

func (c *ClockTime) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	hour, minute, err := parseClock(s)
	if err != nil {
		return err
	}
	c.Hour, c.Minute, c.raw = hour, minute, s
	return nil
}

func parseClock(s string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("time %q is not HH:MM", s)
	}
	h, err := strconv.Atoi(parts[0])
	if err != nil || h < 0 || h > 23 {
		return 0, 0, fmt.Errorf("time %q has an invalid hour", s)
	}
	m, err := strconv.Atoi(parts[1])
	if err != nil || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("time %q has an invalid minute", s)
	}
	return h, m, nil
}

func (c ClockTime) minutes() int { return c.Hour*60 + c.Minute }

func (c ClockTime) String() string {
	if c.raw != "" {
		return c.raw
	}
	return fmt.Sprintf("%02d:%02d", c.Hour, c.Minute)
}

// Band is one schedule window with its ceiling.
//
// Two shapes exist because the week needs both, and each fails on the other's
// case:
//
//   - Days + Start/End is a window that REPEATS on each listed day. Business
//     hours are this: 07:00-17:00 every weekday. Expressing it as one
//     start_day..end_day span instead would claim Monday 07:00 through Friday
//     17:00 continuously, nights included.
//   - StartDay + EndDay + Start/End is ONE continuous window. A weekend is
//     this: Friday 17:00 through Monday 07:00 is 62 hours and cannot be a day
//     list with a daily window.
type Band struct {
	Name string `yaml:"name"`
	// Days makes this a repeating daily window on each listed day.
	Days []Weekday `yaml:"days"`
	// StartDay and EndDay make this one continuous window. Both or neither.
	StartDay *Weekday `yaml:"start_day"`
	EndDay   *Weekday `yaml:"end_day"`
	Start    ClockTime `yaml:"start"`
	End      ClockTime `yaml:"end"`
	RPM      int       `yaml:"rpm"`
	// Target is the utilisation of RPM the operator wants held, as a fraction.
	// The effective ceiling is floor(RPM*Target), so a target below 1 leaves
	// deliberate headroom under the declared maximum.
	Target float64 `yaml:"target"`
}

// BaselineRPM reports the band's declared ceiling before utilisation.
func (b Band) BaselineRPM() int { return b.RPM }

// EffectiveRPM is the rate the band actually admits at.
//
// floor(rpm*target) with a floor of 1: a target that computes to zero would
// stop all progress, which reads as a hung index rather than a throttle.
func (b Band) EffectiveRPM() int {
	if b.Target <= 0 {
		return 1
	}
	r := int(float64(b.RPM) * b.Target)
	if r < 1 {
		return 1
	}
	if r > b.RPM {
		return b.RPM
	}
	return r
}

// span is a half-open interval in minutes-of-week, 0..10079.
type span struct{ start, end int }

const minutesPerWeek = 7 * 24 * 60

// spans expands the band into minute-of-week intervals, so day and midnight
// wrapping are resolved once instead of being re-derived in Covers.
func (b Band) spans() []span {
	startMin := b.Start.minutes()
	endMin := b.End.minutes()

	if len(b.Days) > 0 {
		var out []span
		for _, d := range b.Days {
			base := int(d) * 1440
			if endMin > startMin {
				out = append(out, span{base + startMin, base + endMin})
				continue
			}
			// Wraps midnight: to the end of this day, then the next day's
			// opening hours. The next day may wrap the week.
			out = append(out, span{base + startMin, base + 1440})
			nextBase := ((int(d) + 1) % 7) * 1440
			out = append(out, span{nextBase, nextBase + endMin})
		}
		return out
	}

	if b.StartDay == nil || b.EndDay == nil {
		return nil
	}
	s := int(*b.StartDay)*1440 + startMin
	e := int(*b.EndDay)*1440 + endMin
	if s == e {
		return []span{{0, minutesPerWeek}}
	}
	if s < e {
		return []span{{s, e}}
	}
	return []span{{s, minutesPerWeek}, {0, e}}
}

// Covers reports whether this band claims the given weekday and minute.
func (b Band) Covers(day Weekday, minute int) bool {
	pos := int(day)*1440 + minute
	for _, s := range b.spans() {
		if pos >= s.start && pos < s.end {
			return true
		}
	}
	return false
}

// PacerConfig is one provider's pacing contract.
type PacerConfig struct {
	Mode  PaceMode `yaml:"mode"`
	Bands []Band   `yaml:"bands"`
	// FailOpen bypasses pacing when the pacer itself cannot decide. The
	// default is false: for a quota-bearing provider, exceeding the quota is
	// worse than a slow index.
	FailOpen bool `yaml:"fail_open"`
}

// Validate is the fail-closed gate. Every message names the band at fault,
// because "invalid configuration" without a location is a support ticket.
func (c PacerConfig) Validate() error {
	switch c.Mode {
	case PaceOn, PaceObserve, PaceOff:
	case "":
		return fmt.Errorf("pacer mode is required (on, observe or off)")
	default:
		return fmt.Errorf("pacer mode %q is not one of on, observe, off", c.Mode)
	}
	if c.Mode == PaceOff {
		return nil
	}
	if len(c.Bands) == 0 {
		return fmt.Errorf("pacer mode %q needs at least one band", c.Mode)
	}

	for i, b := range c.Bands {
		name := bandName(b, i)
		if b.RPM <= 0 {
			return fmt.Errorf("%s: rpm must be positive, got %d", name, b.RPM)
		}
		if b.Target <= 0 || b.Target > 1 {
			return fmt.Errorf("%s: target must be in (0,1], got %v", name, b.Target)
		}
		if b.Start.Hour < 0 || b.Start.Hour > 23 || b.Start.Minute < 0 || b.Start.Minute > 59 {
			return fmt.Errorf("%s: start %q is not a valid time", name, b.Start.String())
		}
		if b.End.Hour < 0 || b.End.Hour > 23 || b.End.Minute < 0 || b.End.Minute > 59 {
			return fmt.Errorf("%s: end %q is not a valid time", name, b.End.String())
		}
		hasDays := len(b.Days) > 0
		hasSpan := b.StartDay != nil || b.EndDay != nil
		if hasDays && hasSpan {
			return fmt.Errorf("%s: use either days (a repeating window) or start_day/end_day (one continuous window), not both", name)
		}
		if !hasDays && !hasSpan {
			return fmt.Errorf("%s: needs either days or start_day/end_day", name)
		}
		if hasSpan && (b.StartDay == nil || b.EndDay == nil) {
			return fmt.Errorf("%s: start_day and end_day must be given together", name)
		}
		for _, d := range b.Days {
			if d < 0 || d > 6 {
				return fmt.Errorf("%s: %q is not a day name", name, string(rune(d)))
			}
		}
		if b.StartDay != nil && (*b.StartDay < 0 || *b.StartDay > 6) {
			return fmt.Errorf("%s: start_day must be a day name", name)
		}
		if b.EndDay != nil && (*b.EndDay < 0 || *b.EndDay > 6) {
			return fmt.Errorf("%s: end_day must be a day name", name)
		}
	}

	// The week must be tiled exactly: no overlap, no gap. Overlap means the
	// rate is whatever the selection order happens to pick; a gap means some
	// hours run unthrottled by accident. Both are refused at startup, because
	// a wrong schedule at 3am is exactly what nobody notices.
	owner := make([]int, minutesPerWeek)
	for i := range owner {
		owner[i] = -1
	}
	for i, b := range c.Bands {
		for _, s := range b.spans() {
			for m := s.start; m < s.end && m < minutesPerWeek; m++ {
				if owner[m] >= 0 {
					other := bandName(c.Bands[owner[m]], owner[m])
					return fmt.Errorf("%s and %s both cover %s %02d:%02d: "+
						"bands must tile the week exactly, with no overlap",
						other, bandName(b, i),
						weekdayName(Weekday(m/1440)), (m%1440)/60, m%60)
				}
				owner[m] = i
			}
		}
	}
	for m, o := range owner {
		if o < 0 {
			return fmt.Errorf("no band covers %s %02d:%02d: the week must be tiled exactly, with no gap",
				weekdayName(Weekday(m/1440)), (m%1440)/60, m%60)
		}
	}
	return nil
}

func bandName(b Band, i int) string {
	if b.Name != "" {
		return b.Name
	}
	return fmt.Sprintf("band[%d]", i)
}

func weekdayName(d Weekday) string {
	return []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}[d]
}

// BandAt returns the band in force at the given local time.
//
// A time no band covers is not an error at runtime: it means the schedule has
// a hole, and admitting at the slowest configured rate keeps the service
// working while the gap is visible in metrics. That is the opposite of the
// startup check, which refuses a hole outright.
func (c PacerConfig) BandAt(t time.Time) (Band, bool) {
	day := Weekday(t.Weekday())
	minute := t.Hour()*60 + t.Minute()
	for _, b := range c.Bands {
		if b.Covers(day, minute) {
			return b, true
		}
	}
	return Band{}, false
}

// LoadPacerFile reads a pacer config from YAML. An absent file returns
// (zero, false, nil) so the caller can apply its own default rather than
// treating absence as an error.
func LoadPacerFile(path string) (PacerConfig, bool, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return PacerConfig{}, false, nil
	}
	if err != nil {
		return PacerConfig{}, false, err
	}
	defer f.Close()

	var cfg PacerConfig
	dec := yaml.NewDecoder(bufio.NewReader(f))
	dec.KnownFields(true) // a misspelled key silently disables a band
	if err := dec.Decode(&cfg); err != nil {
		return PacerConfig{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, true, nil
}
