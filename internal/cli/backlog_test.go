package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
)

// commitWorkTurn commits a design work turn on projectID/slug.
func commitWorkTurn(t *testing.T, root, projectID, slug, body string) {
	t.Helper()
	gittest.WriteAndCommit(t, root, run.ContentPath(projectID, slug, "design"), body,
		"Update design for "+projectID+"/"+slug+"\n\nMoE-Run: "+slug+"\nMoE-Project: "+projectID+
			"\nMoE-Workflow: sdlc\nMoE-Document: design\nMoE-Kind: turn")
}

// boardBucket is the bucket the board puts projectID/slug in, and its note.
func boardBucket(t *testing.T, root, projectID, slug string) (dash.Bucket, string) {
	t.Helper()
	for _, r := range gatherBoard(t, root, DashFilter{}).Rows {
		if r.Project == projectID && r.Run == slug {
			return r.Bucket, r.Note
		}
	}
	return dash.BucketNone, ""
}

// placementBoard is a bureaucracy holding one open run per line of the
// placement rule, a docket, and a due chore opened through the real
// chore-open path. It returns the root and each run's expected (bucket,
// rank) keyed "<project>/<slug>".
func placementBoard(t *testing.T) (string, map[string]wantPlace) {
	t.Helper()
	root := captureRoot(t)
	gittest.WriteAndCommit(t, root, "projects/moe/chores/readme-refresh/chore.json", `{"trigger":"README.md"}`, "register chore")
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "work: touch\n\nMoE-Chore-Touched: moe/readme-refresh\n")
	opened, err := openChoreInProcess(root, "moe", "readme-refresh", choreOpenNormal)
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"dock-unstarted", "dock-running", "dock-asking", "running", "asking", "unread", "stopped", "parked", "shipped"} {
		parkedRun(t, root, "tele", slug, "# "+slug+"\n")
	}
	for _, slug := range []string{"dock-running", "running"} {
		h, err := runowner.Acquire(root, "tele", slug)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Release() })
	}
	for _, slug := range []string{"dock-asking", "asking"} {
		if _, err := input.Ask(root, "tele", slug, "tele/"+slug, "Which store?", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := input.Add(root, "tele", "unread", "Use the new store."); err != nil {
		t.Fatal(err)
	}
	// Stopped after stages ran: past design, its build session branch left
	// open with nobody running it.
	pastDesign(t, root, "tele", "stopped", time.Now())
	sess, err := session.Open(root, "tele", "stopped", "build")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Abandon(sess) })
	md := mustLoad(t, root, "tele", "shipped")
	md.Status = run.StatusPushed
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	docketRuns(t, root, "tele/dock-asking", "tele/dock-unstarted", "tele/dock-running")
	chore := "moe/" + opened.Metadata.ID
	return root, map[string]wantPlace{
		"tele/dock-asking":    {dash.BucketActiveRuns, 1},
		"tele/dock-unstarted": {dash.BucketActiveRuns, 2},
		"tele/dock-running":   {dash.BucketActiveRuns, 3},
		"tele/running":        {dash.BucketActiveRuns, 0},
		"tele/asking":         {dash.BucketActiveRuns, 0},
		"tele/unread":         {dash.BucketBacklog, 0},
		"tele/stopped":        {dash.BucketBacklog, 0},
		"tele/parked":         {dash.BucketBacklog, 0},
		"tele/shipped":        {dash.BucketBacklog, 0},
		chore:                 {dash.BucketBacklog, 0},
	}
}

type wantPlace struct {
	Bucket dash.Bucket
	Rank   int
}

// placements is each run row's (bucket, rank), keyed "<project>/<slug>",
// failing on a run listed twice.
func placements(t *testing.T, surface string, rows []dash.Row) map[string]wantPlace {
	t.Helper()
	out := map[string]wantPlace{}
	for _, r := range rows {
		if r.Bucket == dash.BucketChores || r.Bucket == dash.BucketIntents {
			continue
		}
		key := r.Project + "/" + r.Run
		if _, dup := out[key]; dup {
			t.Fatalf("%s lists %s twice", surface, key)
		}
		out[key] = wantPlace{r.Bucket, r.DocketRank}
	}
	return out
}

// Every open run lands in exactly one place, decided by docket membership,
// ownership and an unanswered question only, and every reader agrees: the
// gather, `run list`, `run list --backlog` and the conversation's
// read_state report the same bucket and rank per run.
func TestPlacementAgreesAcrossSurfaces(t *testing.T) {
	root, want := placementBoard(t)
	snap := gatherBoard(t, root, DashFilter{})
	if snap.DocketError != nil {
		t.Fatal(snap.DocketError)
	}
	gathered := placements(t, "gather", snap.Rows)
	for key, w := range want {
		if got := gathered[key]; got != w {
			t.Errorf("gather places %s at %+v, want %+v", key, got, w)
		}
	}
	listed, err := listRuns(context.Background(), root, runListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	backlog, err := listRuns(context.Background(), root, runListRequest{Backlog: true})
	if err != nil {
		t.Fatal(err)
	}
	state, err := conversationReadState(context.Background(), root, stateRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var stateRows []dash.Row
	for _, it := range state.Items {
		stateRows = append(stateRows, it.Row)
	}
	backlogSet := map[string]wantPlace{}
	for key, w := range gathered {
		if w.Bucket == dash.BucketBacklog {
			backlogSet[key] = w
		}
	}
	for surface, got := range map[string]map[string]wantPlace{
		"run list":           placements(t, "run list", listed),
		"run list --backlog": placements(t, "run list --backlog", backlog),
		"read_state":         placements(t, "read_state", stateRows),
	} {
		for key, w := range want {
			if surface == "run list --backlog" && w.Bucket != dash.BucketBacklog {
				if _, ok := got[key]; ok {
					t.Errorf("%s lists top run %s", surface, key)
				}
				continue
			}
			if got[key] != w {
				t.Errorf("%s places %s at %+v, want %+v", surface, key, got[key], w)
			}
		}
	}
	if got := placements(t, "run list --backlog", backlog); len(got) != len(backlogSet) {
		t.Errorf("run list --backlog = %v, want exactly the Backlog %v", got, backlogSet)
	}
	// One row order on every surface: rank - first, then the docket, then
	// the Backlog.
	var order []string
	for _, r := range listed {
		order = append(order, r.Project+"/"+r.Run)
	}
	if len(order) < 5 || !slices.Contains(order[:2], "tele/asking") || !slices.Contains(order[:2], "tele/running") ||
		order[2] != "tele/dock-asking" || order[3] != "tele/dock-unstarted" || order[4] != "tele/dock-running" {
		t.Errorf("run list order = %v, want rank - rows, then the docket in order, then the Backlog", order)
	}
	// The marks follow the run wherever it is placed.
	for _, r := range snap.Rows {
		if r.Project+"/"+r.Run == "tele/unread" && (!r.PendingInput || r.Bucket != dash.BucketBacklog) {
			t.Errorf("unread input row = %+v, want a Backlog row with the input mark", r)
		}
	}
}

// `moe run list` prints the rank first: the docket number, "-" for a top
// row off the docket, empty for the Backlog.
func TestRunListPrintsTheRankColumn(t *testing.T) {
	placementBoard(t)
	lines := listLines(runList(t))
	got := map[string]string{}
	for _, line := range lines {
		cols := strings.Split(line, "\t")
		if len(cols) != 4 {
			t.Fatalf("line %q is not <rank> TAB <project>/<slug> TAB <workflow> TAB <note>", line)
		}
		got[cols[1]] = cols[0]
	}
	for ref, rank := range map[string]string{
		"tele/dock-asking": "1", "tele/dock-unstarted": "2", "tele/dock-running": "3",
		"tele/running": "-", "tele/asking": "-",
		"tele/parked": "", "tele/stopped": "", "tele/shipped": "",
	} {
		if r, ok := got[ref]; !ok || r != rank {
			t.Errorf("rank of %s = %q (listed %v), want %q", ref, r, ok, rank)
		}
	}
	backlog := runList(t, "--backlog")
	if strings.Contains(backlog, "tele/dock-unstarted") || !strings.Contains(backlog, "\ttele/parked\t") {
		t.Fatalf("run list --backlog:\n%s", backlog)
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"run", "list", "--all", "--backlog"}, &out, &errb); code != 2 {
		t.Fatalf("--all --backlog: exit %d %q", code, errb.String())
	}
}

// The board renders the same placement: docketed runs at their number,
// rank - runs among the undocketed rows above the entries, everything else
// open in the Backlog reading Parked, no run twice. A pushed Backlog row
// keeps its whole stage.
func TestBoardRendersThePlacement(t *testing.T) {
	root, want := placementBoard(t)
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != 200 {
		t.Fatalf("GET /: %d", rr.Code)
	}
	_, board, _ := strings.Cut(rr.Body.String(), `id="board-status"`)
	section := func(from, to string) string {
		t.Helper()
		_, rest, ok := strings.Cut(board, from)
		if !ok {
			t.Fatalf("no %q on the board:\n%s", from, board)
		}
		rest, _, _ = strings.Cut(rest, to)
		return rest
	}
	entries := section(`<ol class="rows docket-rows"`, "</ol>")
	others := section(`<ul class="rows docket-rows docket-others">`, "</ul>")
	backlog := section(`<section id="backlog"`, "</section>")
	for key, w := range want {
		if n := strings.Count(board, `href="/run/`+key+`"`); n != 1 {
			t.Errorf("%s renders %d times on the board, want once", key, n)
		}
		switch {
		case w.Rank > 0:
			if !strings.Contains(entries, fmt.Sprintf(`data-ref="%s">
      <span class="docket-pos">%d</span>`, key, w.Rank)) {
				t.Errorf("%s is not entry %d:\n%s", key, w.Rank, entries)
			}
		case w.Bucket == dash.BucketActiveRuns:
			if !strings.Contains(others, `data-docket-add="`+key+`"`) {
				t.Errorf("%s is not among the undocketed top rows:\n%s", key, others)
			}
		default:
			_, row, ok := strings.Cut(backlog, `href="/run/`+key+`"`)
			row, _, _ = strings.Cut(row, "</li>")
			if !ok {
				t.Errorf("%s is not in the Backlog:\n%s", key, backlog)
			} else if key != "tele/shipped" && !strings.Contains(row, `<span class="status-label">Parked</span>`) {
				t.Errorf("Backlog row %s does not read Parked:\n%s", key, row)
			}
		}
	}
	if !strings.Contains(others, ">–</span>") {
		t.Errorf("undocketed top rows lack the dash for a rank:\n%s", others)
	}
	_, shipped, _ := strings.Cut(backlog, `href="/run/tele/shipped"`)
	shipped, _, _ = strings.Cut(shipped, "</li>")
	if !strings.Contains(shipped, `<span class="run-stage">sdlc:awaiting merge</span>`) {
		t.Errorf("pushed Backlog row lost its whole stage:\n%s", shipped)
	}
}

// A slug the operator chose is used as typed; a taken one is refused with
// the next free slug named, from the CLI and from the conversation.
func TestTakenSlugIsRefusedWithASuggestion(t *testing.T) {
	root := captureRoot(t)
	parkedRun(t, root, "tele", "taken", "# Taken\n")
	want, err := run.NextFreeID(root, "tele", "taken")
	if err != nil {
		t.Fatal(err)
	}
	rewriteEditor(t, "# Again\n")
	head := gitLog(t, root, "-1", "--format=%H")
	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "new", "--seed", "--park", "tele/taken"}, &out, &errb); code == 0 ||
		!strings.Contains(errb.String(), "already used") || !strings.Contains(errb.String(), want) {
		t.Fatalf("CLI: exit %d %q", code, errb.String())
	}
	a := conversation.Action{Kind: "open_run", Target: "tele/taken", Arguments: contextRequest(t, parkedRunRequest{Project: "tele", Slug: "taken", Brief: "# Again\n"})}
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "taken"}
	result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(context.Background(), a, origin)
	if err != nil || result.State != "refused" || !strings.Contains(result.Detail, want) {
		t.Fatalf("open_run: %+v %v", result, err)
	}
	if gitLog(t, root, "-1", "--format=%H") != head {
		t.Fatal("a refused slug committed")
	}
	// A fresh slug is used exactly as typed: no date is added.
	rewriteEditor(t, "# Fresh\n")
	if code := Run([]string{"sdlc", "new", "--seed", "--park", "tele/fresh"}, &out, &errb); code != 0 {
		t.Fatalf("fresh: %q", errb.String())
	}
	assertParkedDoor(t, root, "tele", "fresh")
}

// The conversation's open_run door: a parked sdlc run with the brief as its
// design seed, no clone, no session, and the conversation receipt on the
// open commit. An empty brief is refused.
func TestOpenRunDoorParksASeededRun(t *testing.T) {
	root := captureRoot(t)
	catalog := mustCommandCatalog(root)
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "open"}
	a := conversation.Action{Kind: "open_run", Target: "tele/door", Arguments: contextRequest(t, parkedRunRequest{Project: "tele", Slug: "door", Brief: "# Door\n\nThe brief.\n"})}
	result, err := testTool(catalog, a.Kind).Apply(context.Background(), a, origin)
	if err != nil || result.State != "created" || result.Reference != "tele/door" {
		t.Fatalf("open_run: %+v %v", result, err)
	}
	assertParkedDoor(t, root, "tele", "door", "MoE-Conversation: c", "MoE-Conversation-Action: t/open", "MoE-Kind: open")
	if got, _ := boardBucket(t, root, "tele", "door"); got != dash.BucketBacklog {
		t.Fatalf("door run bucket = %v", got)
	}
	empty := conversation.Action{Kind: "open_run", Target: "tele/blank", Arguments: contextRequest(t, parkedRunRequest{Project: "tele", Slug: "blank", Brief: "  \n"})}
	origin.Action = "blank"
	if result, err := testTool(catalog, empty.Kind).Apply(context.Background(), empty, origin); err != nil || result.State != "refused" {
		t.Fatalf("empty brief: %+v %v", result, err)
	}
}

// The CLI capture door: `sdlc new --seed --park`.
func TestSDLCNewSeedParkDoor(t *testing.T) {
	root := captureRoot(t)
	rewriteEditor(t, "# Door\n\nThe brief.\n")
	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "new", "--seed", "--park", "tele/door"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d %q", code, errb.String())
	}
	assertParkedDoor(t, root, "tele", "door", "MoE-Kind: open")
}

// A never-started sdlc run has no clone; closing it from the CLI closes it.
func TestCloseNeverStartedRunWithNoClone(t *testing.T) {
	root := captureRoot(t)
	parkedRun(t, root, "tele", "drop-me", "# Drop me\n")
	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/drop-me"}, &out, &errb); code != 0 {
		t.Fatalf("close exit %d %q", code, errb.String())
	}
	if md := mustLoad(t, root, "tele", "drop-me"); md.Status != run.StatusClosed {
		t.Fatalf("status %s", md.Status)
	}
	if got, _ := boardBucket(t, root, "tele", "drop-me"); got != dash.BucketCompletedRuns {
		t.Fatalf("closed run bucket = %v", got)
	}
}

// A converted idea keeps `documents.idea` out of run.json, but a run whose
// run.json still names it (an older convert, a hand edit) trips nothing:
// Next, the board and close all read it as an sdlc run.
func TestStaleIdeaDocumentOnSDLCRunTripsNothing(t *testing.T) {
	root := captureRoot(t)
	parkedRun(t, root, "tele", "converted", "# Converted\n")
	md := mustLoad(t, root, "tele", "converted")
	if md.Documents == nil {
		md.Documents = map[string]*run.Document{}
	}
	md.Documents[dash.IdeaDocID] = &run.Document{Session: "abc"}
	saveCommittedMetadata(t, root, md)
	md = mustLoad(t, root, "tele", "converted")
	wf, err := LookupWorkflow(sdlcWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	if next, kind, err := wf.Next(root, md); err != nil || kind != NextKindStage || next != "design" {
		t.Fatalf("Next = %q %v %v", next, kind, err)
	}
	if got, _ := boardBucket(t, root, "tele", "converted"); got != dash.BucketBacklog {
		t.Fatalf("bucket = %v", got)
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/converted"}, &out, &errb); code != 0 {
		t.Fatalf("close exit %d %q", code, errb.String())
	}
}

// A brief edit is an operator touch and not a work turn: it releases a
// design gate park the way a note does, and the latest design turn stays
// the one that parked.
func TestBriefEditReleasesADesignGatePark(t *testing.T) {
	root := spawnFixture(t)
	groomFixture(t, root, "parked")
	docketRuns(t, root, "moe/parked")
	commitDesignTurn(t, root, "moe", "parked", blockedDesignGate("Waiting."), time.Now().Add(-time.Hour))
	if w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/parked\n"), nil); w.Picked() != nil {
		t.Fatalf("the park did not hold: %+v", w.Items)
	}
	turn, _, err := run.LatestWorkTurnSHA(root, "moe", "parked", "design")
	if err != nil || turn == "" {
		t.Fatalf("design turn: %q %v", turn, err)
	}
	if err := runopen.EditCanvas(root, "moe", "parked", runopen.Edit{Workflow: sdlcWorkflow,
		Body: blockedDesignGate("Try the narrower scope."), FirstStage: firstStageCanvas(root)}); err != nil {
		t.Fatal(err)
	}
	if body := gitLog(t, root, "-1", "--format=%B"); strings.Contains(body, "MoE-Kind:") || !strings.Contains(body, "MoE-Document: design") {
		t.Fatalf("edit commit:\n%s", body)
	}
	if after, _, err := run.LatestWorkTurnSHA(root, "moe", "parked", "design"); err != nil || after != turn {
		t.Fatalf("the edit moved the latest work turn: %q -> %q %v", turn, after, err)
	}
	if w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/parked\n"), nil); w.Picked() == nil {
		t.Fatalf("a brief edit did not release the park: %+v", w.Items)
	}
}

// ideaWord matches "idea" as a word, not inside another one.
var ideaWord = regexp.MustCompile(`(?i)\bideas?\b`)

// No operator-facing command text says "idea": command and group
// summaries, the top-level and every group's usage, and every
// conversation tool's name and description.
func TestOperatorFacingTextSaysNoIdea(t *testing.T) {
	var texts []string
	for name, cmd := range commands {
		if cmd.Hidden {
			continue
		}
		texts = append(texts, name+": "+cmd.Summary)
		if g, ok := groups[name]; ok {
			texts = append(texts, name+" group: "+g.Summary)
			for leaf, sub := range g.commands {
				if !sub.Hidden {
					texts = append(texts, name+" "+leaf+": "+sub.Summary)
				}
			}
			var out, errb bytes.Buffer
			g.printUsage(&out)
			texts = append(texts, name+" usage: "+out.String()+errb.String())
		}
	}
	var out, errb bytes.Buffer
	Run(nil, &out, &errb)
	for _, line := range strings.Split(out.String()+errb.String(), "\n") {
		texts = append(texts, "usage: "+line)
	}
	for _, tool := range mustCommandCatalog(t.TempDir()) {
		texts = append(texts, "tool "+tool.Definition.Name+": "+tool.Definition.Description)
		for prop := range tool.Definition.InputSchema.Properties {
			texts = append(texts, "tool "+tool.Definition.Name+" property: "+prop)
		}
	}
	for _, text := range texts {
		if ideaWord.MatchString(text) {
			t.Errorf("operator-facing text says idea: %q", text)
		}
	}
}

// pastDesign takes an in-progress sdlc run past its design at when: a
// ready design turn and its advance marker. A run past design is Active,
// never Backlog, whatever else holds.
func pastDesign(t *testing.T, root, projectID, slug string, when time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, run.ContentPath(projectID, slug, "design"))), 0o755); err != nil {
		t.Fatal(err)
	}
	commitDesignTurn(t, root, projectID, slug, readyDesign, when)
	md := mustLoad(t, root, projectID, slug)
	atTime(t, when, func() {
		if err := commitAdvance(root, md, "design"); err != nil {
			t.Fatal(err)
		}
	})
}

// backlogTitles reads the brief heading of a run Place puts in the Backlog
// and of no other: a docketed, owned or asking run is skipped although its
// canvas has a heading, and a parked run with no heading or no canvas has
// no entry.
func TestBacklogTitlesReadOnlyTheBacklog(t *testing.T) {
	root := captureRoot(t)
	for _, slug := range []string{"parked", "docketed", "owned", "asking"} {
		parkedRun(t, root, "tele", slug, "# Brief of "+slug+"\n\nBody.\n")
	}
	parkedRun(t, root, "tele", "headless", "No heading here.\n")
	parkedRun(t, root, "tele", "gone", "# Gone\n")
	if err := os.Remove(filepath.Join(root, run.ContentPath("tele", "gone", "design"))); err != nil {
		t.Fatal(err)
	}
	mds, err := run.Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	got := backlogTitles(root, mds, []string{"tele/docketed"},
		map[string]bool{"tele/owned": true}, map[string]bool{"tele/asking": true})
	want := map[string]string{"tele/parked": "Brief of parked"}
	if len(got) != len(want) || got["tele/parked"] != want["tele/parked"] {
		t.Fatalf("backlogTitles = %v, want %v", got, want)
	}
}

// The gathered board gives the title to its Backlog rows only, and
// `run list --backlog` prints it after the stage.
func TestBacklogRowsShowTheBriefHeading(t *testing.T) {
	root, want := placementBoard(t)
	for _, r := range gatherBoard(t, root, DashFilter{}).Rows {
		key := r.Project + "/" + r.Run
		w, ok := want[key]
		if !ok || !strings.HasPrefix(key, "tele/") {
			continue
		}
		switch {
		case w.Bucket != dash.BucketBacklog && r.Title != "":
			t.Errorf("top row %s carries title %q (note %q)", key, r.Title, r.Note)
		case key == "tele/parked" && (r.Title != "parked" || r.Detail != "parked"):
			t.Errorf("parked row = title %q detail %q", r.Title, r.Detail)
		case key == "tele/unread" && r.Note != "sdlc:design · unread · input":
			t.Errorf("unread row note = %q", r.Note)
		}
	}
	var parked string
	for _, line := range listLines(runList(t, "--backlog")) {
		if strings.Contains(line, "\ttele/parked\t") {
			parked = line
		}
	}
	if !strings.HasSuffix(parked, "\tsdlc:design · parked") {
		t.Fatalf("run list --backlog line for tele/parked = %q", parked)
	}
	if top := runList(t); !strings.Contains(top, "\ttele/dock-unstarted\tsdlc\tsdlc:design\n") {
		t.Fatalf("docketed row changed:\n%s", top)
	}
}

// The Board's Backlog row shows the title, escaped, in its note, and
// search finds the parked run by a word only its title holds.
func TestBoardAndSearchShowTheBriefHeading(t *testing.T) {
	root := captureRoot(t)
	parkedRun(t, root, "tele", "plain-slug", "# Teach the <b>zebrafish</b> parser\n\nBody.\n")
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		t.Helper()
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != 200 {
			t.Fatalf("GET %s: %d", path, rr.Code)
		}
		return rr.Body.String()
	}
	_, backlog, ok := strings.Cut(get("/"), `<section id="backlog"`)
	backlog, _, _ = strings.Cut(backlog, "</section>")
	_, row, _ := strings.Cut(backlog, `href="/run/tele/plain-slug"`)
	row, _, _ = strings.Cut(row, "</li>")
	const escaped = "Teach the &lt;b&gt;zebrafish&lt;/b&gt; parser"
	if !ok || !strings.Contains(row, `<span class="note">`+escaped+`</span>`) || strings.Contains(row, "<b>") {
		t.Fatalf("Backlog row lacks its escaped title:\n%s", row)
	}
	search := get("/search?q=zebrafish")
	if !strings.Contains(search, `href="/run/tele/plain-slug"`) || strings.Contains(search, "<b>zebrafish") {
		t.Fatalf("search for a title word misses the run:\n%s", search)
	}
}
