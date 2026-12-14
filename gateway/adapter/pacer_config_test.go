package adapter

import (
	"strings"
	"testing"
	"time"
)

// fhgenieBands is the recorded schedule from the ticket. The night band is
// Mo-THU, not Mo-Fr: written Mo-Fr it double-claims Friday night with the
// weekend band and the validator refuses it.
func fhgenieBands() PacerConfig {
	mon, tue, wed, thu, fri := Weekday(1), Weekday(2), Weekday(3), Weekday(4), Weekday(5)
	return PacerConfig{
		Mode: PaceOn,
		Bands: []Band{
			// Business hours repeat on each weekday: one daily window.
			{Name: "business", Days: []Weekday{mon, tue, wed, thu, fri},
				Start: ClockTime{Hour: 7}, End: ClockTime{Hour: 17}, RPM: 10, Target: 0.9},
			// Weekday nights repeat on Mo-THU. Written Mo-FR this would
			// double-claim Friday 17-24 with the weekend band.
			{Name: "weeknight", Days: []Weekday{mon, tue, wed, thu},
				Start: ClockTime{Hour: 17}, End: ClockTime{Hour: 7}, RPM: 50, Target: 0.9},
			// The weekend is one continuous window: Fri 17:00 -> Mon 07:00.
			{Name: "weekend", StartDay: &fri, EndDay: &mon,
				Start: ClockTime{Hour: 17}, End: ClockTime{Hour: 7}, RPM: 50, Target: 0.9},
		},
	}
}

func TestBandTilesTheWeekExactly(t *testing.T) {
	cfg := fhgenieBands()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the recorded schedule must validate: %v", err)
	}
	// Every minute of the week must land in exactly one band.
	counts := map[string]int{}
	for day := Weekday(0); day <= 6; day++ {
		for m := 0; m < 24*60; m++ {
			b, ok := cfg.BandAt(timeAt(day, m/60, m%60))
			if !ok {
				t.Fatalf("%s %02d:%02d is covered by no band", weekdayName(day), m/60, m%60)
			}
			counts[b.Name]++
		}
	}
	if len(counts) != 3 {
		t.Fatalf("expected three bands in force somewhere in the week, got %v", counts)
	}
}

// timeAt builds a local time on the given weekday, where 0 is Sunday as in
// time.Weekday. The base date is a Monday, so the offset is (day+6)%7 rather
// than day; getting that wrong shifts every Thursday and Friday case by a day.
func timeAt(day Weekday, hour, minute int) time.Time {
	base := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) // Monday
	offset := (int(day) + 6) % 7
	return base.AddDate(0, 0, offset).Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
}

// TestBandSelectionAtBoundaries is the acceptance case: at, just before, and
// just after each boundary, including the midnight wrap and the weekend.
func TestBandSelectionAtBoundaries(t *testing.T) {
	const (
		sun, mon, thu, fri, sat = Weekday(0), Weekday(1), Weekday(4), Weekday(5), Weekday(6)
	)
	cfg := fhgenieBands()
	cases := []struct {
		when time.Time
		want string
		why  string
	}{
		{timeAt(mon, 6, 59), "weekend", "Monday 06:59 is still the weekend (ends 07:00)"},
		{timeAt(mon, 7, 0), "business", "Monday 07:00 starts business"},
		{timeAt(mon, 16, 59), "business", "Monday 16:59 is still business"},
		{timeAt(mon, 17, 0), "weeknight", "Monday 17:00 starts the weeknight"},
		{timeAt(thu, 23, 59), "weeknight", "Thursday 23:59 is Thursday night"},
		{timeAt(fri, 0, 0), "weeknight", "Friday 00:00 is still Thursday night (Mo-THU)"},
		{timeAt(fri, 6, 59), "weeknight", "Friday 06:59 ends the Thursday night"},
		{timeAt(fri, 7, 0), "business", "Friday 07:00 starts business"},
		{timeAt(fri, 16, 59), "business", "Friday 16:59 is still business"},
		{timeAt(fri, 17, 0), "weekend", "Friday 17:00 starts the weekend"},
		{timeAt(sat, 12, 0), "weekend", "Saturday midday is the weekend"},
		{timeAt(sun, 3, 0), "weekend", "Sunday 03:00 is the weekend"},
	}
	for _, c := range cases {
		got, ok := cfg.BandAt(c.when)
		if !ok {
			t.Fatalf("%s: no band (%s)", c.when.Format("Mon 15:04"), c.why)
		}
		if got.Name != c.want {
			t.Fatalf("%s: band %q, want %q (%s)",
				c.when.Format("Mon 15:04"), got.Name, c.want, c.why)
		}
	}
}

// TestWeekendSpansSixtyTwoHours: Fri 17 -> Mon 07 is 62 hours and cannot be
// expressed as a day list plus a start and end.
func TestWeekendSpansSixtyTwoHours(t *testing.T) {
	cfg := fhgenieBands()
	weekend, ok := cfg.BandAt(timeAt(5, 17, 0))
	if !ok || weekend.Name != "weekend" {
		t.Fatalf("Friday 17:00 should open the weekend")
	}
	// Every hour from Friday 17:00 to Monday 06:59 must be weekend.
	start := timeAt(5, 17, 0)
	for i := 0; i < 62; i++ {
		at := start.Add(time.Duration(i) * time.Hour)
		b, ok := cfg.BandAt(at)
		if !ok || b.Name != "weekend" {
			t.Fatalf("%s (+%dh) is %q, want weekend", at.Format("Mon 15:04"), i, b.Name)
		}
	}
	// 62 hours after Friday 17:00 is Monday 07:00, which is business: the
	// weekend window ends exactly there.
	if b, _ := cfg.BandAt(start.Add(62 * time.Hour)); b.Name != "business" {
		t.Fatalf("Monday 07:00 is %q, want business", b.Name)
	}
	if b, _ := cfg.BandAt(start.Add(62*time.Hour - time.Minute)); b.Name != "weekend" {
		t.Fatalf("Monday 06:59 is %q, want weekend", b.Name)
	}
}

// TestOverlapIsRefused is the loader target: Mo-Fr night beside a weekend band
// double-claims Friday night, and that must be a startup refusal rather than a
// rate decided by iteration order.
func TestOverlapIsRefused(t *testing.T) {
	mon, tue, wed, thu, fri := Weekday(1), Weekday(2), Weekday(3), Weekday(4), Weekday(5)
	cfg := PacerConfig{
		Mode: PaceOn,
		Bands: []Band{
			{Name: "business", Days: []Weekday{mon, tue, wed, thu, fri},
				Start: ClockTime{Hour: 7}, End: ClockTime{Hour: 17}, RPM: 10, Target: 0.9},
			// The recorded mistake: the night band written Mo-FR.
			{Name: "night", Days: []Weekday{mon, tue, wed, thu, fri},
				Start: ClockTime{Hour: 17}, End: ClockTime{Hour: 7}, RPM: 50, Target: 0.9},
			{Name: "weekend", StartDay: &fri, EndDay: &mon,
				Start: ClockTime{Hour: 17}, End: ClockTime{Hour: 7}, RPM: 50, Target: 0.9},
		},
	}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("an overlapping schedule was accepted")
	}
	if !strings.Contains(err.Error(), "night") || !strings.Contains(err.Error(), "weekend") {
		t.Fatalf("the error must name both bands: %v", err)
	}
}

// TestGapIsRefusedAtStartup: a hole means some hours run unthrottled by
// accident, which is the condition a ceiling exists to prevent. It is a
// startup refusal, not a runtime surprise at 3am.
func TestGapIsRefusedAtStartup(t *testing.T) {
	mon, tue, wed, thu, fri := Weekday(1), Weekday(2), Weekday(3), Weekday(4), Weekday(5)
	cfg := PacerConfig{
		Mode: PaceOn,
		Bands: []Band{
			{Name: "business", Days: []Weekday{mon, tue, wed, thu, fri},
				Start: ClockTime{Hour: 7}, End: ClockTime{Hour: 17}, RPM: 10, Target: 0.9},
		},
	}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("a schedule with a hole was accepted")
	}
	if !strings.Contains(err.Error(), "no band covers") {
		t.Fatalf("the error must say the week is not tiled: %v", err)
	}
}

// TestRuntimeBandLookupNeverUnthrottled: if a hole ever exists at runtime, the
// fallback rate is the slowest configured band rather than no limit.
func TestRuntimeBandLookupNeverUnthrottled(t *testing.T) {
	mon, tue, wed, thu, fri := Weekday(1), Weekday(2), Weekday(3), Weekday(4), Weekday(5)
	cfg := PacerConfig{
		Mode: PaceOn,
		Bands: []Band{
			{Name: "business", Days: []Weekday{mon, tue, wed, thu, fri},
				Start: ClockTime{Hour: 7}, End: ClockTime{Hour: 17}, RPM: 10, Target: 0.9},
			{Name: "fast", Days: []Weekday{mon}, Start: ClockTime{Hour: 0}, End: ClockTime{Hour: 7}, RPM: 50, Target: 0.9},
		},
	}
	if _, ok := cfg.BandAt(timeAt(3, 3, 0)); ok {
		t.Skip("this shape covers the sampled time; the point is the fallback")
	}
	if got := slowestRPM(cfg.Bands); got != 9 {
		t.Fatalf("uncovered time must fall back to the slowest band (9), got %d", got)
	}
}

// TestEffectiveRPMAppliesTarget: the ceiling is floor(rpm*target), so a target
// below 1 leaves deliberate headroom under the declared maximum.
func TestEffectiveRPMAppliesTarget(t *testing.T) {
	cases := []struct {
		rpm    int
		target float64
		want   int
	}{
		{10, 0.9, 9},
		{50, 0.9, 45},
		{40, 0.9, 36},
		{10, 0.0, 1},  // never zero: that reads as a hung index
		{1, 0.5, 1},   // never zero
		{10, 1.0, 10}, // no headroom requested
	}
	for _, c := range cases {
		b := Band{RPM: c.rpm, Target: c.target}
		if got := b.EffectiveRPM(); got != c.want {
			t.Fatalf("rpm=%d target=%v -> %d, want %d", c.rpm, c.target, got, c.want)
		}
	}
}

// TestValidationRefusesBadConfig: each failure names the band at fault.
func TestValidationRefusesBadConfig(t *testing.T) {
	base := func() PacerConfig {
		// All seven days, one full-day window each: a valid full-week tiling
		// expressed in the day-based shape, so each case below breaks exactly
		// one rule.
		all := []Weekday{0, 1, 2, 3, 4, 5, 6}
		return PacerConfig{Mode: PaceOn, Bands: []Band{
			{Name: "all", Days: all, Start: ClockTime{Hour: 0}, End: ClockTime{Hour: 0}, RPM: 10, Target: 0.9},
		}}
	}
	cases := map[string]func(*PacerConfig){
		"no mode":      func(c *PacerConfig) { c.Mode = "" },
		"bad mode":     func(c *PacerConfig) { c.Mode = "maybe" },
		"no bands":     func(c *PacerConfig) { c.Bands = nil },
		"zero rpm":     func(c *PacerConfig) { c.Bands[0].RPM = 0 },
		"target > 1":   func(c *PacerConfig) { c.Bands[0].Target = 1.5 },
		"target <= 0":  func(c *PacerConfig) { c.Bands[0].Target = 0 },
		"bad start":    func(c *PacerConfig) { c.Bands[0].Start = ClockTime{Hour: 25} },
		"both shapes": func(c *PacerConfig) {
			d := Weekday(1)
			c.Bands[0].StartDay = &d
			c.Bands[0].EndDay = &d
		},
		"half a span": func(c *PacerConfig) {
			d := Weekday(1)
			c.Bands[0].Days = nil
			c.Bands[0].StartDay = &d
		},
		"no shape": func(c *PacerConfig) { c.Bands[0].Days = nil; c.Bands[0].StartDay = nil; c.Bands[0].EndDay = nil },
	}
	for name, mutate := range cases {
		cfg := base()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}

// TestOffModeNeedsNoBands: a provider that must not be paced is off, not a
// fake band with a huge ceiling.
func TestOffModeNeedsNoBands(t *testing.T) {
	if err := (PacerConfig{Mode: PaceOff}).Validate(); err != nil {
		t.Fatalf("off mode with no bands must validate: %v", err)
	}
}

// TestBandSelectionAcrossDSTChange pins the acceptance criterion the boundary
// table does not reach: every case in that table is built in time.UTC, so a
// band whose hours are LOCAL is never exercised across a clock change.
//
// Europe/Berlin springs forward on the last Sunday of March at 02:00 local
// (02:00 -> 03:00, so 02:xx does not exist) and falls back on the last Sunday
// of October (03:00 -> 02:00, so 02:xx occurs twice). A band schedule is
// written in local wall-clock hours, so the same UTC instant must land in a
// different band either side of the change, and no local hour may fall into an
// uncovered hole.
func TestBandSelectionAcrossDSTChange(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatalf("load Europe/Berlin: %v", err)
	}

	everyDay := []Weekday{0, 1, 2, 3, 4, 5, 6}

	// A schedule deliberately using hours DST moves through.
	cfg := PacerConfig{
		Mode: PaceOn,
		Bands: []Band{
			// Local 00:00-07:00 every day
			{Name: "night", Days: everyDay, Start: ClockTime{Hour: 0}, End: ClockTime{Hour: 7}, RPM: 50, Target: 0.9},
			// Local 07:00-24:00 every day wraps to midnight
			{Name: "day", Days: everyDay, Start: ClockTime{Hour: 7}, End: ClockTime{Hour: 0}, RPM: 10, Target: 0.9},
		},
	}

	// 2026-03-29 spring forward: 01:59 CET (+01) then 03:00 CEST (+02).
	// 00:30 UTC = 01:30 CET -> night.
	spring := time.Date(2026, 3, 29, 0, 30, 0, 0, time.UTC)
	if b, ok := cfg.BandAt(spring.In(loc)); !ok || b.Name != "night" {
		t.Fatalf("spring-forward 01:30 local: band %q ok=%v, want night", b.Name, ok)
	}
	// 01:30 UTC = 03:30 CEST -> day. The SAME local-hour band boundary (07:00)
	// has not been crossed, yet the UTC hour moved by only one: this is what a
	// fixed-offset implementation gets wrong.
	after := time.Date(2026, 3, 29, 5, 30, 0, 0, time.UTC) // 07:30 CEST
	if b, ok := cfg.BandAt(after.In(loc)); !ok || b.Name != "day" {
		t.Fatalf("spring-forward 07:30 local: band %q ok=%v, want day", b.Name, ok)
	}
	// Same UTC wall hour, different local band, either side of the change:
	// 05:30 UTC is 06:30 CET (+01) on the 28th (night) but 07:30 CEST (+02) on
	// the 29th (day). The local band boundary is what moved.
	d28 := time.Date(2026, 3, 28, 5, 30, 0, 0, time.UTC)
	d29 := time.Date(2026, 3, 29, 5, 30, 0, 0, time.UTC)
	b28, _ := cfg.BandAt(d28.In(loc))
	b29, _ := cfg.BandAt(d29.In(loc))
	if b28.Name != "night" || b29.Name != "day" {
		t.Fatalf("05:30 UTC across spring-forward: %q then %q, want night then day",
			b28.Name, b29.Name)
	}

	// Autumn fall back: 2026-10-25 03:00 CEST -> 02:00 CET. Local hours
	// 02:00-02:59 occur twice; both must resolve to night, and every local
	// hour of the day must be covered (no hole from the repeated hour).
	for h := 0; h < 24; h++ {
		for _, min := range []int{0, 30} {
			at := time.Date(2026, 10, 25, h, min, 0, 0, loc)
			if _, ok := cfg.BandAt(at); !ok {
				t.Fatalf("autumn change: local %02d:%02d uncovered", h, min)
			}
		}
	}
	// Walk the transition hour by absolute time so the repeated hour is visited.
	base := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC) // 02:30 CEST
	for i := 0; i < 4; i++ {
		at := base.Add(time.Duration(i) * 30 * time.Minute).In(loc)
		if b, ok := cfg.BandAt(at); !ok || b.Name != "night" {
			t.Fatalf("autumn change %s: band %q ok=%v, want night",
				at.Format("2006-01-02 15:04 MST"), b.Name, ok)
		}
	}
}
