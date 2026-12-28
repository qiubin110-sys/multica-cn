package daemon

import (
	"testing"
	"time"
)

func TestDurationUntilNextLocalMidnight(t *testing.T) {
	loc := time.FixedZone("CST", 8*60*60)
	now := time.Date(2026, 12, 27, 23, 59, 50, 0, loc)
	if got, want := durationUntilNextLocalMidnight(now), 15*time.Second; got != want {
		t.Fatalf("duration from 23:59:50 = %v, want %v", got, want)
	}
	now = time.Date(2026, 12, 27, 0, 0, 2, 0, loc)
	if got, want := durationUntilNextLocalMidnight(now), 24*time.Hour+3*time.Second; got != want {
		t.Fatalf("duration from 00:00:02 = %v, want %v", got, want)
	}
}
