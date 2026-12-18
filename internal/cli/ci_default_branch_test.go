package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// fakeBranchCI answers `gh run list` per repository from a table the test
// edits between ticks, and records which repositories were read.
type fakeBranchCI struct {
	runs  map[string][]ghCIRun
	reads []string
}

func (f *fakeBranchCI) install(t *testing.T) {
	t.Helper()
	prev := runGH
	runGH = func(args ...string) ([]byte, error) {
		if len(args) > 4 && args[0] == "run" && args[1] == "list" && args[2] == "--repo" {
			f.reads = append(f.reads, args[3])
			return json.Marshal(f.runs[args[3]])
		}
		return nil, fmt.Errorf("unexpected gh arguments: %v", args)
	}
	t.Cleanup(func() { runGH = prev })
}

func ciRun(workflow, conclusion, head string) ghCIRun {
	status := "completed"
	if conclusion == "" {
		status = "in_progress"
	}
	return ghCIRun{WorkflowName: workflow, Conclusion: conclusion, Status: status, URL: "https://ci/" + workflow, HeadSha: head}
}

// redFixes lists the project's red-branch fix runs, by workflow and status.
func redFixes(t *testing.T, root, projectID string) map[string]string {
	t.Helper()
	mds, err := run.Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, md := range mds {
		if md.Project == projectID && strings.HasPrefix(md.ID, redFixBase) {
			out[md.ID] = md.Workflow + ":" + md.Status
		}
	}
	return out
}

func registerRepoProject(t *testing.T, root, projectID, repo string) {
	t.Helper()
	gittest.WriteAndCommit(t, root, "projects/"+projectID+"/project.json",
		`{"id":"`+projectID+`","remote":"https://github.com/`+repo+`.git","default_branch":"main"}`+"\n", "register "+projectID)
}

// A red default branch in a project with a docket entry files one fix run,
// parked with the failure as its design brief, and places it first. A second tick, a second failed workflow and a serve
// restart file nothing more; every later entry, another project's included,
// queues behind it; green before the pick
// removes the entry and closes the fix through the sdlc close; the same head
// never files twice; a started fix is kept on green and files no successor; a project with no entry and no recent
// merge is not read.
func TestRedDefaultBranchFilesOneFixFirst(t *testing.T) {
	root := spawnFixture(t)
	registerRepoProject(t, root, "beta", "owner/beta")
	registerRepoProject(t, root, "gamma", "owner/gamma")
	groomFixture(t, root, "a")
	if _, err := run.New(root, "beta", run.Options{ID: "c", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# c\n"}}); err != nil {
		t.Fatal(err)
	}
	docketRuns(t, root, "moe/a", "beta/c")
	ci := &fakeBranchCI{runs: map[string][]ghCIRun{
		"owner/repo":  {ciRun("CI", "failure", "h1"), ciRun("Lint", "success", "h1")},
		"owner/beta":  {ciRun("CI", "success", "b1")},
		"owner/gamma": {ciRun("CI", "failure", "g1")},
	}}
	ci.install(t)

	g := newHeartbeatGate(root)
	_, log := dueWithLog(t, g)
	fixes := redFixes(t, root, "moe")
	if len(fixes) != 1 {
		t.Fatalf("fixes after the first red tick: %v\n%s", fixes, log)
	}
	var fix string
	for id, state := range fixes {
		fix = id
		if state != "sdlc:in_progress" {
			t.Fatalf("fix %s is %s", id, state)
		}
	}
	// The fix door: an sdlc run with a design seed, no clone, no session,
	// opened with dynamic consent under the bare slug base.
	if fix != redFixBase {
		t.Fatalf("first fix slug = %q, want the bare base", fix)
	}
	assertParkedDoor(t, root, "moe", fix, "MoE-Consent: dynamic")
	doc, _ := docket.Read(root)
	if string(doc.Body) != "- moe/"+fix+"\n- moe/a\n- beta/c\n" {
		t.Fatalf("docket = %q", doc.Body)
	}
	admission := gittest.Output(t, root, "log", "-1", "--format=%H", "--", docket.FileName)
	assertDocketTrailers(t, root, admission, "MoE-Docket-Added: moe/"+fix)
	body := readCanvas(t, root, "moe", fix, "design")
	if !strings.Contains(body, "`h1`") || !strings.Contains(body, "CI (failure): https://ci/CI") || strings.Contains(body, "Lint") {
		t.Fatalf("fix canvas:\n%s", body)
	}
	// The brief's queue promise, read past its line wrapping: every
	// project's automatic starts wait, merges don't, and green closes
	// only an unstarted fix still on the docket.
	const queued = "The heartbeat placed this fix first on the shared docket. " +
		"While it stays first, later entries across all projects wait for automatic rides and CI repairs. " +
		"Eligible docketed PRs can still merge. " +
		"When the default branch turns green, the heartbeat drops and closes this fix " +
		"only if it is still on the docket and work has yet to start."
	if !strings.Contains(strings.Join(strings.Fields(body), " "), queued) {
		t.Fatalf("fix canvas misstates the queue:\n%s", body)
	}
	if slices.Contains(ci.reads, "owner/gamma") {
		t.Fatalf("read CI for a project with no docket entry: %v", ci.reads)
	}
	w := walkDocket(mustBoardScan(t, root), doc.Entries, nil)
	if p := w.Picked(); p == nil || p.Entry.Key() != "moe/"+fix || p.State != docketNext {
		t.Fatalf("pick: %+v", w.Items)
	}
	for _, it := range w.Items[1:] {
		if it.State != docketQueued || it.Reason != "waits behind moe/"+fix {
			t.Fatalf("an entry below the fix: %+v", it)
		}
	}

	// A second tick, a second failed workflow, a restart: nothing more.
	dueWithLog(t, g)
	ci.runs["owner/repo"] = []ghCIRun{ciRun("CI", "failure", "h1"), ciRun("Lint", "failure", "h1")}
	dueWithLog(t, g)
	dueWithLog(t, newHeartbeatGate(root))
	if got := redFixes(t, root, "moe"); len(got) != 1 {
		t.Fatalf("filed again: %v", got)
	}
	if d, _ := docket.Read(root); string(d.Body) != string(doc.Body) {
		t.Fatalf("docket moved: %q", d.Body)
	}

	// Green before the pick: the entry goes and the fix closes.
	ci.runs["owner/repo"] = []ghCIRun{ciRun("CI", "success", "h2")}
	dueWithLog(t, g)
	if got := redFixes(t, root, "moe")[fix]; got != "sdlc:closed" {
		t.Fatalf("green left the fix %s", got)
	}
	if d, _ := docket.Read(root); string(d.Body) != "- moe/a\n- beta/c\n" {
		t.Fatalf("docket after green: %q", d.Body)
	}
	removal := gittest.Output(t, root, "log", "-1", "--format=%H", "--", docket.FileName)
	assertDocketTrailers(t, root, removal, "MoE-Docket-Removed: moe/"+fix)
	if subject := gittest.Output(t, root, "log", "-1", "--format=%s", "--", run.Dir("moe", fix)+"/run.json"); subject != "Close sdlc run moe/"+fix {
		t.Fatalf("fix closed by %q, want the sdlc close", subject)
	}

	// The same red head never files twice; a new red head does.
	ci.runs["owner/repo"] = []ghCIRun{ciRun("CI", "failure", "h1")}
	dueWithLog(t, g)
	if got := redFixes(t, root, "moe"); len(got) != 1 {
		t.Fatalf("refiled head h1: %v", got)
	}
	ci.runs["owner/repo"] = []ghCIRun{ciRun("CI", "failure", "h3")}
	dueWithLog(t, g)
	fixes = redFixes(t, root, "moe")
	if len(fixes) != 2 {
		t.Fatalf("a new red head filed nothing: %v", fixes)
	}
	var second string
	for id := range fixes {
		if id != fix {
			second = id
		}
	}

	// A machine-reused slug base keeps IDBase's dated suffix.
	if rest, ok := strings.CutPrefix(second, redFixBase); !ok || !datedSlugSuffix.MatchString(rest) {
		t.Fatalf("second fix slug = %q, want %s-<date>", second, redFixBase)
	}

	// Started, the fix is no longer the heartbeat's to close: green keeps
	// it, and a later red head files no successor while it is open.
	gittest.WriteAndCommit(t, root, run.ContentPath("moe", second, "design"), "# worked\n",
		"Update design for moe/"+second+"\n\nMoE-Run: "+second+"\nMoE-Project: moe\nMoE-Workflow: sdlc\nMoE-Document: design\nMoE-Kind: turn")
	ci.runs["owner/repo"] = []ghCIRun{ciRun("CI", "success", "h5")}
	dueWithLog(t, g)
	if got := redFixes(t, root, "moe")[second]; got != "sdlc:in_progress" {
		t.Fatalf("green closed a started fix: %s", got)
	}
	docketRuns(t, root, "moe/a")
	ci.runs["owner/repo"] = []ghCIRun{ciRun("CI", "failure", "h4")}
	dueWithLog(t, g)
	if got := redFixes(t, root, "moe"); len(got) != 2 {
		t.Fatalf("fixes after a started fix: %v (want the closed fix and the started one)", got)
	}
	if d, _ := docket.Read(root); string(d.Body) != "- moe/a\n" {
		t.Fatalf("a started fix filed a successor onto the docket: %q", d.Body)
	}
}

func readCanvas(t *testing.T, root, projectID, id, doc string) string {
	t.Helper()
	return gittest.Output(t, root, "show", "HEAD:"+run.ContentPath(projectID, id, doc))
}

// A merge can take a project's last entry off the docket before its CI has
// run on the default branch, so a project stays watched for a day after one
// of its runs merges: a red head there files a fix first on the docket. A
// project whose last merge is older than that, with nothing on the docket,
// is not read.
func TestRedDefaultBranchWatchesARecentMerge(t *testing.T) {
	root := spawnFixture(t)
	registerRepoProject(t, root, "gamma", "owner/gamma")
	registerRepoProject(t, root, "delta", "owner/delta")
	landed := func(projectID string) {
		t.Helper()
		if _, err := run.New(root, projectID, run.Options{ID: "landed", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# landed\n"}}); err != nil {
			t.Fatal(err)
		}
		setRunStatus(t, root, projectID, "landed", run.StatusMerged)
	}
	// delta's run merged two days ago: every commit naming it is that old.
	old := time.Now().Add(-48 * time.Hour).Format(time.RFC3339)
	t.Setenv("GIT_AUTHOR_DATE", old)
	t.Setenv("GIT_COMMITTER_DATE", old)
	landed("delta")
	os.Unsetenv("GIT_AUTHOR_DATE")
	os.Unsetenv("GIT_COMMITTER_DATE")
	landed("gamma")
	ci := &fakeBranchCI{runs: map[string][]ghCIRun{
		"owner/gamma": {ciRun("CI", "failure", "g1")},
		"owner/delta": {ciRun("CI", "failure", "d1")},
		"owner/repo":  {ciRun("CI", "failure", "h1")},
	}}
	ci.install(t)

	_, log := dueWithLog(t, newHeartbeatGate(root))
	if !slices.Contains(ci.reads, "owner/gamma") {
		t.Fatalf("a project with a fresh merge was not read: %v\n%s", ci.reads, log)
	}
	if slices.Contains(ci.reads, "owner/delta") || slices.Contains(ci.reads, "owner/repo") {
		t.Fatalf("read a project with no entry and no recent merge: %v", ci.reads)
	}
	fixes := redFixes(t, root, "gamma")
	if len(fixes) != 1 {
		t.Fatalf("gamma fixes: %v\n%s", fixes, log)
	}
	for id := range fixes {
		if d, _ := docket.Read(root); string(d.Body) != "- gamma/"+id+"\n" {
			t.Fatalf("docket = %q", d.Body)
		}
	}
	if got := redFixes(t, root, "delta"); len(got) != 0 {
		t.Fatalf("delta filed a fix: %v", got)
	}
}
