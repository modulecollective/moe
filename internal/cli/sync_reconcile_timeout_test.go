package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sync"
)

// The reconcile walk runs on serve's one heartbeat goroutine, so each of
// its network calls is bounded and a timeout at any of them leaves
// the run `pushed` for the next tick. These tests stall each call in
// turn with the budget shortened.

// shortenGHTimeout drops sync.GH's budget for the test. The shim's hook
// runs as a child sh that outlives the kill until its sleep ends, so GH
// returns through WaitDelay at roughly budget + 1s.
func shortenGHTimeout(t *testing.T) {
	t.Helper()
	prev := sync.GHTimeout
	sync.GHTimeout = 300 * time.Millisecond
	t.Cleanup(func() { sync.GHTimeout = prev })
}

// stallGh makes the fake gh sleep before answering any call whose first
// argument is verb.
func stallGh(t *testing.T, verb string) {
	t.Helper()
	hook := filepath.Join(t.TempDir(), "stall.sh")
	gittest.WriteFile(t, hook, "#!/bin/sh\nif [ \"$1\" = \""+verb+"\" ]; then sleep 3; fi\nexit 0\n")
	t.Setenv("MOE_FAKE_GH_HOOK", hook)
}

func TestReconcilePRViewTimeoutLeavesRunPushed(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	spy := fakeGh(t, map[string]string{
		f.prURL: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`,
	})
	shortenGHTimeout(t)
	stallGh(t, "pr")
	before := lastCommitMessage(t, f.root)

	var stdout, stderr bytes.Buffer
	start := time.Now()
	err := reconcilePushedRuns(f.root, "", reconcileVia{}, &stdout, &stderr)
	elapsed := time.Since(start)
	if moved := reconciledRuns(stdout.String()); err != nil || moved != 0 {
		t.Fatalf("reconcile = %d, %v; want 0, nil\nstderr=%s", moved, err, stderr.String())
	}
	if md := f.reload(); md.Status != run.StatusPushed {
		t.Fatalf("status = %q, want pushed", md.Status)
	}
	if got := stderr.String(); !strings.Contains(got, f.projectID+"/"+f.runID) || !strings.Contains(got, "timed out") {
		t.Errorf("stderr = %q, want the run and a timeout named", got)
	}
	if got := spy.Lines(); len(got) != 0 {
		t.Errorf("deletes = %v, want none after a pr view timeout", got)
	}
	if after := lastCommitMessage(t, f.root); after != before {
		t.Errorf("a timeout committed a transition:\n%s", after)
	}
	if elapsed > 2500*time.Millisecond {
		t.Errorf("walk took %s, want it back near the budget, before gh's 3s sleep ends", elapsed)
	}
}

func TestReconcilePRFilesTimeoutLeavesRunPushed(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	f.addChore("deps", "go.mod")
	src := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	base := gittest.HeadSHA(t, src)
	head := gittest.WriteAndCommit(t, src, "go.mod", "module example.com/deps\n", "Change dependencies")
	spy := fakeGh(t, map[string]string{f.prURL: mergedPRState(base, head, head)})
	spy.setPRFiles(t, f.prURL, prFileReply(1, "go.mod"))
	shortenGHTimeout(t)
	hook := filepath.Join(t.TempDir(), "stall-files.sh")
	gittest.WriteFile(t, hook, "#!/bin/sh\nif [ \"$5\" = files,changedFiles ]; then sleep 3; fi\n")
	t.Setenv("MOE_FAKE_GH_HOOK", hook)
	before := gittest.HeadSHA(t, f.root)

	if moved, warning := f.reconcile(); moved != 0 ||
		!strings.Contains(warning, "files,changedFiles") || !strings.Contains(warning, "timed out") {
		t.Fatalf("reconcile = %d, warning %q, want a file-list timeout", moved, warning)
	}
	if f.reload().Status != run.StatusPushed || len(spy.Lines()) != 0 || gittest.HeadSHA(t, f.root) != before {
		t.Fatal("file-list timeout must preserve the pushed run, branch and journal")
	}

	t.Setenv("MOE_FAKE_GH_HOOK", "")
	if moved, warning := f.reconcile(); moved != 1 || warning != "" {
		t.Fatalf("retry = %d, warning %q, want one clean transition", moved, warning)
	}
	f.assertPRMerge(head, "deps")
}

// TestReconcileDeleteTimeoutRetriesFree pins both halves: a delete we
// don't know the outcome of commits nothing, and the next walk — with
// GitHub answering again — finishes the transition.
func TestReconcileDeleteTimeoutRetriesFree(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	spy := fakeGh(t, map[string]string{
		f.prURL: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`,
	})
	shortenGHTimeout(t)
	stallGh(t, "api")
	before := lastCommitMessage(t, f.root)

	var stdout, stderr bytes.Buffer
	err := reconcilePushedRuns(f.root, "", reconcileVia{}, &stdout, &stderr)
	if moved := reconciledRuns(stdout.String()); err != nil || moved != 0 {
		t.Fatalf("reconcile = %d, %v; want 0, nil\nstderr=%s", moved, err, stderr.String())
	}
	if md := f.reload(); md.Status != run.StatusPushed {
		t.Fatalf("status = %q, want pushed after the delete timed out", md.Status)
	}
	if got := stderr.String(); !strings.Contains(got, "timed out") || !strings.Contains(got, "retry next sync") {
		t.Errorf("stderr = %q, want a timeout and a retry named", got)
	}
	if after := lastCommitMessage(t, f.root); after != before {
		t.Fatalf("a timeout committed a transition:\n%s", after)
	}

	t.Setenv("MOE_FAKE_GH_HOOK", "")
	stdout.Reset()
	stderr.Reset()
	if err := reconcilePushedRuns(f.root, "", reconcileVia{}, &stdout, &stderr); err != nil {
		t.Fatalf("retry: %v\nstderr=%s", err, stderr.String())
	}
	if md := f.reload(); md.Status != run.StatusMerged {
		t.Fatalf("status = %q after retry, want merged\nstderr=%s", md.Status, stderr.String())
	}
	if got := spy.Lines(); len(got) != 1 {
		t.Errorf("deletes = %v, want the retry's one", got)
	}
}

// TestReconcileDeleteFailureStillMoves is the control: a delete that
// fails for any reason but a timeout warns and the transition commits,
// as before.
func TestReconcileDeleteFailureStillMoves(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	fakeGh(t, map[string]string{
		f.prURL: `{"state":"CLOSED","mergeCommit":null}`,
	})
	hook := filepath.Join(t.TempDir(), "fail.sh")
	gittest.WriteFile(t, hook, "#!/bin/sh\nif [ \"$1\" = api ]; then echo 'gh: HTTP 500' >&2; exit 1; fi\nexit 0\n")
	t.Setenv("MOE_FAKE_GH_HOOK", hook)

	var stdout, stderr bytes.Buffer
	if err := reconcilePushedRuns(f.root, "", reconcileVia{}, &stdout, &stderr); err != nil {
		t.Fatalf("reconcile: %v\nstderr=%s", err, stderr.String())
	}
	if md := f.reload(); md.Status != run.StatusClosed {
		t.Fatalf("status = %q, want closed despite the failed delete", md.Status)
	}
	if got := stderr.String(); !strings.Contains(got, "warning:") || !strings.Contains(got, "HTTP 500") {
		t.Errorf("stderr = %q, want the delete failure warned", got)
	}
}

// TestReconcileFetchTimeoutLeavesRunPushed stalls the PR comparison fetch
// with an upload-pack that sleeps before advertising — no socket, so it
// works in a sandbox. The sleep is a grandchild of git, so a prompt
// return also exercises the process-group kill.
func TestReconcileFetchTimeoutLeavesRunPushed(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	f.addChore("deps", "go.mod")
	spy := fakeGh(t, map[string]string{
		f.prURL: mergedPRState(strings.Repeat("1", 40), strings.Repeat("2", 40), "abc1234deadbeef"),
	})
	spy.setPRFiles(t, f.prURL, `{}`)
	gittest.Run(t, filepath.Join(f.root, project.SubmoduleDir(f.projectID)),
		"config", "remote.origin.uploadpack", "sleep 20; git-upload-pack")
	prev := reconcileFetchTimeout
	reconcileFetchTimeout = 500 * time.Millisecond
	t.Cleanup(func() { reconcileFetchTimeout = prev })
	before := lastCommitMessage(t, f.root)

	var stdout, stderr bytes.Buffer
	start := time.Now()
	err := reconcilePushedRuns(f.root, "", reconcileVia{}, &stdout, &stderr)
	elapsed := time.Since(start)
	if moved := reconciledRuns(stdout.String()); err != nil || moved != 0 {
		t.Fatalf("reconcile = %d, %v; want 0, nil\nstderr=%s", moved, err, stderr.String())
	}
	if md := f.reload(); md.Status != run.StatusPushed {
		t.Fatalf("status = %q, want pushed after the fetch timed out", md.Status)
	}
	if got := stderr.String(); !strings.Contains(got, "git fetch") || !strings.Contains(got, "timed out") {
		t.Errorf("stderr = %q, want the fetch timeout named", got)
	}
	if got := spy.Lines(); len(got) != 0 {
		t.Errorf("deletes = %v, want none: the fetch runs first and skips", got)
	}
	if after := lastCommitMessage(t, f.root); after != before {
		t.Errorf("a timeout committed a transition:\n%s", after)
	}
	if elapsed > 10*time.Second {
		t.Errorf("walk took %s, want it back near the 500ms budget", elapsed)
	}
}
