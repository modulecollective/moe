package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func writeContent(t *testing.T, root, projectID, runID, docID, body string) {
	t.Helper()
	path := filepath.Join(root, run.ContentPath(projectID, runID, docID))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// markBureaucracy writes the root-marker file so bureaucracy.Find picks
// up the test repo. newTestBureaucracy just initializes a git repo; the
// marker lives on top of it.
func markBureaucracy(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "bureaucracy.conf"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// newMoeHome is the standard cli fixture: a seeded bureaucracy root,
// marked, and bound as MOE_HOME so Run(...) resolves it and nothing
// leaks to the ambient bureaucracy.
func newMoeHome(t *testing.T) string {
	t.Helper()
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	t.Setenv("MOE_HOME", root)
	return root
}

// gatherBoard is the snapshot every board surface reads, for tests that
// assert what the run list does not carry (backlog, counts, ages).
func gatherBoard(t *testing.T, root string, filter dashFilter) dashSnapshot {
	t.Helper()
	snap, err := gatherDashSnapshot(root, time.Now(), filter)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// bucketRows is the snapshot's rows in bucket b, in board order.
func bucketRows(snap dashSnapshot, b dash.Bucket) []dash.Row {
	var out []dash.Row
	for _, r := range snap.Rows {
		if r.Bucket == b {
			out = append(out, r)
		}
	}
	return out
}

// runList runs `moe run list` with args and returns its stdout.
func runList(t *testing.T, args ...string) string {
	t.Helper()
	var out, errb bytes.Buffer
	if code := Run(append([]string{"run", "list"}, args...), &out, &errb); code != 0 {
		t.Fatalf("run list %v: exit=%d stderr=%q", args, code, errb.String())
	}
	return out.String()
}

// listLines is run list output split into its rows.
func listLines(out string) []string {
	if out == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

func TestDashEmptyBureaucracy(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	if snap := gatherBoard(t, root, dashFilter{}); len(snap.Rows) != 0 || snap.ProjectCount != 0 || snap.ActiveProjects != 0 {
		t.Fatalf("empty bureaucracy snapshot = %+v", snap)
	}
	if out := runList(t, "--all"); out != "" {
		t.Fatalf("run list on an empty bureaucracy = %q, want nothing", out)
	}
}

// TestRunListAfterBuildShowsBlockedBuild: design and build turns are in,
// no push turn yet, and build's gate is not ready, so the row reads
// "sdlc:build" with its blocked badge.
func TestRunListAfterBuildShowsBlockedBuild(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
	md := stageMetadata("tele", "fix-it", sdlcWorkflow)
	writeStampedBuild(t, root, md)
	writeBuildCanvas(t, root, md, "code.md", strings.Replace(stampedBuildCanvas, `"ready"`, `"blocked"`, 1))
	writeReadyDesign(t, root, stageMetadata("tele", "fix-it", "sdlc"))
	// Timestamps are relative to now rather than hard-coded so the
	// fixture doesn't decay as the suite ages.
	t0 := time.Now().UTC().Add(-3 * 24 * time.Hour)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "design", t0)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "build", t0.Add(time.Hour))

	got := runList(t)
	if want := "\ttele/fix-it\tsdlc\tsdlc:build [blocked]\n"; got != want {
		t.Fatalf("run list = %q, want the parked build row with its unready gate badge %q", got, want)
	}
}

// TestDashPrereqReworkedShowsDesignStage: design is re-signed after
// the build turn. Under the forward-walking rule, design's latest turn
// is now newer than build's so design is parked, and the row shows
// "design"; the previous backward-walking rule would have shown "build"
// (build stale because prereq newer).
func TestDashPrereqReworkedShowsDesignStage(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
	writeStampedBuild(t, root, stageMetadata("tele", "fix-it", sdlcWorkflow))

	// Timestamps are relative to now rather than hard-coded so the
	// fixture doesn't decay as the suite ages.
	t0 := time.Now().UTC().Add(-3 * 24 * time.Hour)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "design", t0)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "build", t0.Add(time.Hour))
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "design", t0.Add(2*time.Hour))

	got := runList(t)
	if len(listLines(got)) != 1 || !containsRunRow(got, "tele", "fix-it", "sdlc:design [blocked]") {
		t.Fatalf("expected one reworked design row with its missing gate badge, got:\n%s", got)
	}
}

// TestDashFreshRunShowsFirstStage: a seeded run with no work turns at
// all still shows up, with "design" as its next stage.
func TestDashFreshRunShowsFirstStage(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)

	got := runList(t)
	if len(listLines(got)) != 1 || !containsRunRow(got, "tele", "fix-it", "sdlc:design") {
		t.Fatalf("expected one run row with stage 'sdlc:design', got:\n%s", got)
	}
}

// TestDashPushedRunShowsAwaitingMerge: a run with StatusPushed stays
// active with an "awaiting merge: #<n>" label so the operator sees it
// still owes a click on GitHub. PR number comes from the MoE-PR trailer.
func TestDashPushedRunShowsAwaitingMerge(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusPushed)
	trailerstest.CommitTrailer(t, root, "push: fix-it",
		"MoE-Run: fix-it\nMoE-Project: tele\nMoE-PR: https://example.com/pr/42",
		time.Now().UTC().Add(-2*24*time.Hour))

	got := runList(t)
	if len(listLines(got)) != 1 || !containsRunRow(got, "tele", "fix-it", "sdlc:awaiting merge: #42") {
		t.Fatalf("expected the pushed run active as 'sdlc:awaiting merge: #42', got:\n%s", got)
	}
}

// TestDashMergedRunShowsMerged: a run with StatusMerged is completed:
// absent from the default list, "merged" under --all.
func TestDashMergedRunShowsMerged(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusMerged)
	trailerstest.CommitTrailer(t, root, "push: fix-it merged",
		"MoE-Run: fix-it\nMoE-Project: tele\nMoE-Merged: abc1234567890",
		time.Now().UTC().Add(-2*24*time.Hour))

	if got := runList(t); got != "" {
		t.Fatalf("merged run listed as active:\n%s", got)
	}
	got := runList(t, "--all")
	// Unextended reopen chain, so the merged row carries the reopen hint
	// too — the merged row is where "how do I keep going" gets answered
	// now that re-typing the stage verb refuses.
	if !containsRunRow(got, "tele", "fix-it", "sdlc:merged · reopen?") {
		t.Fatalf("expected run row with stage 'sdlc:merged · reopen?', got:\n%s", got)
	}
}

// TestDashClosedRunShowsClosed: a closed sdlc run that hasn't yet been
// reopened renders with a "· reopen?" marker so the operator sees it
// as a candidate to carry forward via `moe sdlc reopen`. The marker
// is gated on workflow ("sdlc") because reopen is an sdlc verb.
func TestDashClosedRunShowsClosed(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusClosed)
	trailerstest.CommitTrailer(t, root, "push: fix-it closed",
		"MoE-Run: fix-it\nMoE-Project: tele\nMoE-Closed: https://example.com/pr/42",
		time.Now().UTC().Add(-2*24*time.Hour))

	if got := runList(t); got != "" {
		t.Fatalf("closed run listed as active:\n%s", got)
	}
	if got := runList(t, "--all"); !containsRunRow(got, "tele", "fix-it", "sdlc:closed · reopen?") {
		t.Fatalf("expected closed sdlc run to carry the reopen marker, got:\n%s", got)
	}
}

// TestDashStaleInProgressRunSurfacesInActive: a 60-day-old in-progress
// run past design, off the docket and unowned, shows up in the Backlog,
// carrying its real age. There is no dormancy filter — stale in-progress
// work is surfaced for grooming, not hidden.
func TestDashStaleInProgressRunSurfacesInActive(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "old-one", "sdlc", run.StatusInProgress)
	pastDesign(t, root, "tele", "old-one", time.Now().UTC().Add(-60*24*time.Hour))

	if got := runList(t, "--backlog"); !strings.HasPrefix(got, "\ttele/old-one\t") {
		t.Fatalf("stale in-progress run should be listed in the backlog, got:\n%s", got)
	}
	active := bucketRows(gatherBoard(t, root, dashFilter{}), dash.BucketBacklog)
	if len(active) != 1 {
		t.Fatalf("stale in-progress run should surface in the Backlog, got:\n%+v", active)
	}
	// The age is the grooming signal: 60 days reads as "60d ago".
	if got := dash.HumanAgo(time.Now(), active[0].When); got != "60d ago" {
		t.Fatalf("expected the stale run to show its real age '60d ago', got %q", got)
	}
}

// TestDashStaleMergedRunCountsInCompleted is the regression guard for
// "what happened to 750?": a run merged 60 days ago must still count in
// COMPLETED. The old dormancy gate subtracted such runs from the
// completed total once they aged past 30 days, so the header drifted
// down day by day. The completed count is cumulative history — it should
// only climb.
func TestDashStaleMergedRunCountsInCompleted(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "long-merged", "sdlc", run.StatusMerged)
	trailerstest.CommitTrailer(t, root, "push: long-merged merged",
		"MoE-Run: long-merged\nMoE-Project: tele\nMoE-Merged: abc1234567890",
		time.Now().UTC().Add(-60*24*time.Hour))

	if got := bucketRows(gatherBoard(t, root, dashFilter{}), dash.BucketCompletedRuns); len(got) != 1 {
		t.Fatalf("stale merged run should still count in COMPLETED, got:\n%+v", got)
	}
	if !containsRunRow(runList(t, "--all"), "tele", "long-merged", "sdlc:merged · reopen?") {
		t.Fatalf("expected the stale merged run row")
	}
}

func TestDashSortsNewestFirstWithinBucket(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "older", "sdlc", run.StatusInProgress)
	trailerstest.CommitTrailer(t, root, "work: update spec",
		"MoE-Run: older\nMoE-Project: tele\nMoE-Document: spec",
		time.Now().UTC().Add(-3*24*time.Hour))

	trailerstest.SeedRun(t, root, "tele", "newer", "sdlc", run.StatusInProgress)
	trailerstest.CommitTrailer(t, root, "work: update spec",
		"MoE-Run: newer\nMoE-Project: tele\nMoE-Document: spec",
		time.Now().UTC().Add(-1*time.Hour))

	got := runList(t)
	newerIdx := strings.Index(got, "tele/newer\t")
	olderIdx := strings.Index(got, "tele/older\t")
	if newerIdx < 0 || olderIdx < 0 {
		t.Fatalf("missing one of the rows: newer=%d older=%d in:\n%s", newerIdx, olderIdx, got)
	}
	if newerIdx > olderIdx {
		t.Fatalf("expected newer before older:\n%s", got)
	}
}

func TestDashBacklogShowsParkedRuns(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	// Capture two runs via the CLI so the commit shape comes straight
	// from production code paths.
	for _, slug := range []string{"cross-project-search", "faster-dash-load"} {
		rewriteEditor(t, "# "+slug+"\n\nWorth doing.\n")
		var errb bytes.Buffer
		if code := Run([]string{"sdlc", "new", "--seed", "--park", "tele/" + slug}, &bytes.Buffer{}, &errb); code != 0 {
			t.Fatalf("setup capture failed for %q: %s", slug, errb.String())
		}
	}

	backlog := bucketRows(gatherBoard(t, root, dashFilter{}), dash.BucketBacklog)
	if len(backlog) != 2 {
		t.Fatalf("expected two backlog rows, got:\n%+v", backlog)
	}
	for _, want := range []string{"cross-project-search", "faster-dash-load"} {
		if !slices.ContainsFunc(backlog, func(r dash.Row) bool { return r.Run == want }) {
			t.Fatalf("backlog missing %q in:\n%+v", want, backlog)
		}
	}
	// A Backlog row is a run: its note names the workflow and the stage
	// it would start at.
	for _, r := range backlog {
		if r.Workflow != sdlcWorkflow || !strings.Contains(r.Note, "sdlc:design") {
			t.Fatalf("backlog row %s: workflow %q note %q", r.Run, r.Workflow, r.Note)
		}
	}
	// The run list carries the Backlog after the active runs.
	if out := runList(t, "--backlog"); len(listLines(out)) != 2 {
		t.Fatalf("run list --backlog:\n%s", out)
	}
}

func TestDashBacklogEmptyShowsNone(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	if got := bucketRows(gatherBoard(t, root, dashFilter{}), dash.BucketBacklog); len(got) != 0 {
		t.Fatalf("expected empty backlog, got:\n%+v", got)
	}
}

func TestDashProjectCountReflectsProjectJSON(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	for _, p := range []string{"alpha", "beta", "gamma"} {
		if err := os.MkdirAll(filepath.Join(root, "projects", p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(root, "projects", p, "project.json"),
			[]byte(`{"id":"`+p+`"}`),
			0o644,
		); err != nil {
			t.Fatal(err)
		}
	}

	if got := gatherBoard(t, root, dashFilter{}).ProjectCount; got != 3 {
		t.Fatalf("expected 3 registered projects, got %d", got)
	}
}

// TestDashFooterActiveCountsProjectsNotRuns pins the footer semantic:
// "N with active runs" counts *projects* with at least one active run,
// not active rows. Two active runs in one project ⇒ 1, not 2. The
// board already shows the row count on the ACTIVE header, so the
// footer carries a fact you can't read off the section headers.
func TestDashFooterActiveCountsProjectsNotRuns(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	for _, slug := range []string{"fix-a", "fix-b"} {
		trailerstest.SeedRun(t, root, "tele", slug, "sdlc", run.StatusInProgress)
		pastDesign(t, root, "tele", slug, time.Now())
	}
	docketRuns(t, root, "tele/fix-a", "tele/fix-b")

	snap := gatherBoard(t, root, dashFilter{})
	if got := bucketRows(snap, dash.BucketActiveRuns); len(got) != 2 {
		t.Fatalf("expected two active rows, got:\n%+v", got)
	}
	if snap.ProjectCount != 1 || snap.ActiveProjects != 1 {
		t.Fatalf("expected the single project counted once, got projects=%d active=%d", snap.ProjectCount, snap.ActiveProjects)
	}
}

// TestDashOldIdeaRecords: ideas from before ideas became runs still load.
// A promoted one is off the board, since the run it became is listed; a
// closed one is history in COMPLETED.
func TestDashOldIdeaRecords(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "search-idea", dash.IdeaWorkflow, run.StatusPromoted)
	trailerstest.SeedRun(t, root, "tele", "search-impl", "sdlc", run.StatusMerged)
	trailerstest.CommitTrailer(t, root, "Promote idea tele/search-idea → tele/search-impl",
		"MoE-Run: search-idea\nMoE-Project: tele\nMoE-Workflow: idea\nMoE-Promoted-To: tele/search-impl",
		time.Time{})
	trailerstest.SeedRun(t, root, "tele", "dropped-idea", dash.IdeaWorkflow, run.StatusClosed)

	got := runList(t, "--all")
	if strings.Contains(got, "tele/search-idea") || !containsRunRow(got, "tele", "search-impl", "sdlc:merged · reopen?") {
		t.Fatalf("a promoted idea should leave the board to its successor:\n%s", got)
	}
	if !containsRunRow(got, "tele", "dropped-idea", "idea:closed") {
		t.Fatalf("a closed idea should read as history:\n%s", got)
	}
}

// TestDashFilterByProject: with two registered projects each holding an
// active run, `--project foo` narrows the list to foo's row only.
func TestDashFilterByProject(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "foo", "alpha", "sdlc", run.StatusInProgress)
	trailerstest.SeedRun(t, root, "bar", "beta", "sdlc", run.StatusInProgress)

	if got := runList(t); len(listLines(got)) != 2 {
		t.Fatalf("expected both projects' rows without a filter, got:\n%s", got)
	}
	got := runList(t, "--project", "foo")
	if want := "\tfoo/alpha\tsdlc\tsdlc:design\n"; got != want {
		t.Fatalf("run list --project foo = %q, want %q", got, want)
	}
}

// TestDashFilterByWorkflow: two runs in the same project on different
// workflows; `--workflow chat` keeps the chat row and drops the sdlc row.
func TestDashFilterByWorkflow(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
	trailerstest.SeedRun(t, root, "tele", "lookup", "chat", run.StatusInProgress)

	got := runList(t, "--all", "--workflow", "chat")
	if want := "\ttele/lookup\tchat\tchat:retired · history\n"; got != want {
		t.Fatalf("run list --workflow chat = %q, want %q", got, want)
	}
}

// TestDashFilterCombined: --project and --workflow compose to the
// intersection. Only the row matching both flags survives.
func TestDashFilterCombined(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "foo", "alpha", "sdlc", run.StatusInProgress)
	trailerstest.SeedRun(t, root, "foo", "lookup", "chat", run.StatusInProgress)
	trailerstest.SeedRun(t, root, "bar", "lookup", "chat", run.StatusInProgress)

	got := runList(t, "--all", "--project", "foo", "--workflow", "chat")
	if want := "\tfoo/lookup\tchat\tchat:retired · history\n"; got != want {
		t.Fatalf("run list --project foo --workflow chat = %q, want %q", got, want)
	}
}

// TestDashFilterUnknownWorkflowReturnsEmpty: an unknown workflow isn't an
// error — filtering is read-only and an empty list is the obvious miss
// signal, as on the board.
func TestDashFilterUnknownWorkflowReturnsEmpty(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)

	if got := runList(t, "--workflow", "bogus", "--all"); got != "" {
		t.Fatalf("did not expect any rows for an unknown workflow:\n%s", got)
	}
}

// TestRunListUnknownProjectIsAnError: --project names a registered
// project, as `moe idea list --project` does; a typo is an error rather
// than an empty list that reads like "nothing running".
func TestRunListUnknownProjectIsAnError(t *testing.T) {
	root := newMoeHome(t)
	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)

	var out, errb bytes.Buffer
	if code := Run([]string{"run", "list", "--project", "bogus"}, &out, &errb); code != 1 {
		t.Fatalf("exit=%d, want 1 (stdout=%q stderr=%q)", code, out.String(), errb.String())
	}
	if out.Len() != 0 || !strings.Contains(errb.String(), "project bogus not registered") {
		t.Fatalf("stdout=%q stderr=%q", out.String(), errb.String())
	}
}

// TestRunListRejectsPositionalArgs: the list takes flags only.
func TestRunListRejectsPositionalArgs(t *testing.T) {
	newMoeHome(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"run", "list", "tele"}, &out, &errb); code != 2 {
		t.Fatalf("exit=%d, want 2", code)
	}
	if !strings.Contains(errb.String(), "usage: moe run list [--project <id>] [--workflow <name>] [--backlog|--all]") {
		t.Fatalf("stderr = %q", errb.String())
	}
}

// TestDashAllListsEveryCompletedRun: completed runs stay off the default
// list; `--all` adds every one of them, uncapped, newest first, after
// the active rows.
func TestDashAllListsEveryCompletedRun(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "live", "sdlc", run.StatusInProgress)
	for i := range 12 {
		slug := fmt.Sprintf("done-%02d", i)
		trailerstest.SeedRun(t, root, "tele", slug, "sdlc", run.StatusMerged)
		trailerstest.CommitTrailer(t, root, "push: "+slug+" merged",
			"MoE-Run: "+slug+"\nMoE-Project: tele\nMoE-Merged: deadbeef"+slug,
			time.Now().UTC().Add(-time.Duration(12-i)*time.Hour))
	}

	if got := runList(t); got != "\ttele/live\tsdlc\tsdlc:design\n" {
		t.Fatalf("default list = %q, want only the open run", got)
	}
	lines := strings.Split(strings.TrimSuffix(runList(t, "--all"), "\n"), "\n")
	if len(lines) != 13 || !strings.HasPrefix(lines[0], "\ttele/live\t") {
		t.Fatalf("--all = %q, want the open run then all 12 completed", lines)
	}
	for i, line := range lines[1:] {
		if want := fmt.Sprintf("\ttele/done-%02d\tsdlc\tsdlc:merged · reopen?", 11-i); line != want {
			t.Fatalf("--all line %d = %q, want %q", i+1, line, want)
		}
	}
}

// TestRunListShape: four tab-separated fields per line, the rank first
// and empty on a Backlog or completed row, and, even with colour allowed,
// no escape bytes on a non-terminal stdout.
func TestRunListShape(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "")
	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
	trailerstest.SeedRun(t, root, "tele", "lookup", "chat", run.StatusInProgress)
	trailerstest.SeedRun(t, root, "tele", "gone", "sdlc", run.StatusClosed)

	got := runList(t, "--all")
	if strings.Contains(got, "\x1b") {
		t.Fatalf("escape bytes on a non-terminal stdout: %q", got)
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines = %q", lines)
	}
	for _, line := range lines {
		if f := strings.Split(line, "\t"); len(f) != 4 || f[0] != "" || f[1] == "" || f[2] == "" || f[3] == "" {
			t.Fatalf("line %q is not <rank> TAB <project>/<slug> TAB <workflow> TAB <note>", line)
		}
	}
}

// TestDashOpenSessionSameDocMarksRunning: a stage session whose doc
// matches the run's parked stage gets a terse "[running]" suffix —
// the parked-stage prefix already names the doc, so a "[build running]"
// repeat would buy nothing.
func TestDashOpenSessionSameDocMarksRunning(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
	writeReadyDesign(t, root, stageMetadata("tele", "fix-it", "sdlc"))
	// Timestamps are relative to now rather than hard-coded so the
	// fixture doesn't decay as the suite ages.
	t0 := time.Now().UTC().Add(-3 * 24 * time.Hour)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "design", t0)
	md := stageMetadata("tele", "fix-it", sdlcWorkflow)
	writeStampedBuild(t, root, md)
	writeBuildCanvas(t, root, md, "code.md", strings.Replace(stampedBuildCanvas, `"ready"`, `"blocked"`, 1))
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "build", t0.Add(time.Hour))
	// design is ready and build is blocked: parked at build under the forward-walking rule.
	sess, err := session.Open(root, "tele", "fix-it", "build")
	if err != nil {
		t.Fatalf("session.Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Abandon(sess) })

	if got := runList(t); !strings.Contains(got, "sdlc:build [running]") {
		t.Fatalf("expected 'sdlc:build [running]' on the active row, got:\n%s", got)
	}
}

// TestDashOpenSessionDifferentDocMarksDocRunning: a build session open
// on a run still parked at design — the case that motivates this rail
// — renders "sdlc:design [build running]". Without the marker the row
// would say "design" while the operator knows build is in flight.
func TestDashOpenSessionDifferentDocMarksDocRunning(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	// Fresh run with no work turns: parked at design.
	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
	sess, err := session.Open(root, "tele", "fix-it", "build")
	if err != nil {
		t.Fatalf("session.Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Abandon(sess) })

	if got := runList(t); !strings.Contains(got, "sdlc:design [build running]") {
		t.Fatalf("expected 'sdlc:design [build running]' on the active row, got:\n%s", got)
	}
}

// TestDashNoOpenSessionLeavesNoteUnchanged: with no session worktrees
// open, the active-run note carries no "[running]" suffix. Pins the
// no-marker default so a future change can't smuggle a marker into the
// no-session case.
func TestDashNoOpenSessionLeavesNoteUnchanged(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)

	if got := runList(t); strings.Contains(got, "running]") {
		t.Fatalf("expected no '[running]' marker without an open session, got:\n%s", got)
	}
}

// TestDashStarsLiveSession: end-to-end, an open stage session threads
// classify → Row.RunningDoc → dash.Live, which the web board's chart
// reads for its star; the same run with no session is not live.
func TestDashStarsLiveSession(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprint("live=", live), func(t *testing.T) {
			root := newMoeHome(t)
			trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
			if live {
				sess, err := session.Open(root, "tele", "fix-it", "build")
				if err != nil {
					t.Fatalf("session.Open: %v", err)
				}
				t.Cleanup(func() { _ = session.Abandon(sess) })
			}

			snap, err := gatherDashSnapshot(root, time.Now(), dashFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if got := dash.Live(snap.Rows); got != live {
				t.Fatalf("live=%v: dash.Live = %v", live, got)
			}
		})
	}
}

// containsRunRow checks that run list output has a row for (project, run)
// whose last tabwriter field matches stage — ignores the humanAgo
// middle column so tests can be written without pinning wall-clock
// deltas. Project and run are joined in one slash-form column now.
func containsRunRow(out, project, runID, stage string) bool {
	target := project + "/" + runID
	for line := range strings.SplitSeq(out, "\n") {
		cols := strings.Split(line, "\t")
		if len(cols) < 2 || cols[1] != target {
			continue
		}
		fields := strings.Fields(strings.Join(cols[1:], "\t"))
		// Suffix rather than last-field so a note carrying an action hint
		// ("sdlc:merged · reopen?") is assertable as one string. Anchored
		// at end-of-row either way.
		if strings.HasSuffix(strings.Join(fields, " "), stage) {
			return true
		}
	}
	return false
}
