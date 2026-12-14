package adapter

import (
	"testing"
	"time"
)

// TestPacerLocationIsDSTAware pins the seam the band table cannot reach.
//
// BandAt is location-agnostic: it reads whatever wall clock its caller hands
// it. The DST behaviour therefore lives entirely in how the Pacer RESOLVES its
// zone. A fixed offset (+01:00) reproduces every winter band and shifts every
// summer band by an hour, which no boundary test written in UTC would catch.
func TestPacerLocationIsDSTAware(t *testing.T) {
	p, err := NewPacer(fhgenieBands(), "Europe/Berlin")
	if err != nil {
		t.Fatalf("NewPacer: %v", err)
	}
	loc := p.Location()

	winter := time.Date(2026, 1, 15, 12, 0, 0, 0, loc)
	summer := time.Date(2026, 7, 15, 12, 0, 0, 0, loc)
	_, wOff := winter.Zone()
	_, sOff := summer.Zone()
	if wOff == sOff {
		t.Fatalf("Europe/Berlin offset is %ds in both January and July: the zone "+
			"resolved to a fixed offset, so every band shifts by an hour at DST", wOff)
	}
	if wOff != 3600 || sOff != 7200 {
		t.Fatalf("unexpected Berlin offsets: winter=%ds summer=%ds, want 3600/7200", wOff, sOff)
	}
}

// TestPacerRefusesAnUnknownZone is the fail-closed half: a typo must be a
// startup error naming the zone, never a silent UTC fallback.
func TestPacerRefusesAnUnknownZone(t *testing.T) {
	if _, err := NewPacer(fhgenieBands(), "Europe/Berln"); err == nil {
		t.Fatal("a misspelled zone was accepted; bands would silently run on UTC")
	}
}
