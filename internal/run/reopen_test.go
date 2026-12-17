package run

import (
	"slices"
	"testing"
)

// A run's reopen successors are its direct same-project children, sorted;
// the revision moves when one is added and ignores other runs' reopens.
func TestReopenSuccessorsAndRevision(t *testing.T) {
	idx := &JournalIndex{ReopenedFrom: map[string]string{
		"moe/fix-it-2026-12-16-2": "fix-it",
		"moe/fix-it-2026-12-16":   "fix-it",
		"web/fix-it-2026-12-16":   "fix-it",            // another project's fix-it
		"moe/fix-it-2026-12-17":   "fix-it-2026-12-16", // a grandchild
		"moe/other-2026-12-16":    "other",             // another run
	}}
	if got, want := ReopenSuccessors(idx, "moe", "fix-it"), []string{"moe/fix-it-2026-12-16", "moe/fix-it-2026-12-16-2"}; !slices.Equal(got, want) {
		t.Fatalf("successors = %v, want %v", got, want)
	}
	if got := ReopenSuccessors(nil, "moe", "fix-it"); got != nil {
		t.Fatalf("nil index = %v", got)
	}
	none := ReopenRevision(&JournalIndex{}, "moe", "fix-it")
	before := ReopenRevision(idx, "moe", "fix-it")
	if before == none {
		t.Fatal("revision ignores successors")
	}
	idx.ReopenedFrom["moe/other-2026-12-17"] = "other"
	if ReopenRevision(idx, "moe", "fix-it") != before {
		t.Fatal("another run's reopen moved the revision")
	}
	idx.ReopenedFrom["moe/fix-it-2026-12-16-3"] = "fix-it"
	if ReopenRevision(idx, "moe", "fix-it") == before {
		t.Fatal("a new successor did not move the revision")
	}
}
