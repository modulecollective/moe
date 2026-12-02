package cli

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/serve"
)

func holdHeartbeatSurvey(t *testing.T, root string) run.SurveyAdmission {
	t.Helper()
	t.Setenv("MOE_FORCE_AGENT", "")
	if err := project.EnsureRoot(root, ""); err != nil {
		t.Fatal(err)
	}
	backend, model, _, err := surveySelection(root, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	retry := run.QuotaRetry{
		Survey: true, Project: project.RootID, Token: "_cabinet/hold",
		NotBefore: time.Now().Add(time.Hour),
		Targets:   []run.QuotaTarget{{Backend: backend, Model: model, Reason: "spent"}},
	}
	if err := commitSurveyRetry(root, retry); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	state := surveyAdmissionState(root, now)
	if state.Error != "" || !state.NotBefore.After(now) {
		t.Fatalf("want a recorded future survey hold, got %+v", state)
	}
	prev := readStageQuota
	t.Cleanup(func() { readStageQuota = prev })
	readStageQuota = func(context.Context, string, string, []string) (agent.Quota, error) {
		t.Fatal("held tick probed quota")
		return agent.Quota{}, nil
	}
	return state
}

func assertSurveyHeld(t *testing.T, decisions []serve.HeartbeatDecision, projectID string) serve.HeartbeatDecision {
	t.Helper()
	d := decisionFor(t, decisions, projectID)
	if !d.Held || len(sweepIDs(decisions)) != 0 || d.PRChecks != "" {
		t.Fatalf("want a survey hold with no sweep or offered checks, got %+v", decisions)
	}
	return d
}

func TestHeartbeatReconcilesFinishedPRsUnderSurveyHold(t *testing.T) {
	for _, tc := range []struct {
		state, status, trailer string
	}{
		{"MERGED", run.StatusMerged, "MoE-Merged: abc1234deadbeef"},
		{"CLOSED", run.StatusClosed, "MoE-Closed: https://github.com/owner/repo/pull/7"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			f := newReconcileFixture(t, run.StatusPushed)
			t.Setenv("MOE_HOME", f.root)
			// A run shipped with --pr is owned even on the merge route.
			gittest.WriteAndCommit(t, f.root, "projects/tele/project.json",
				`{"id":"tele","ship":"merge","remote":"https://github.com/owner/repo.git","default_branch":"main"}`+"\n", "Set merge route")
			seedPushedRun(t, f.root, f.projectID, "still-open", openPRURL)
			f.addChore("deps", "go.mod")
			hold := holdHeartbeatSurvey(t, f.root)
			spy := fakeGh(t, map[string]string{
				f.prURL:   `{"state":"` + tc.state + `","url":"` + f.prURL + `","headRefOid":"head","mergeCommit":{"oid":"abc1234deadbeef"}}`,
				openPRURL: `{"state":"OPEN","url":"` + openPRURL + `","headRefOid":"head","statusCheckRollup":[{"__typename":"CheckRun","name":"CI","status":"QUEUED"}]}`,
			})
			spy.setPRFiles(t, f.prURL, prFileReply(1, "go.mod"))
			probeLockDuringGh(t, f.root)
			g := newHeartbeatGate(f.root)
			writes := 0
			g.SetJournalWriteGate(func(fn func() error) error {
				writes++
				return fn()
			})
			before := gittest.HeadSHA(t, f.root)

			decisions, log := dueWithLog(t, g)

			d := assertSurveyHeld(t, decisions, f.projectID)
			want := []serve.PRState{{Run: f.projectID + "/still-open", PR: openPRURL, CI: serve.PRCIPending}}
			if d.Reason != hold.Summary(time.Now()) || !slices.Equal(d.PRStates, want) {
				t.Fatalf("want held verdict with open sibling's CI state, got %+v", d)
			}
			if md := f.reload(); md.Status != tc.status {
				t.Fatalf("status = %s, want %s, log:\n%s", md.Status, tc.status, log)
			}
			if tc.state == "MERGED" {
				f.assertPRMerge("abc1234deadbeef", "deps")
			}
			lines := strings.Split(lastCommitMessage(t, f.root), "\n")
			if !slices.Contains(lines, tc.trailer) || !slices.Contains(lines, "MoE-Consent: dynamic") {
				t.Fatalf("missing terminal or consent trailer: %v", lines)
			}
			if parent := gittest.Output(t, f.root, "rev-parse", "HEAD^"); parent != before {
				t.Fatalf("want exactly one commit after %s, got parent %s", before, parent)
			}
			views := []string{"pr view unlocked", "pr view unlocked", "pr view unlocked"}
			if tc.state == "MERGED" {
				views = append(views, "pr view unlocked") // changed paths for the chore
			}
			if want := append(views, "api --method unlocked"); !slices.Equal(spy.LockProbes(), want) {
				t.Fatalf("want two board reads, then sync of only the terminal PR: got %v, want %v", spy.LockProbes(), want)
			}
			if got := spy.Lines(); len(got) != 1 || sandbox.Exists(f.root, f.projectID, f.runID) || writes == 0 {
				t.Fatalf("want one remote delete and gated local cleanup, got deletes=%v gated entries=%d", got, writes)
			}

			after := gittest.HeadSHA(t, f.root)
			assertSurveyHeld(t, g.Due(io.Discard), f.projectID)
			if gittest.HeadSHA(t, f.root) != after || len(spy.LockProbes()) != len(views)+2 {
				t.Fatal("next held tick did more than poll the open sibling")
			}
			if state := surveyAdmissionState(f.root, time.Now()); state != hold {
				t.Fatalf("survey hold changed from %+v to %+v", hold, state)
			}
			if len(g.pending)+len(g.tips)+len(g.surveyed)+len(g.prSeen)+len(g.prOffered) != 0 {
				t.Fatal("held tick updated survey cursors or CI acknowledgements")
			}
		})
	}
}

func TestHeartbeatRetriesFinishedPRAfterSyncSeesItReopened(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	t.Setenv("MOE_HOME", f.root)
	holdHeartbeatSurvey(t, f.root)
	// Board sees CLOSED on both ticks, but on the first sync the PR is OPEN.
	board := &fakeGitHub{state: "CLOSED", head: "head"}
	prev := runGH
	t.Cleanup(func() { runGH = prev })
	runGH = func(args ...string) ([]byte, error) { return board.handle(f.prURL, args...) }
	spy := fakeGh(t, map[string]string{f.prURL: `{"state":"OPEN"}`})
	calls := ghCallLog(t)
	g := newHeartbeatGate(f.root)
	before := gittest.HeadSHA(t, f.root)

	assertSurveyHeld(t, g.Due(io.Discard), f.projectID)
	if status := f.reload().Status; status != run.StatusPushed || gittest.HeadSHA(t, f.root) != before ||
		len(spy.Lines()) != 0 || !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("reopened PR did not preserve the pushed run and branch: status=%s deletes=%v", status, spy.Lines())
	}
	if board.views != 1 || len(calls()) != 1 {
		t.Fatalf("want poll and an open sync reread, got %d polls and %d sync calls", board.views, len(calls()))
	}

	writeFile(t, filepath.Join(spy.stateDir, urlKey(f.prURL)), `{"state":"CLOSED"}`)
	assertSurveyHeld(t, g.Due(io.Discard), f.projectID)
	if status := f.reload().Status; status != run.StatusClosed || len(spy.Lines()) != 1 ||
		gittest.Output(t, f.root, "rev-parse", "HEAD^") != before {
		t.Fatalf("want one closed transition after retry, got status=%s deletes=%v", status, spy.Lines())
	}
}

func TestHeartbeatSurveyHoldContinuesAfterReconcileError(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	t.Setenv("MOE_HOME", f.root)
	seedPushedRun(t, f.root, f.projectID, "a-retry", openPRURL)
	holdHeartbeatSurvey(t, f.root)
	spy := fakeGh(t, map[string]string{
		f.prURL:   `{"state":"CLOSED","url":"` + f.prURL + `","headRefOid":"head"}`,
		openPRURL: `{"state":"CLOSED","url":"` + openPRURL + `","headRefOid":"head"}`,
	})
	g := newHeartbeatGate(f.root)
	refuse := true
	g.SetJournalWriteGate(func(fn func() error) error {
		if refuse {
			refuse = false
			return errors.New("journal gate refused")
		}
		return fn()
	})

	decisions, log := dueWithLog(t, g)
	assertSurveyHeld(t, decisions, f.projectID)
	if !strings.Contains(log, "heartbeat: reconcile tele/a-retry: journal gate refused") {
		t.Fatalf("want refusal logged against the first run, got:\n%s", log)
	}
	if status := f.reload().Status; status != run.StatusClosed || len(spy.Lines()) != 1 {
		t.Fatalf("want second candidate to close, got status=%s deletes=%v", status, spy.Lines())
	}

	assertSurveyHeld(t, g.Due(io.Discard), f.projectID)
	if md, err := run.Load(f.root, f.projectID, "a-retry"); err != nil || md.Status != run.StatusClosed {
		t.Fatalf("want failed candidate to close on retry, got %+v %v", md, err)
	}
}

func TestHeartbeatSurveyAdmissionErrorOnlyPolls(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	t.Setenv("MOE_HOME", f.root)
	gittest.WriteAndCommit(t, f.root, "model-stylesheet.css", "pulse.pulse { agent: invalid-backend; }\n", "Break survey selection")
	fakeGh(t, map[string]string{f.prURL: `{"state":"CLOSED","url":"` + f.prURL + `","headRefOid":"head"}`})
	calls := ghCallLog(t)
	before := gittest.HeadSHA(t, f.root)

	g := newHeartbeatGate(f.root)
	decisions, _ := dueWithLog(t, g)
	d := assertSurveyHeld(t, decisions, f.projectID)
	prs := g.tickPRs[f.projectID]
	if !strings.Contains(d.Reason, "survey quota status unavailable") || len(calls()) != 1 ||
		len(prs) != 1 || prs[0].State != "CLOSED" || prs[0].Error != "" {
		t.Fatalf("want an admission error with one terminal board poll, got %+v, %d gh calls", d, len(calls()))
	}
	if status := f.reload().Status; status != run.StatusPushed || gittest.HeadSHA(t, f.root) != before {
		t.Fatalf("admission read error moved the journal or run: status=%s", status)
	}
}
