package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

func reviewCanvas(gate string) string {
	return "# Review\n\n## Gate\n\n```json\n" + gate + "\n```\n\n## Findings\n\nNone.\n"
}

// reviewFixture is a project with a run at review, an open intent, a
// closed intent and an sdlc run that is not an intent.
func reviewFixture(t *testing.T) (string, *run.Metadata) {
	t.Helper()
	root := spawnFixture(t)
	seedIntentRun(t, root, "moe", "level-up", run.StatusInProgress, "# Level up\n")
	seedIntentRun(t, root, "moe", "old-bet", run.StatusClosed, "# Old bet\n")
	gittest.WriteFile(t, filepath.Join(root, run.StatusPath("moe", "level-up")), "2026-12-01\n- Started.\n")
	groomFixture(t, root, "work", "other")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed intents")
	return root, mustLoad(t, root, "moe", "work")
}

func commitReview(t *testing.T, root string, md *run.Metadata, gate string) {
	t.Helper()
	gittest.WriteFile(t, filepath.Join(root, run.ContentPath(md.Project, md.ID, "review")), reviewCanvas(gate))
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "review turn")
}

// `serves` must name an open intent: unknown, closed or not-an-intent
// refuses the gate; a bare slug is the run's own project.
func TestReviewServesMustNameAnOpenIntent(t *testing.T) {
	root, md := reviewFixture(t)
	for _, tc := range []struct {
		gate    string
		pass    bool
		problem string
	}{
		{`{"status":"ready"}`, true, ""},
		{`{"status":"ready","serves":"level-up"}`, true, ""},
		{`{"status":"ready","serves":"moe/level-up"}`, true, ""},
		{`{"status":"ready","serves":"moe/no-such"}`, false, "serves moe/no-such: no such intent"},
		{`{"status":"ready","serves":"old-bet"}`, false, "intent moe/old-bet is closed"},
		{`{"status":"ready","serves":"other"}`, false, "moe/other is a sdlc run, not an intent"},
		{`{"status":"ready","serves":"Not A Ref/x"}`, false, `serves "Not A Ref/x"`},
	} {
		commitReview(t, root, md, tc.gate)
		pass, err := reviewStageGate(root, md)
		if err != nil || pass != tc.pass {
			t.Errorf("%s: pass=%v err=%v, want %v", tc.gate, pass, err, tc.pass)
		}
		gate, err := parseStageGate(reviewCanvas(tc.gate), "review", "")
		if err != nil {
			t.Fatal(err)
		}
		problem := validateReviewIntent(root, md, gate.Serves)
		if (problem == nil) != (tc.problem == "") || (problem != nil && !strings.Contains(problem.Error(), tc.problem)) {
			t.Errorf("%s: problem %v, want %q", tc.gate, problem, tc.problem)
		}
	}
}

func TestReviewGateRequiresFieldShapes(t *testing.T) {
	root, md := reviewFixture(t)
	for _, malformed := range []string{
		`"serves":null`, `"serves":[]`, `"chores":null`, `"chores":2`, `"chores":{}`,
		`"chores":["judged",null]`, `"chores":[false]`, `"chores":[["judged"]]`,
		`"chores":null,"chores":["judged"]`, `"serves":null,"serves":"level-up"`,
	} {
		commitReview(t, root, md, `{"status":"ready",`+malformed+`}`)
		ready, err := reviewStageGate(root, md)
		if err != nil || ready {
			t.Errorf("%s: ready %v, err %v", malformed, ready, err)
		}
	}
	commitReview(t, root, md, `{"status":"ready","serves":"level-up","chores":[]}`)
	if ready, err := reviewStageGate(root, md); err != nil || !ready {
		t.Fatalf("empty array: ready %v, err %v", ready, err)
	}
}

// The review turn's commit carries the run's intent link and every open
// intent's status.md; a gate that does not pass links nothing.
func TestReviewStagePathsLinkTheIntent(t *testing.T) {
	root, md := reviewFixture(t)
	runJSON := filepath.Join(run.Dir("moe", "work"), "run.json")
	var paths []string
	for _, rejected := range []string{
		`{"status":"blocked","serves":"level-up"}`,
		`{"status":"ready","serves":"level-up","sevres":"missing"}`,
		`{"status":"ready","serves":"level-up","status":null}`,
	} {
		gittest.WriteFile(t, filepath.Join(root, run.ContentPath(md.Project, md.ID, "review")), reviewCanvas(rejected))
		var err error
		paths, err = reviewStagePaths(root, md)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(paths, runJSON) || mustLoad(t, root, "moe", "work").Intent != "" || md.Intent != "" {
			t.Fatalf("gate %s linked the intent: %v", rejected, paths)
		}
	}
	status := run.StatusPath("moe", "level-up")
	if !slices.Contains(paths, status) || slices.Contains(paths, run.StatusPath("moe", "old-bet")) {
		t.Fatalf("status paths: %v", paths)
	}

	gittest.WriteFile(t, filepath.Join(root, run.ContentPath(md.Project, md.ID, "review")), reviewCanvas(`{"status":"ready","serves":"level-up"}`))
	gittest.WriteFile(t, filepath.Join(root, status), "2026-12-03\n- Landed the docket.\n")
	paths, err := reviewStagePaths(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(paths, runJSON) || !slices.Contains(paths, status) {
		t.Fatalf("ready paths: %v", paths)
	}
	if got := mustLoad(t, root, "moe", "work").Intent; got != "moe/level-up" || md.Intent != "moe/level-up" {
		t.Fatalf("intent link = %q (in memory %q)", got, md.Intent)
	}
	if err := run.StageAndCommit(root, "review turn", paths...); err != nil {
		t.Fatal(err)
	}
	got := gittest.Output(t, root, "show", "--name-only", "--format=", "HEAD")
	for _, want := range []string{runJSON, status} {
		if !strings.Contains(got, want) {
			t.Fatalf("review commit lacks %s:\n%s", want, got)
		}
	}
}

func writeChoreJSON(t *testing.T, root, name, body string) {
	t.Helper()
	gittest.WriteFile(t, filepath.Join(root, "projects", "moe", "chores", name, "chore.json"), body)
}

// A passing review's `chores` opens each judged chore's run and appends it
// to the docket; a mechanical or cooling chore is refused with a warning
// and the gate still passes. The appended run waits behind the reviewed
// run while that run's PR is unmerged.
func TestReviewChoresOpenJudgedChoresOntoTheDocket(t *testing.T) {
	root, md := reviewFixture(t)
	gittest.WriteFile(t, filepath.Join(root, "projects/moe/digital-twin/operator-note.md"), "Existing project context.\n")
	writeChoreJSON(t, root, "readme-sync", `{"when":"the change alters a command's usage"}`)
	writeChoreJSON(t, root, "deps", `{"cadence":"7d"}`)
	writeChoreJSON(t, root, "cooling", `{"when":"anything","cooldown":"30d"}`)
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "chores")
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "skip\n\nMoE-Chore-Skipped: moe/cooling\n")

	section := reviewChoresSection(root, md)
	if !strings.Contains(section, "`readme-sync` — when the change alters a command's usage") || strings.Contains(section, "`deps`") || strings.Contains(section, "`cooling`") {
		t.Fatalf("judged chores section:\n%s", section)
	}

	docketRuns(t, root, "moe/work")

	// A ready canvas the gate refuses (its serves names no intent) opens
	// nothing.
	commitReview(t, root, md, `{"status":"ready","serves":"moe/no-such","chores":["readme-sync"]}`)
	head := gittest.HeadSHA(t, root)
	var refused bytes.Buffer
	applyReviewChores(root, md, &refused)
	if refused.Len() != 0 || gittest.HeadSHA(t, root) != head {
		t.Fatalf("a refused gate opened chores: %s", &refused)
	}

	commitReview(t, root, md, `{"status":"ready","chores":["readme-sync","deps","cooling"]}`)
	if pass, err := reviewStageGate(root, md); err != nil || !pass {
		t.Fatalf("chores held the gate: %v %v", pass, err)
	}
	var stderr bytes.Buffer
	applyReviewChores(root, md, &stderr)
	out := stderr.String()
	if !strings.Contains(out, "review: opened judged chore moe/readme-sync as moe/") ||
		!strings.Contains(out, "review: chore moe/deps not opened") || !strings.Contains(out, "review: chore moe/cooling not opened") {
		t.Fatalf("chore output:\n%s", out)
	}
	doc, _ := docket.Read(root)
	if len(doc.Entries) != 2 || doc.Entries[0].Key() != "moe/work" {
		t.Fatalf("docket: %q", doc.Body)
	}
	chore := mustLoad(t, root, "moe", doc.Entries[1].Slug)
	if chore.Workflow != "sdlc" {
		t.Fatalf("chore run %+v", chore)
	}
	// The admission carries the machine mark even without an active ride.
	for _, path := range []string{docket.FileName, filepath.Join(run.Dir("moe", chore.ID), "run.json")} {
		if body := gittest.Output(t, root, "log", "-1", "--format=%B", "--", path); !strings.Contains(body, "MoE-Consent: none") {
			t.Errorf("%s commit carries no machine mark:\n%s", path, body)
		}
	}
	if rideWalkActive {
		t.Fatal("the chore walk leaked past applyReviewChores")
	}
	if section := reviewChoresSection(root, md); section != "" {
		t.Fatalf("a chore with an open run is still offered:\n%s", section)
	}

	// The reviewed run ships and its PR is open: the chore run waits.
	setRunStatus(t, root, "moe", "work", run.StatusPushed)
	w := walkDocket(mustBoardScan(t, root), doc.Entries, nil)
	if w.Picked() != nil || w.Items[1].Reason != "waits behind moe/work" {
		t.Fatalf("chore run rode beside an unmerged PR: %+v", w.Items)
	}

	// A blocked gate opens nothing.
	commitReview(t, root, mustLoad(t, root, "moe", "other"), `{"status":"blocked","chores":["readme-sync"]}`)
	stderr.Reset()
	applyReviewChores(root, mustLoad(t, root, "moe", "other"), &stderr)
	if stderr.Len() != 0 {
		t.Fatalf("blocked gate opened chores: %s", &stderr)
	}
	if _, err := os.Stat(filepath.Join(root, docket.FileName)); err != nil {
		t.Fatal(err)
	}
}
