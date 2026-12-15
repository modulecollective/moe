package cli

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// rerunHint matches the command a push guard offers as the way back.
var rerunHint = regexp.MustCompile("re-run `([^`]*)` and ask the agent to commit")

// requireRunnableRerunHint asserts stderr offers the run's own rerun
// command and that its verb is a registered command of its group — the
// property a ladder change once broke, leaving the hint on a retired
// stage that `moe` refuses as unknown.
func requireRunnableRerunHint(t *testing.T, f *pushFixture, stderr string) {
	t.Helper()
	m := rerunHint.FindStringSubmatch(stderr)
	if m == nil {
		t.Fatalf("stderr offers no re-run command:\n%s", stderr)
	}
	want := "moe sdlc build " + f.projectID + "/" + f.runID
	if m[1] != want {
		t.Fatalf("re-run command = %q, want %q", m[1], want)
	}
	argv := strings.Fields(m[1])
	group := groups[argv[1]]
	if group == nil {
		t.Fatalf("re-run command names unregistered group %q", argv[1])
	}
	if group.Lookup(argv[2]) == nil {
		t.Fatalf("re-run command names unregistered verb %q of %q", argv[2], argv[1])
	}
}

// TestPushDirtySandboxHintIsRunnable drives a push against a sandbox
// clone the agent left an uncommitted file in. The refusal names the
// workflow's diff stage and the run, and the clone keeps its edit.
func TestPushDirtySandboxHintIsRunnable(t *testing.T) {
	f := newPushFixture(t)
	gittest.WriteFile(t, filepath.Join(f.clonePath, "loose.txt"), "uncommitted\n")

	_, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 1 {
		t.Fatalf("exit=%d, want 1\nstderr=%s", code, stderr)
	}
	if !strings.Contains(stderr, "1 uncommitted file(s)") {
		t.Fatalf("stderr missing dirty-tree refusal:\n%s", stderr)
	}
	requireRunnableRerunHint(t, f, stderr)
	if f.originHasRef("refs/heads/" + f.branch) {
		t.Fatalf("dirty push published %s", f.branch)
	}
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status = %s, want %s", md.Status, run.StatusInProgress)
	}

	// Recovery: commit the edit as the hint's manual half says, and the
	// same push ships.
	gittest.Run(t, f.clonePath, "add", "loose.txt")
	gittest.Run(t, f.clonePath, "commit", "-m", "commit the loose edit")
	tip := gittest.HeadSHA(t, f.clonePath)
	if _, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID); code != 0 {
		t.Fatalf("push after commit: exit=%d\nstderr=%s", code, stderr)
	}
	if got := f.originHead(); got != tip {
		t.Fatalf("origin/main = %s, want %s", got, tip)
	}
}

// TestPushMissingBranchHintIsRunnable drives a push whose sandbox has
// no moe/<run> branch at all: the agent never committed onto it.
func TestPushMissingBranchHintIsRunnable(t *testing.T) {
	f := newPushFixture(t)
	gittest.Run(t, f.clonePath, "checkout", "--detach")
	gittest.Run(t, f.clonePath, "branch", "-D", f.branch)

	_, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 1 {
		t.Fatalf("exit=%d, want 1\nstderr=%s", code, stderr)
	}
	if !strings.Contains(stderr, "does not exist in sandbox clone") {
		t.Fatalf("stderr missing missing-branch refusal:\n%s", stderr)
	}
	requireRunnableRerunHint(t, f, stderr)
}

// TestPushRerunCommandWithoutDiffStage: a workflow that names no diff
// stage has no agent stage to send the operator back to, so the guards
// get an empty command and print only the manual half.
func TestPushRerunCommandWithoutDiffStage(t *testing.T) {
	md := &run.Metadata{Project: "tele", ID: "fix-it", Workflow: "sdlc"}
	if got, want := pushRerunCommand(md), "moe sdlc build tele/fix-it"; got != want {
		t.Fatalf("sdlc rerun = %q, want %q", got, want)
	}
	for name, w := range workflows {
		if w.DiffStage() != "" {
			continue
		}
		md.Workflow = name
		if got := pushRerunCommand(md); got != "" {
			t.Fatalf("%s names no diff stage, rerun = %q, want empty", name, got)
		}
	}
	md.Workflow = "no-such-workflow"
	if got := pushRerunCommand(md); got != "" {
		t.Fatalf("unknown workflow rerun = %q, want empty", got)
	}
}
