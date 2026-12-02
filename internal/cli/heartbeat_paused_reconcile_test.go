package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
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

// pausedReconcileFixture is newReconcileFixture's pushed run in a paused
// project, as serve sees it: MOE_HOME set, nothing chdir'd.
func pausedReconcileFixture(t *testing.T) *reconcileFixture {
	t.Helper()
	f := newReconcileFixture(t, run.StatusPushed)
	t.Setenv("MOE_HOME", f.root)
	setMode(t, f.root, f.projectID, project.ModePaused)
	return f
}

// ghCallLog arms the fake gh's per-dispatch hook to log every invocation,
// so a test can assert gh was never run at all — the shim's own log only
// records deletes.
func ghCallLog(t *testing.T) func() []string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	hook := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(hook, []byte("echo call >> '"+logPath+"'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOE_FAKE_GH_HOOK", hook)
	return func() []string { return readLogLines(logPath) }
}

func dueWithLog(t *testing.T, g *heartbeatGate) ([]serve.HeartbeatDecision, string) {
	t.Helper()
	var log bytes.Buffer
	got := g.Due(&log)
	t.Logf("gate log:\n%s", log.String())
	return got, log.String()
}

func assertPausedVerdict(t *testing.T, decisions []serve.HeartbeatDecision, projectID string) {
	t.Helper()
	for _, d := range decisions {
		if d.Project != projectID {
			continue
		}
		if d.Sweep || d.Held || d.Reason != "paused" {
			t.Fatalf("paused verdict = %+v, want not-sweep, not-held, reason paused", d)
		}
		return
	}
	t.Fatalf("no verdict for %s in %+v", projectID, decisions)
}

// TestHeartbeatReconcilesPausedProjectsFinishedPRs: a PR merged or closed
// on GitHub flips its paused project's pushed run on the next tick, with
// the clock's consent mark, and the project is still not swept.
func TestHeartbeatReconcilesPausedProjectsFinishedPRs(t *testing.T) {
	for _, tc := range []struct {
		state, body, status, trailer string
	}{
		{"MERGED", `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`, run.StatusMerged, "MoE-Merged: abc1234deadbeef"},
		{"CLOSED", `{"state":"CLOSED"}`, run.StatusClosed, "MoE-Closed: https://github.com/owner/repo/pull/7"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			f := pausedReconcileFixture(t)
			f.addChore("deps", "go.mod")
			spy := fakeGh(t, map[string]string{f.prURL: tc.body})
			spy.setPRFiles(t, f.prURL, prFileReply(1, "go.mod"))

			decisions, log := dueWithLog(t, newHeartbeatGate(f.root))

			assertPausedVerdict(t, decisions, f.projectID)
			if got := sweepIDs(decisions); len(got) != 0 {
				t.Fatalf("sweeps = %v, want none", got)
			}
			if md := f.reload(); md.Status != tc.status {
				t.Fatalf("status = %s, want %s", md.Status, tc.status)
			}
			body := lastCommitMessage(t, f.root)
			if tc.state == "MERGED" {
				f.assertPRMerge("abc1234deadbeef", "deps")
			}
			for _, want := range []string{
				"Sync " + f.projectID + "/" + f.runID + " — " + strings.ToLower(tc.status) + "\n",
				tc.trailer,
				"MoE-Consent: dynamic",
			} {
				if !strings.Contains(body, want) {
					t.Fatalf("commit missing %q:\n%s", want, body)
				}
			}
			if sandbox.Exists(f.root, f.projectID, f.runID) {
				t.Fatal("sandbox should be removed")
			}
			if !strings.Contains(log, "heartbeat: reconciled 1 pushed run(s) in paused project tele\n") {
				t.Fatalf("log missing the tick's line:\n%s", log)
			}
		})
	}
}

// TestHeartbeatReconcilesPausedUnderAdmissionHold: quota holds protect
// agent turns, and this spends none.
func TestHeartbeatReconcilesPausedUnderAdmissionHold(t *testing.T) {
	f := pausedReconcileFixture(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	t.Setenv("MOE_SERVE_AGENT", "1")
	t.Chdir(f.root)
	if err := project.EnsureRoot(f.root, ""); err != nil {
		t.Fatal(err)
	}
	defer withClockInvoked()()
	defer withRideMode(rideDynamic)()
	oldRead := readStageQuota
	t.Cleanup(func() { readStageQuota = oldRead })
	readStageQuota = func(context.Context, string, string, []string) (agent.Quota, error) {
		return quota(99, time.Now().Add(time.Hour)), nil
	}
	if _, code := admitPulseSurvey(f.root, io.Discard); code != exitQuotaDeferred {
		t.Fatalf("fixture: admission code = %d, want a deferral", code)
	}
	if state := surveyAdmissionState(f.root, time.Now()); !state.Held(time.Now()) {
		t.Fatal("fixture: survey admission should be held")
	}
	fakeGh(t, map[string]string{f.prURL: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`})

	decisions, _ := dueWithLog(t, newHeartbeatGate(f.root))

	assertPausedVerdict(t, decisions, f.projectID)
	if md := f.reload(); md.Status != run.StatusMerged {
		t.Fatalf("status = %s, want merged under a hold", md.Status)
	}
}

// TestHeartbeatPausedOpenPRMovesNothing: two gh reads — reconcile's and
// the board's poll — and no commit.
func TestHeartbeatPausedOpenPRMovesNothing(t *testing.T) {
	f := pausedReconcileFixture(t)
	fakeGh(t, map[string]string{f.prURL: `{"state":"OPEN"}`})
	calls := ghCallLog(t)
	before := gittest.Output(t, f.root, "rev-parse", "HEAD")

	decisions, log := dueWithLog(t, newHeartbeatGate(f.root))

	assertPausedVerdict(t, decisions, f.projectID)
	if got := calls(); len(got) != 2 {
		t.Fatalf("gh calls = %d, want 2", len(got))
	}
	if after := gittest.Output(t, f.root, "rev-parse", "HEAD"); after != before {
		t.Fatal("an open PR committed")
	}
	if md := f.reload(); md.Status != run.StatusPushed {
		t.Fatalf("status = %s, want pushed", md.Status)
	}
	if strings.Contains(log, "reconciled") {
		t.Fatalf("a tick that moved nothing logged a reconcile:\n%s", log)
	}
}

// TestHeartbeatQuietPausedProjectNeverRunsGh is the guard's negative
// control: nothing pushed means no network, as before this change.
func TestHeartbeatQuietPausedProjectNeverRunsGh(t *testing.T) {
	f := newReconcileFixture(t, run.StatusMerged)
	t.Setenv("MOE_HOME", f.root)
	setMode(t, f.root, f.projectID, project.ModePaused)
	fakeGh(t, map[string]string{f.prURL: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`})
	calls := ghCallLog(t)

	decisions, _ := dueWithLog(t, newHeartbeatGate(f.root))

	assertPausedVerdict(t, decisions, f.projectID)
	if got := calls(); len(got) != 0 {
		t.Fatalf("gh ran %d times for a paused project with nothing pushed", len(got))
	}
}

// TestHeartbeatPausedTrailerlessPushedRunStaysQuiet: a pushed run with no
// recorded PR is the operator's to untangle; the tick must not warn about
// it every five minutes. This is what the scan guard buys over the walk's
// own status filter.
func TestHeartbeatPausedTrailerlessPushedRunStaysQuiet(t *testing.T) {
	f := newReconcileFixture(t, run.StatusMerged)
	t.Setenv("MOE_HOME", f.root)
	seedPushedRun(t, f.root, f.projectID, "bare", "")
	setMode(t, f.root, f.projectID, project.ModePaused)
	fakeGh(t, map[string]string{})
	calls := ghCallLog(t)

	decisions, log := dueWithLog(t, newHeartbeatGate(f.root))

	assertPausedVerdict(t, decisions, f.projectID)
	if strings.Contains(log, "no MoE-PR trailer") {
		t.Fatalf("a trailer-less pushed run warned on the tick:\n%s", log)
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("gh ran %d times", len(got))
	}
}

// TestHeartbeatPausedReconcileEntersJournalGate: in serve, every locked
// section must queue on the journal gate first, or repolock's nested
// check refuses it against serve's own writers. A gate that refuses its
// Nth entry stops the walk at that section, so a site that bypassed the
// gate would run on and show it: the preflight before the remote delete,
// the terminal commit, the clone release.
func TestHeartbeatPausedReconcileEntersJournalGate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refuseAt int
		deletes  int
		status   string
		sandbox  bool
	}{
		{"preflight", 1, 0, run.StatusPushed, true},
		{"commit", 2, 1, run.StatusPushed, true},
		{"release", 3, 1, run.StatusMerged, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pausedReconcileFixture(t)
			spy := fakeGh(t, map[string]string{f.prURL: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`})
			g := newHeartbeatGate(f.root)
			entered := 0
			g.SetJournalWriteGate(func(fn func() error) error {
				entered++
				if entered == tc.refuseAt {
					return errors.New("journal gate refused")
				}
				return fn()
			})

			_, log := dueWithLog(t, g)

			if md := f.reload(); md.Status != tc.status {
				t.Fatalf("status = %s, want %s", md.Status, tc.status)
			}
			if got := len(spy.Lines()); got != tc.deletes {
				t.Fatalf("branch deletes = %d, want %d", got, tc.deletes)
			}
			if got := sandbox.Exists(f.root, f.projectID, f.runID); got != tc.sandbox {
				t.Fatalf("sandbox exists = %v, want %v", got, tc.sandbox)
			}
			if !strings.Contains(log, "journal gate refused") {
				t.Fatalf("log missing the refusal:\n%s", log)
			}
		})
	}
}

// TestHeartbeatPausedReconcileFailureIsWarnOnly: a gh that fails leaves
// the run pushed and the tick's verdicts intact.
func TestHeartbeatPausedReconcileFailureIsWarnOnly(t *testing.T) {
	f := pausedReconcileFixture(t)
	fakeGh(t, map[string]string{}) // no state: `gh pr view` exits 1

	decisions, log := dueWithLog(t, newHeartbeatGate(f.root))

	assertPausedVerdict(t, decisions, f.projectID)
	if md := f.reload(); md.Status != run.StatusPushed {
		t.Fatalf("status = %s, want pushed", md.Status)
	}
	if !strings.Contains(log, "moe sync: tele/fix-it:") || !strings.Contains(log, "skipping") {
		t.Fatalf("log missing the skip:\n%s", log)
	}
}
