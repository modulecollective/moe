package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// A reason the ride declines for must be a hold the walk reports, or the
// declined entry is picked every tick and nothing else on the docket
// rides. These drive the decline itself, then walk again.

// A CI repair that stopped at quota journals a deferral through record;
// the walk and the repair's own re-ask hold it until the retry time, and
// as the head it stops the docket: another project's entry waits.
func TestQuotaDeferredRepairHoldsTheDocket(t *testing.T) {
	root, p := pushedRepairFixture(t)
	seedGitHubProject(t, root, "beta")
	if _, err := run.New(root, "beta", run.Options{ID: "c", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# c\n"}}); err != nil {
		t.Fatal(err)
	}
	docketRuns(t, root, "moe/fix-ci", "beta/c")
	prs := []ownedPRChecks{p}

	if w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/fix-ci\nbeta/c\n"), prs); w.Picked() == nil || w.Picked().Entry.Key() != "moe/fix-ci" {
		t.Fatalf("before the deferral the repair is not the pick: %+v", w.Items)
	}
	q := &docketQuota{root: root}
	d := quotaDeferral{target: run.QuotaTarget{Project: "moe", Run: "fix-ci", Stage: "code", Backend: "claude", Reason: "spent"}, retryAt: time.Now().Add(time.Hour)}
	if err := q.record(d, io.Discard); err != nil {
		t.Fatal(err)
	}

	sc := mustBoardScan(t, root)
	w := walkDocket(sc, parseEntries(t, "moe/fix-ci\nbeta/c\n"), prs)
	if w.Picked() != nil || w.Items[0].State != docketHeld || w.Items[1].State != docketQueued {
		t.Fatalf("a deferred repair at the head should stop the docket: %+v", w.Items)
	}
	if !strings.Contains(w.Items[0].Reason, "deferred for quota until") {
		t.Fatalf("repair reason %q", w.Items[0].Reason)
	}
	if hold := ciRepairEligibility(sc, p, "").hold; !strings.Contains(hold, "deferred for quota until") {
		t.Fatalf("the repair's re-ask does not hold it: %q", hold)
	}
}

// The deferral commit carries its trailer and nothing the root index
// holds; the staged change stays staged.
func TestQuotaDeferralCommitsNothingStaged(t *testing.T) {
	root := walkBoard(t)
	if err := os.WriteFile(filepath.Join(root, "stray.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "stray.txt")
	q := &docketQuota{root: root}
	d := quotaDeferral{target: run.QuotaTarget{Project: "moe", Run: "a", Stage: "design", Backend: "claude", Reason: "spent"}, retryAt: time.Now().Add(time.Hour)}
	if err := q.record(d, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Output(t, root, "show", "--name-only", "--format=", "HEAD"); got != "" {
		t.Fatalf("the deferral committed %q", got)
	}
	if subj := gittest.Output(t, root, "log", "-1", "--format=%s"); !strings.HasPrefix(subj, "Defer moe/a design for quota") {
		t.Fatalf("HEAD is not the deferral: %q", subj)
	}
	if got := gittest.Output(t, root, "diff", "--cached", "--name-only"); got != "stray.txt" {
		t.Fatalf("staged after the deferral: %q", got)
	}
	if r, ok := mustBoardScan(t, root).idx.QuotaRetries["moe/a"]; !ok || !r.NotBefore.After(time.Now()) {
		t.Fatalf("the deferral does not read back: %+v %v", r, ok)
	}
}

// An idea with a live run of the same slug base beside it is declined by
// the promote; the walk holds it, and another entry is the pick.
func TestIdeaWithALiveRunBesideItIsHeld(t *testing.T) {
	root := walkBoard(t)
	seedIdea(t, root, "beta", "spark")
	if _, err := run.New(root, "beta", run.Options{ID: "spark-2026-12-01", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# spark\n"}}); err != nil {
		t.Fatal(err)
	}
	docketRuns(t, root, "beta/spark", "moe/a")
	if _, code := promoteDocketIdea(root, parseEntries(t, "beta/spark\n")[0], io.Discard, io.Discard); code != 0 {
		t.Fatalf("decline exit %d", code)
	}
	if md := mustLoad(t, root, "beta", "spark"); md.Status != run.StatusInProgress {
		t.Fatalf("the declined idea is %s", md.Status)
	}
	w := walkDocket(mustBoardScan(t, root), parseEntries(t, "beta/spark\nmoe/a\n"), nil)
	if w.Picked() != nil || w.Items[0].State != docketHeld || w.Items[1].State != docketQueued {
		t.Fatalf("a declined idea at the head should stop the docket: %+v", w.Items)
	}
	if !strings.Contains(w.Items[0].Reason, "has a live run beside the idea") {
		t.Fatalf("idea reason %q", w.Items[0].Reason)
	}
}

// A pushed entry waits its turn like any other: below an open entry of its
// project, the open entry is the head and is held on the PR, so the docket
// stops and says why, and the operator moves the pushed entry up. As the
// head, a red PR is the repair pick; a green one awaits merge.
func TestPushedEntryWaitsItsTurn(t *testing.T) {
	root, p := pushedRepairFixture(t)
	if _, err := run.New(root, "moe", run.Options{ID: "a", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# a\n"}}); err != nil {
		t.Fatal(err)
	}
	green := p
	green.Checks = []prCheck{{Name: "CI / test", Verdict: "SUCCESS"}}
	for _, tc := range []struct {
		name, docket string
		prs          []ownedPRChecks
		pick         string
		reasonA      string
		reasonFix    string
	}{
		{"below its project's open run, the head is stuck on the PR", "moe/a\nmoe/fix-ci\n", []ownedPRChecks{p},
			"", "moe/fix-ci's PR", "waits behind moe/a"},
		{"moved up, a red PR is the repair pick", "moe/fix-ci\nmoe/a\n", []ownedPRChecks{p},
			"moe/fix-ci", "", "waits behind moe/fix-ci"},
		{"moved up, a green PR awaits merge and holds the docket", "moe/fix-ci\nmoe/a\n", []ownedPRChecks{green},
			"", "awaits merge of " + repairURL, "waits behind moe/fix-ci"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := walkDocket(mustBoardScan(t, root), parseEntries(t, tc.docket), tc.prs)
			got := ""
			if w.Picked() != nil {
				got = w.Picked().Entry.Key()
			}
			if got != tc.pick || !strings.Contains(w.Items[0].Reason, tc.reasonA) || !strings.Contains(w.Items[1].Reason, tc.reasonFix) {
				t.Fatalf("pick %q: %+v", got, w.Items)
			}
		})
	}
}
