package run

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/trailers"
)

// freshJournalIndex is the index a new process would build: one full
// walk of HEAD, nothing memoized.
func freshJournalIndex(root string) (*JournalIndex, error) {
	commits, err := readCommits(root, "HEAD")
	if err != nil {
		return nil, err
	}
	return foldJournalIndex(commits)
}

// logWalks records every commit-log read (`git log --topo-order`) the
// memo makes, by its revision argument.
func logWalks(t *testing.T) *[]string {
	t.Helper()
	previous := git.Hook
	t.Cleanup(func() { git.Hook = previous })
	walks := new([]string)
	git.Hook = func(_ string, args []string, _ time.Duration, _ error) {
		if len(args) > 1 && args[0] == "log" && args[1] == "--topo-order" {
			*walks = append(*walks, args[len(args)-1])
		}
	}
	return walks
}

// commitShape strips the fold-only fields so lists compare on what the
// log records: SHA, time and trailers, in order.
func commitShape(commits []JournalCommit) []JournalCommit {
	out := make([]JournalCommit, len(commits))
	for i, c := range commits {
		out[i] = JournalCommit{SHA: c.SHA, When: c.When, Trailers: c.Trailers}
	}
	return out
}

// assertLogMatchesFreshWalk compares the memoized log and everything
// folded from it with a full walk of the current HEAD.
func assertLogMatchesFreshWalk(t *testing.T, root, step string) {
	t.Helper()
	got, err := JournalCommits(root)
	if err != nil {
		t.Fatalf("%s: JournalCommits: %v", step, err)
	}
	want, err := readCommits(root, "HEAD")
	if err != nil {
		t.Fatalf("%s: full walk: %v", step, err)
	}
	if !reflect.DeepEqual(commitShape(got), commitShape(want)) {
		t.Fatalf("%s: advanced log differs from a full walk:\n got %v\nwant %v", step, shas(got), shas(want))
	}
	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("%s: BuildJournalIndex: %v", step, err)
	}
	fresh, err := freshJournalIndex(root)
	if err != nil {
		t.Fatalf("%s: fresh index: %v", step, err)
	}
	if !reflect.DeepEqual(idx, fresh) {
		t.Errorf("%s: advanced index differs from a full rebuild", step)
	}
	for _, doc := range []string{"design", "build"} {
		for _, kind := range []string{trailers.KindTurn, trailers.KindAdvance} {
			sha, when, err := latestKindSHA(root, "x", "alpha", doc, kind)
			if err != nil {
				t.Fatalf("%s: latestKindSHA: %v", step, err)
			}
			wantSHA, wantWhen := "", time.Time{}
			for _, c := range want {
				if c.Has("MoE-Kind", kind) && c.Has("MoE-Project", "x") && c.Has("MoE-Run", "alpha") && c.Has("MoE-Document", doc) {
					wantSHA, wantWhen = c.SHA, c.When
					break
				}
			}
			if sha != wantSHA || !when.Equal(wantWhen) {
				t.Errorf("%s: latest %s/%s = %s, want %s", step, doc, kind, sha, wantSHA)
			}
		}
	}
}

func shas(commits []JournalCommit) []string {
	out := make([]string, len(commits))
	for i, c := range commits {
		out[i] = git.ShortSHA(c.SHA)
	}
	return out
}

func turn(doc string) string {
	return "Turn " + doc + "\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-Document: " + doc + "\nMoE-Kind: turn\n"
}

// TestCommitLogAdvanceMatchesFullWalk: after linear commits, a true merge
// and a fast-forward, the advanced log — and the index, latest-turn and
// latest-advance answers folded from it — equals a full walk, and each
// step read only its old..new range.
func TestCommitLogAdvanceMatchesFullWalk(t *testing.T) {
	root := newTestRoot(t)
	gittest.Commit(t, root, "Open run x/alpha\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-Kind: open\n")
	walks := logWalks(t)
	assertLogMatchesFreshWalk(t, root, "first use")

	steps := []struct {
		name string
		do   func()
	}{
		{"linear turn", func() { gittest.Commit(t, root, turn("design")) }},
		{"linear advance", func() {
			gittest.Commit(t, root, "Advance design\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-Document: design\nMoE-Kind: advance\n")
		}},
		{"operator note", func() {
			gittest.Commit(t, root, "Input\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-Input-Added: x/alpha#1\n")
		}},
		{"true merge", func() {
			base := strings.TrimSpace(gittest.Output(t, root, "rev-parse", "--abbrev-ref", "HEAD"))
			gittest.Run(t, root, "checkout", "-q", "-b", "side", "HEAD~1")
			gittest.Commit(t, root, turn("build"))
			gittest.Commit(t, root, "Chore touched\n\nMoE-Chore-Touched: x/tidy\n")
			gittest.Run(t, root, "checkout", "-q", base)
			gittest.Commit(t, root, turn("design"))
			gittest.Run(t, root, "merge", "-q", "--no-ff", "-m", "Merge side", "side")
		}},
		{"fast-forward", func() {
			base := strings.TrimSpace(gittest.Output(t, root, "rev-parse", "--abbrev-ref", "HEAD"))
			gittest.Run(t, root, "checkout", "-q", "-b", "session")
			gittest.Commit(t, root, turn("build"))
			gittest.Commit(t, root, "Docket\n\nMoE-Docket-Added: x/alpha\n")
			gittest.Run(t, root, "checkout", "-q", base)
			gittest.Run(t, root, "merge", "-q", "--ff-only", "session")
		}},
	}
	for _, s := range steps {
		old := gittest.HeadSHA(t, root)
		s.do()
		*walks = nil
		if _, err := BuildJournalIndex(root); err != nil {
			t.Fatal(err)
		}
		want := []string{old + ".." + gittest.HeadSHA(t, root)}
		if !slices.Equal(*walks, want) {
			t.Errorf("%s: log reads %v, want only the range %v", s.name, *walks, want)
		}
		assertLogMatchesFreshWalk(t, root, s.name)
	}
}

// TestCommitLogRebuildsOffNonDescendantHead: a reset to an older commit
// and a rewritten tip each take one full walk, and the result equals a
// fresh one.
func TestCommitLogRebuildsOffNonDescendantHead(t *testing.T) {
	root := newTestRoot(t)
	gittest.Commit(t, root, turn("design"))
	gittest.Commit(t, root, turn("build"))
	walks := logWalks(t)
	assertLogMatchesFreshWalk(t, root, "first use")

	gittest.Run(t, root, "reset", "-q", "--hard", "HEAD~1")
	*walks = nil
	if _, err := JournalCommits(root); err != nil {
		t.Fatal(err)
	}
	if want := []string{gittest.HeadSHA(t, root)}; !slices.Equal(*walks, want) {
		t.Errorf("reset: log reads %v, want one full walk %v", *walks, want)
	}
	assertLogMatchesFreshWalk(t, root, "reset")

	gittest.Run(t, root, "commit", "-q", "--allow-empty", "--amend", "-m", "Rewritten\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-Document: design\nMoE-Kind: advance\n")
	*walks = nil
	if _, err := JournalCommits(root); err != nil {
		t.Fatal(err)
	}
	if want := []string{gittest.HeadSHA(t, root)}; !slices.Equal(*walks, want) {
		t.Errorf("rewritten tip: log reads %v, want one full walk %v", *walks, want)
	}
	assertLogMatchesFreshWalk(t, root, "rewritten tip")
}

// TestJournalIndexMalformedTrailerOnlyFailsIndexedCommits: the index
// fails on a malformed trailer it would fold, as the grep-filtered walk
// did, and ignores one on a commit it never reads.
func TestJournalIndexMalformedTrailerOnlyFailsIndexedCommits(t *testing.T) {
	root := newTestRoot(t)
	gittest.Commit(t, root, "Unscoped\n\nMoE-CI-Repair: not json\n")
	if _, err := BuildJournalIndex(root); err != nil {
		t.Fatalf("a malformed trailer on an unindexed commit failed the index: %v", err)
	}
	gittest.Commit(t, root, "Scoped\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-CI-Repair: not json\n")
	if _, err := BuildJournalIndex(root); err == nil || !strings.Contains(err.Error(), "MoE-CI-Repair") {
		t.Fatalf("a malformed trailer on a run commit: err = %v, want the trailer error", err)
	}
	// The log itself still serves other readers.
	if _, _, err := LatestWorkTurnSHA(root, "x", "alpha", "design"); err != nil {
		t.Fatalf("LatestWorkTurnSHA beside a malformed trailer: %v", err)
	}
}

// TestWorkTurnDocsFromLog keeps WorkTurnDocs' scoping: newest first,
// turns only, this project's run only, and a turn naming no document or
// two is skipped.
func TestWorkTurnDocsFromLog(t *testing.T) {
	root := newTestRoot(t)
	gittest.Commit(t, root, turn("design"))
	gittest.Commit(t, root, "Other project\n\nMoE-Project: y\nMoE-Run: alpha\nMoE-Document: review\nMoE-Kind: turn\n")
	gittest.Commit(t, root, "Advance\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-Document: review\nMoE-Kind: advance\n")
	gittest.Commit(t, root, "Two docs\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-Document: a\nMoE-Document: b\nMoE-Kind: turn\n")
	gittest.Commit(t, root, "No doc\n\nMoE-Project: x\nMoE-Run: alpha\nMoE-Kind: turn\n")
	gittest.Commit(t, root, turn("build"))
	docs, err := WorkTurnDocs(root, "x", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"build", "design"}; !slices.Equal(docs, want) {
		t.Errorf("WorkTurnDocs = %v, want %v", docs, want)
	}
}
