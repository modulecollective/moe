package cli

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// Behaviour the pulse kept and the docket inherited, each pinned where the
// docket now reaches it.

const heldPRURL = "https://github.com/owner/repo/pull/75"

// While one of a project's runs has an open PR, the project's other docket
// entries, parked runs too, wait on it, and as the head it stops the
// docket: another project's entry below does not ride. The ride's re-ask
// gives the same answer. The PR merging releases them.
func TestOpenPRHoldsItsProjectsDocketEntries(t *testing.T) {
	root := walkBoard(t)
	stages := stubOpenSdlcStage(t, nil)
	if _, err := run.New(root, "beta", parkedRunOptions("spark", "# Spark\n")); err != nil {
		t.Fatal(err)
	}
	trailerstest.SeedRun(t, root, "beta", "dep-fix", sdlcWorkflow, run.StatusPushed)
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "push: beta/dep-fix\n\n"+
		trailers.Block{Run: "dep-fix", Project: "beta", Workflow: sdlcWorkflow, PR: heldPRURL}.String())
	want := "is held — beta/dep-fix's PR " + heldPRURL + " awaits merge"

	for _, body := range []string{"- beta/c\n- moe/a\n", "- beta/spark\n- moe/a\n"} {
		w := walkDocket(mustBoardScan(t, root), parseEntries(t, body), nil)
		if w.Picked() != nil || w.Items[0].State != docketHeld || w.Items[0].Reason != want || w.Items[1].State != docketQueued {
			t.Fatalf("%q: %+v", body, w.Items)
		}
	}
	docketRuns(t, root, "beta/c", "moe/a")
	var stderr bytes.Buffer
	if code := rideDocketEntry(root, "beta/c", io.Discard, &stderr); code != 0 || !strings.Contains(stderr.String(), "beta/c "+want) || len(*stages) != 0 {
		t.Fatalf("the ride's re-ask: exit %d, stages %v, %s", code, kickStages(*stages), &stderr)
	}

	setRunStatus(t, root, "beta", "dep-fix", run.StatusMerged)
	if w := walkDocket(mustBoardScan(t, root), parseEntries(t, "- beta/c\n- moe/a\n"), nil); w.Picked() == nil || w.Picked().Entry.Key() != "beta/c" {
		t.Fatalf("a merged PR still holds its project: %+v", w.Items)
	}
}

// moe docket ride's bookkeeping reconciles a pushed run whose PR merged,
// as the ride's own write.
func TestDocketRideReconcilesAFinishedPR(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	fakeGh(t, map[string]string{f.prURL: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`})
	t.Chdir(f.root)
	var stdout, stderr bytes.Buffer
	if code := docketRide(f.root, &stdout, &stderr); code != 0 {
		t.Fatalf("ride exit %d: %s", code, &stderr)
	}
	if md := f.reload(); md.Status != run.StatusMerged {
		t.Fatalf("status %s after the ride: %s", md.Status, &stderr)
	}
	body := lastCommitMessage(t, f.root)
	if !strings.Contains(body, "MoE-Merged: abc1234deadbeef") || !strings.Contains(body, "MoE-Consent: dynamic") {
		t.Fatalf("reconcile commit:\n%s", body)
	}
}

// The heartbeat offers the ride when a mechanical chore is due, even with
// an empty docket; a cooling chore is not offered, and once the chore's
// run is open the leg is quiet.
func TestHeartbeatOffersADueMechanicalChore(t *testing.T) {
	docketDecision := func(t *testing.T, root string) serve.HeartbeatDecision {
		t.Helper()
		got, _ := dueWithLog(t, newHeartbeatGate(root))
		if len(got) == 0 || got[0].Project != serve.DocketSubject {
			t.Fatalf("no docket decision: %+v", got)
		}
		return got[0]
	}

	t.Run("due, then quiet once its run is open", func(t *testing.T) {
		root := quietFixture(t)
		writeChoreDefinition(t, root, "moe", "readme-refresh")
		if d := docketDecision(t, root); !d.Ride || d.Reason != "a mechanical chore is due: moe/readme-refresh" {
			t.Fatalf("a due chore: %+v", d)
		}
		if _, err := openChoreInProcess(root, "moe", "readme-refresh", choreOpenNormal); err != nil {
			t.Fatal(err)
		}
		if d := docketDecision(t, root); d.Ride || strings.Contains(d.Reason, "chore") {
			t.Fatalf("a chore with an open run is still offered: %+v", d)
		}
	})

	t.Run("cooling", func(t *testing.T) {
		root := quietFixture(t)
		writeChoreJSON(t, root, "cool", `{"cadence":"1d","cooldown":"30d"}`)
		gittest.Run(t, root, "add", "-A")
		gittest.Run(t, root, "commit", "-m", "register chore moe/cool")
		trailerstest.CommitTrailer(t, root, "skip moe/cool", "MoE-Chore-Skipped: moe/cool", time.Now().Add(-48*time.Hour).UTC())
		if d := docketDecision(t, root); d.Ride {
			t.Fatalf("a cooling chore is offered: %+v", d)
		}
	})
}

// Every commit a docket ride makes carries MoE-Consent: the drop of a
// leaving entry, the advance of a stage the operator already passed, and
// a quota deferral. A parked run rides from design under its own slug,
// with no commit of its own.
func TestEveryDocketRideCommitCarriesConsent(t *testing.T) {
	root, stages, _ := kickFixture(t)
	seedGitHubProject(t, root, "beta")
	if _, err := run.New(root, "moe", parkedRunOptions("spark", "# Spark\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := run.New(root, "beta", run.Options{ID: "done", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# done\n"}}); err != nil {
		t.Fatal(err)
	}
	commitDesignTurn(t, root, "beta", "done", readyDesign, time.Now().Add(-time.Hour))

	// ride runs one tick and returns the subjects of the commits it made,
	// failing on any that lacks the ride's consent.
	ride := func(t *testing.T, docketBody string) []string {
		t.Helper()
		gittest.WriteAndCommit(t, root, docket.FileName, docketBody, "operator: docket")
		from := gittest.HeadSHA(t, root)
		var stderr bytes.Buffer
		if code := docketRide(root, io.Discard, &stderr); code != 0 {
			t.Fatalf("ride exit %d: %s", code, &stderr)
		}
		var subjects []string
		for sha := range strings.FieldsSeq(gittest.Output(t, root, "rev-list", from+"..HEAD")) {
			body := gittest.Output(t, root, "log", "-1", "--format=%B", sha)
			subject, _, _ := strings.Cut(body, "\n")
			subjects = append(subjects, subject)
			if !strings.Contains(body, "MoE-Consent: dynamic") {
				t.Errorf("ride commit without consent:\n%s", body)
			}
		}
		return subjects
	}

	if got := ride(t, "- moe/gone\n- moe/spark\n"); len(got) != 1 || got[0] != "Docket: drop moe/gone" {
		t.Fatalf("drop: %q", got)
	}
	if doc, _ := docket.Read(root); string(doc.Body) != "- moe/spark\n" {
		t.Fatalf("the parked run's entry changed: %q", doc.Body)
	}
	if s := strings.Join(kickStages(*stages), " "); !strings.Contains(s, "spark:design") {
		t.Fatalf("the parked run did not ride from design: %v", s)
	}
	if got := ride(t, "- beta/done\n"); len(got) != 1 || !strings.HasPrefix(got[0], "Advance design") {
		t.Fatalf("advance: %q", got)
	}
	if s := strings.Join(kickStages(*stages), " "); !strings.Contains(s, "done:build") || strings.Contains(s, "done:design") {
		t.Fatalf("the advanced run rode its design again: %v", s)
	}

	// The deferral is journalled from inside the ride, under its mode.
	defer withRideMode(rideDynamic)()
	if err := (&docketQuota{root: root}).record(quotaDeferral{
		target:  run.QuotaTarget{Project: "beta", Run: "done", Stage: "build", Backend: "claude", Reason: "spent"},
		retryAt: time.Now().Add(time.Hour),
	}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if body := lastCommitMessage(t, root); !strings.HasPrefix(body, "Defer beta/done build for quota") || !strings.Contains(body, "MoE-Consent: dynamic") {
		t.Fatalf("deferral commit:\n%s", body)
	}
}
