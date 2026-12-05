package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// `moe pulse`, `moe project mode` and the idea tag verbs are gone.
func TestRetiredCommandsAreGone(t *testing.T) {
	root := spawnFixture(t)
	seedIdea(t, root, "moe", "spark")
	seedParkedRun(t, root, "change-auth")
	t.Chdir(root)
	if _, err := LookupGroup("pulse"); err == nil {
		t.Error("the pulse group is still registered")
	}
	if g, err := LookupGroup("control"); err != nil || g.Lookup("park") != nil {
		t.Errorf("control park is still registered (%v)", err)
	}
	before := gittest.HeadSHA(t, root)
	for _, args := range [][]string{
		{"pulse"}, {"pulse", "new"},
		{"project", "mode", "moe", "auto"},
		{"idea", "tag", "moe/spark", "sdlc"}, {"idea", "untag", "moe/spark"},
		{"control", "park", "moe/change-auth"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run(args, &stdout, &stderr); code == 0 {
			t.Errorf("moe %s exit 0: %s", strings.Join(args, " "), &stdout)
		}
	}
	if after := gittest.HeadSHA(t, root); after != before {
		t.Errorf("a retired command committed: %s -> %s", before, after)
	}
	if got := gittest.Output(t, root, "show", "HEAD:projects/moe/project.json"); strings.Contains(got, "mode") {
		t.Errorf("project.json gained a mode: %s", got)
	}
}

// A closed pulse run in an ordinary project still loads and lists; a run
// whose spawner was a `_cabinet` run that no longer exists lists with the
// spawner named and nothing to link.
func TestRetiredRunsStillRender(t *testing.T) {
	root := spawnFixture(t)
	gittest.WriteAndCommit(t, root, "projects/moe/runs/pulse-old/run.json",
		`{"id":"pulse-old","project":"moe","workflow":"pulse","status":"closed","created":"2026-10-01","mode":"auto"}`+"\n", "an old pulse run")
	md := mustLoad(t, root, "moe", "pulse-old")
	if md.Workflow != "pulse" || md.Status != run.StatusClosed {
		t.Fatalf("pulse run %+v", md)
	}
	if wf, err := LookupWorkflow("pulse"); err != nil || len(wf.Stages()) != 0 {
		t.Fatalf("pulse workflow: %v %v", wf, err)
	}
	groomFixture(t, root, "child")
	setRunStatus(t, root, "moe", "child", run.StatusClosed)
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "spawned\n\n"+trailers.Block{Project: "moe", Run: "child", SpawnedBy: "_cabinet/pulse-1"}.String())
	t.Chdir(root)
	out := runList(t, "--all")
	if !strings.Contains(out, "pulse-old") || !strings.Contains(out, "child") {
		t.Fatalf("run list:\n%s", out)
	}
	snap, err := GatherDashSnapshot(root, time.Now().UTC(), DashFilter{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range snap.Rows {
		if r.Run == "child" {
			found = true
			if !strings.Contains(r.Note, "from _cabinet/pulse-1") {
				t.Errorf("child row note %q", r.Note)
			}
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
	if _, err := GatherDashSnapshot(root, time.Now().UTC(), DashFilter{}); err != nil {
		t.Fatal(err)
	}
	if err := requireProject(root, "_cabinet"); err == nil {
		t.Fatal("requireProject accepted _cabinet")
	}
	stderr.Reset()
	if code := Run([]string{"idea", "new", "_cabinet", "--body", "x"}, &stdout, &stderr); code == 0 {
		t.Fatal("filed an idea in _cabinet")
	}
	stderr.Reset()
	if code := runDocketAdd([]string{"_cabinet/pulse-1"}, &stdout, &stderr); code == 0 {
		t.Fatal("docketed a _cabinet run")
	}
}

// A followup routed to `_cabinet/` is rejected at harvest and nothing is
// extracted.
func TestFollowupToCabinetIsRejected(t *testing.T) {
	root := conversationContextFixture(t)
	gittest.WriteAndCommit(t, root, "projects/_cabinet/project.json", `{"id":"_cabinet"}`+"\n", "leftover")
	path := filepath.Join(root, run.FollowupsPath("tele", "work"))
	body := "- [ ] `_cabinet/first` — First\n"
	writeFile(t, path, body)
	a := conversation.Action{Kind: "sdlc_harvest", ID: "h", Target: "tele/work", Arguments: contextRequest(t, runTargetRequest{"tele", "work"})}
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: a.ID}
	head := gittest.HeadSHA(t, root)
	res, err := testTool(mustCommandCatalog(root), a.Kind).Apply(context.Background(), a, origin)
	if err == nil && res.State != "refused" {
		t.Fatalf("harvest accepted a _cabinet followup: %+v", res)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("a rejected harvest committed")
	}
	if kept, _ := os.ReadFile(path); string(kept) != body {
		t.Fatalf("followups changed: %q", kept)
	}
}

// No stage prompt carries a bureaucracy-wide intents section, even with a
// leftover root project holding an intent.
func TestNoBureaucracyIntentsSection(t *testing.T) {
	root := newTestBureaucracy(t)
	seedIntentRun(t, root, "tele", "aim", run.StatusInProgress, "# Aim\n\nOpening.\n")
	seedIntentRun(t, root, "_cabinet", "root-aim", run.StatusInProgress, "# Root aim\n\nROOT-SENTINEL\n")
	for _, tc := range []struct{ workflow, doc string }{{"sdlc", "design"}, {"sdlc", "build"}, {"idea", "idea"}, {"intent", "intent"}} {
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
