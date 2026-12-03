package cli

import "testing"

// A slug derived from a base is the base or the base with the harness's
// dated suffixes — one per collision, so a dated idea promoted on a
// collision carries two. A different word after the base is a different
// proposal.
func TestSlugBaseMatches(t *testing.T) {
	for slug, want := range map[string]bool{
		"fix-ci":                           true,
		"fix-ci-2026-12-03":                true,
		"fix-ci-2026-12-03-2":              true,
		"fix-ci-2026-12-03-2026-12-03":     true,
		"fix-ci-2026-12-03-3-2026-12-04-2": true,
		"fix-ci-red-main":                  false,
		"fix-ci-2026-12-03-red":            false,
		"fix-cid":                          false,
	} {
		if got := slugBaseMatches([]string{slug}, "fix-ci"); got != want {
			t.Errorf("slugBaseMatches(%q, fix-ci) = %v, want %v", slug, got, want)
		}
	}
}
