package cli

import "testing"

// TestWithRideModeRestores: a prompt loop that dispatches two cascades
// in one session must not leak the first answer's consent into the
// second. The restore is what makes process-scoped state safe here.
func TestWithRideModeRestores(t *testing.T) {
	if currentRideMode != rideNone {
		t.Fatalf("mode = %v at rest, want none", currentRideMode)
	}
	func() {
		defer withRideMode(rideDynamic)()
		if currentRideMode != rideDynamic {
			t.Fatalf("mode = %v inside, want dynamic", currentRideMode)
		}
		func() {
			defer withRideMode(rideNone)()
			if currentRideMode != rideNone {
				t.Fatalf("nested mode = %v, want none", currentRideMode)
			}
		}()
		if currentRideMode != rideDynamic {
			t.Fatalf("mode = %v after nested restore, want dynamic", currentRideMode)
		}
	}()
	if currentRideMode != rideNone {
		t.Fatalf("mode = %v after restore, want none", currentRideMode)
	}
}

// TestConsentTrailerValueTracksTheWalk: the flag the push stamp gates
// on. currentRideMode alone can't distinguish a `!` cascade (a machine
// walk consenting to nothing) from an operator's bare `moe push` —
// both read rideNone — so the active bit is what keeps the MoE-Consent
// trailer's "a machine shipped this" claim exact.
func TestConsentTrailerValueTracksTheWalk(t *testing.T) {
	value, active := consentTrailerValue()
	if active {
		t.Fatalf("a walk reads active at rest (value=%q)", value)
	}
	func() {
		defer withRideMode(rideNone)()
		value, active := consentTrailerValue()
		if !active || value != "none" {
			t.Errorf("inside a `!` walk: (%q, %v), want (\"none\", true)", value, active)
		}
	}()
	func() {
		defer withRideMode(rideDynamic)()
		value, active := consentTrailerValue()
		if !active || value != "dynamic" {
			t.Errorf("inside a dynamic sweep: (%q, %v), want (\"dynamic\", true)", value, active)
		}
	}()
	if _, active := consentTrailerValue(); active {
		t.Error("the active bit leaked past the restore")
	}
}
