package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// The idea workflow stays registered so old idea records still load.
func TestIdeaWorkflowStaysRegistered(t *testing.T) {
	if _, err := lookupWorkflow("idea"); err != nil {
		t.Errorf("the idea workflow must stay registered for old records: %v", err)
	}
}

// A closed pulse run in an ordinary project still loads and lists beside
// an ordinary closed run.
func TestRetiredRunsStillRender(t *testing.T) {
	root := spawnFixture(t)
	gittest.WriteAndCommit(t, root, "projects/moe/runs/pulse-old/run.json",
		`{"id":"pulse-old","project":"moe","workflow":"pulse","status":"closed","created":"2026-10-01","mode":"auto"}`+"\n", "an old pulse run")
	md := mustLoad(t, root, "moe", "pulse-old")
	if md.Workflow != "pulse" || md.Status != run.StatusClosed {
		t.Fatalf("pulse run %+v", md)
	}
	if wf, err := lookupWorkflow("pulse"); err != nil || len(wf.Stages()) != 0 {
		t.Fatalf("pulse workflow: %v %v", wf, err)
	}
	groomFixture(t, root, "child")
	setRunStatus(t, root, "moe", "child", run.StatusClosed)
	t.Chdir(root)
	out := runList(t, "--all")
	if !strings.Contains(out, "pulse-old") || !strings.Contains(out, "child") {
		t.Fatalf("run list:\n%s", out)
	}
	snap, err := gatherDashSnapshot(root, time.Now().UTC(), dashFilter{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range snap.Rows {
		if r.Run == "child" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the child is not on the board: %+v", snap.Rows)
	}
}

// With projects/_cabinet left behind, project listing, run list and the
// board work, and nothing can target it: not a docket entry, not an idea.
func TestLeftoverCabinetIsNotAProject(t *testing.T) {
	root := spawnFixture(t)
	gittest.WriteAndCommit(t, root, "projects/_cabinet/project.json", `{"id":"_cabinet"}`+"\n", "leftover")
	gittest.WriteAndCommit(t, root, "projects/_cabinet/runs/pulse-1/run.json",
		`{"id":"pulse-1","project":"_cabinet","workflow":"pulse","status":"closed","created":"2026-10-01"}`+"\n", "leftover run")
	t.Chdir(root)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"project", "list"}, &stdout, &stderr); code != 0 || strings.Contains(stdout.String(), "_cabinet") {
		t.Fatalf("project list: %d %q %q", code, stdout.String(), stderr.String())
	}
	runList(t, "--all")
	if _, err := gatherDashSnapshot(root, time.Now().UTC(), dashFilter{}); err != nil {
		t.Fatal(err)
	}
	if err := requireProject(root, "_cabinet"); err == nil {
		t.Fatal("requireProject accepted _cabinet")
	}
	stderr.Reset()
	if code := Run([]string{"sdlc", "new", "--seed", "--park", "_cabinet/x"}, &stdout, &stderr); code == 0 {
		t.Fatal("opened a run in _cabinet")
	}
	stderr.Reset()
	if code := runDocketAdd([]string{"_cabinet/pulse-1"}, &stdout, &stderr); code == 0 {
		t.Fatal("docketed a _cabinet run")
	}
}

// No stage prompt carries a bureaucracy-wide intents section, even with a
// leftover root project holding an intent.
func TestNoBureaucracyIntentsSection(t *testing.T) {
	root := newTestBureaucracy(t)
	seedIntentRun(t, root, "tele", "aim", run.StatusInProgress, "# Aim\n\nOpening.\n")
	seedIntentRun(t, root, "_cabinet", "root-aim", run.StatusInProgress, "# Root aim\n\nROOT-SENTINEL\n")
	for _, tc := range []struct{ workflow, doc string }{{"sdlc", "design"}, {"sdlc", "build"}, {"intent", "intent"}} {
		got, _, err := buildSystemPrompt(root, &run.Metadata{ID: "x", Project: "tele", Workflow: tc.workflow}, tc.doc, "", false, "claude")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "ROOT-SENTINEL") || strings.Contains(got, "Root aim") || strings.Contains(got, "Bureaucracy intents") {
			t.Errorf("%s/%s carries root intents", tc.workflow, tc.doc)
		}
		if !strings.Contains(got, "## Project intents") {
			t.Errorf("%s/%s lost the project intents", tc.workflow, tc.doc)
		}
	}
}

// The retired chains: the stage prompt does not mention them, and the
// cascade-flag conflict names only the flags that exist.
func TestPromptAndFlagsDropTheRetiredChains(t *testing.T) {
	root := newTestBureaucracy(t)
	got, _, err := buildSystemPrompt(root, &run.Metadata{ID: "x", Project: "tele", Workflow: "sdlc"}, "design", "", false, "claude")
	if err != nil {
		t.Fatal(err)
	}
	// Fields joins across the prompt's hard wraps.
	flat := strings.Join(strings.Fields(got), " ")
	for _, w := range []string{"Chains batch", "--chain"} {
		if i := strings.Index(flat, w); i >= 0 {
			t.Errorf("the design prompt names retired chains: %q", flat[max(0, i-80):min(len(flat), i+80)])
		}
	}
	if !strings.Contains(got, "`moe docket add`") {
		t.Errorf("the prerequisite paragraph lost its docket line")
	}
	spawnRoot := spawnFixture(t)
	t.Chdir(spawnRoot)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"sdlc", "design", "moe/x", "--once", "--ship"}, &stdout, &stderr); code != 2 ||
		!strings.Contains(stderr.String(), "(--once, --to, --ship) are mutually exclusive") {
		t.Fatalf("flag conflict: %d %q", code, stderr.String())
	}
}
