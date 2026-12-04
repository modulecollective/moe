package dash

import (
	"testing"
	"time"
)

// Clock reads in the box's local zone. Swap time.Local, not TZ: the
// process has already cached its zone.
func TestClockIsLocal(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("TEST", 2*3600)
	t.Cleanup(func() { time.Local = saved })
	now := time.Date(2026, 11, 26, 12, 7, 0, 0, time.UTC)
	if got := Clock(now); got != "Thu 26 Nov 14:07" {
		t.Fatalf("Clock = %q, want the local wall clock", got)
	}
}
