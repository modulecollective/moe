package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/stylesheet"
)

// A reason the ride declines for must be a hold the walk reports, or the
// declined entry is picked every tick and nothing else on the docket
// rides. These drive the decline itself, then walk again.

// A CI repair that stopped at quota journals a deferral through record;
// the walk and the repair's own re-ask hold it until the retry time, and
// as the head it stops the docket: another project's entry waits.
func TestQuotaDeferredRepairHoldsTheDocket(t *testing.T) {
	root, p := pushedRepairFixture(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc.build {agent:claude;}", "select Claude for repair build")
	seedGitHubProject(t, root, "beta")
	if _, err := run.New(root, "beta", run.Options{ID: "c", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# c\n"}}); err != nil {
		t.Fatal(err)
	}
	docketRuns(t, root, "moe/fix-ci", "beta/c")
	prs := []ownedPRChecks{p}

	if w := walkDocket(mustBoardScan(t, root), parseEntries(t, "- moe/fix-ci\n- beta/c\n"), prs); w.Picked() == nil || w.Picked().Entry.Key() != "moe/fix-ci" {
		t.Fatalf("before the deferral the repair is not the pick: %+v", w.Items)
	}
	q := &docketQuota{root: root}
	d := quotaDeferral{target: run.QuotaTarget{Project: "moe", Run: "fix-ci", Stage: "build", Backend: "claude", Reason: "spent"}, retryAt: time.Now().Add(time.Hour)}
	if err := q.record(d, io.Discard); err != nil {
		t.Fatal(err)
	}

	sc := mustBoardScan(t, root)
	w := walkDocket(sc, parseEntries(t, "- moe/fix-ci\n- beta/c\n"), prs)
	if w.Picked() != nil || w.Items[0].State != docketWaiting || w.Items[0].Wait != waitQuota || w.Items[1].State != docketQueued {
		t.Fatalf("a deferred repair at the head should stop the docket: %+v", w.Items)
	}
	if !strings.Contains(w.Items[0].Reason, "deferred for quota until") {
		t.Fatalf("repair reason %q", w.Items[0].Reason)
	}
	if hold := ciRepairEligibility(sc, p, "").hold; !strings.Contains(hold, "deferred for quota until") {
		t.Fatalf("the repair's re-ask does not hold it: %q", hold)
	}
	reserved, err := session.Open(root, "moe", "fix-ci", "build")
	if err != nil {
		t.Fatal(err)
	}
	before := gittest.Output(t, root, "rev-parse", "HEAD")
	if _, err := claimCIRepair(root, p, reserved); err == nil || !strings.Contains(err.Error(), "deferred for quota until") {
		t.Fatalf("locked claim with matching selection: %v", err)
	}
	if head := gittest.Output(t, root, "rev-parse", "HEAD"); head != before {
		t.Fatal("pre-claim quota hold changed the journal")
	}
	// A walk has no reservation to exclude. Drop this one for the walk,
	// then reserve again for the claim under the new selection.
	if err := session.Abandon(reserved); err != nil {
		t.Fatal(err)
	}
	if _, err := overrides.SetAgent(root, "codex", nil); err != nil {
		t.Fatal(err)
	}
	w = walkDocket(mustBoardScan(t, root), parseEntries(t, "- moe/fix-ci\n- beta/c\n"), prs)
	if pick := w.Picked(); pick == nil || pick.Entry.Key() != "moe/fix-ci" || !pick.Repair || w.Items[1].State != docketQueued {
		t.Fatalf("repair did not clear after the override: %+v", w.Items)
	}
	reserved, err = session.Open(root, "moe", "fix-ci", "build")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Abandon(reserved); err != nil {
			t.Error(err)
		}
	})
	if claim, err := claimCIRepair(root, p, reserved); err != nil || claim.id == "" {
		t.Fatalf("locked claim after the override: %+v %v", claim, err)
	}
	t.Log("Matching build retry blocked the locked claim. Codex made the repair the pick and the locked claim committed.")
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

// An open idea from before ideas became runs is no longer a state moe
// supports: at the head it leaves the docket, and the entry below it
// becomes the head.
func TestOpenIdeaLeavesTheDocket(t *testing.T) {
	root := walkBoard(t)
	seedIdea(t, root, "beta", "spark")
	w := walkDocket(mustBoardScan(t, root), parseEntries(t, "- beta/spark\n- moe/a\n"), nil)
	if it := w.Items[0]; it.State != docketLeaving || it.Reason != "its idea is in_progress" {
		t.Fatalf("an open idea at the head should leave: %+v", it)
	}
	if p := w.Picked(); p == nil || p.Entry.Key() != "moe/a" {
		t.Fatalf("the entry below the idea should be the head: %+v", w.Items)
	}
}

// A pushed entry waits its turn like any other: below an open entry of its
// project, the open entry is the head and is held on the PR, so the docket
// stops and says why, and the operator moves the pushed entry up. As the
// head, a red PR is the repair pick; a green one stops the docket on its
// merge (here held: the fixture records no PR head, so it never merges).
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
		{"below its project's open run, the head is stuck on the PR", "- moe/a\n- moe/fix-ci\n", []ownedPRChecks{p},
			"", "moe/fix-ci's PR", "waits behind moe/a"},
		{"moved up, a red PR is the repair pick", "- moe/fix-ci\n- moe/a\n", []ownedPRChecks{p},
			"moe/fix-ci", "", "waits behind moe/fix-ci"},
		{"moved up, a green PR awaits merge and holds the docket", "- moe/fix-ci\n- moe/a\n", []ownedPRChecks{green},
			"", repairURL + " is not merged: MoE recorded no head", "waits behind moe/fix-ci"},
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
