package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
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

// Backlog is derived: an in-progress sdlc run is a Backlog row while its
// design is unsettled, no session is open, no invocation owns it and it
// is not awaiting an answer. Any of those, or a design that advanced,
// makes it Active. An open idea from before ideas became runs is a
// Backlog row that names the conversion.
func TestBacklogIsDerivedFromRunState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string)
		want  dash.Bucket
	}{
		{"unstarted", func(*testing.T, string) {}, dash.BucketBacklog},
		{"edited brief", func(t *testing.T, root string) {
			if err := runopen.EditCanvas(root, "tele", "x", runopen.Edit{Workflow: sdlcWorkflow, Body: "# X\n\nSharper.\n", FirstStage: firstStageCanvas(root)}); err != nil {
				t.Fatal(err)
			}
		}, dash.BucketBacklog},
		{"session open", func(t *testing.T, root string) {
			s, err := session.Open(root, "tele", "x", "design")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Abandon(s) })
		}, dash.BucketActiveRuns},
		{"owned", func(t *testing.T, root string) {
			h, err := runowner.Acquire(root, "tele", "x")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { h.Release() })
		}, dash.BucketActiveRuns},
		{"awaiting answer", func(t *testing.T, root string) {
			if _, err := input.Ask(root, "tele", "x", "tele/x", "Which store?", ""); err != nil {
				t.Fatal(err)
			}
		}, dash.BucketActiveRuns},
		{"past design", func(t *testing.T, root string) {
			commitWorkTurn(t, root, "tele", "x", "# X\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n")
			if err := runopen.MarkAdvanced(root, "tele", "x", "design"); err != nil {
				t.Fatal(err)
			}
		}, dash.BucketActiveRuns},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := captureRoot(t)
			parkedRun(t, root, "tele", "x", "# X\n")
			tc.setup(t, root)
			if got, note := boardBucket(t, root, "tele", "x"); got != tc.want {
				t.Fatalf("bucket = %v (%q), want %v", got, note, tc.want)
			}
		})
	}

	t.Run("unconverted idea", func(t *testing.T) {
		root := captureRoot(t)
		seedOpenIdea(t, root, "tele", "old", run.StatusInProgress)
		got, note := boardBucket(t, root, "tele", "old")
		if got != dash.BucketBacklog || !strings.Contains(note, "moe idea convert") {
			t.Fatalf("unconverted idea = %v %q", got, note)
		}
	})
}

// A docketed run nobody has started is the machine's work: `run list`
// shows it with the active runs and `run list --backlog` leaves it out.
func TestRunListBacklogExcludesDocketedRuns(t *testing.T) {
	root := captureRoot(t)
	parkedRun(t, root, "tele", "queued", "# Queued\n")
	parkedRun(t, root, "tele", "waiting", "# Waiting\n")
	docketRuns(t, root, "tele/queued")
	backlog := runList(t, "--backlog")
	if !strings.Contains(backlog, "tele/waiting") || strings.Contains(backlog, "tele/queued") {
		t.Fatalf("run list --backlog:\n%s", backlog)
	}
	all := listLines(runList(t))
	if len(all) != 2 || !strings.HasPrefix(all[0], "tele/queued") {
		t.Fatalf("run list should list the docketed run first, with the active runs:\n%s", strings.Join(all, "\n"))
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"run", "list", "--all", "--backlog"}, &out, &errb); code != 2 {
		t.Fatalf("--all --backlog: exit %d %q", code, errb.String())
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

// No operator-facing command text says "idea" outside the `idea convert`
// group that turns old ideas into runs: command and group summaries, the
// top-level and every group's usage, and every conversation tool's name
// and description.
func TestOperatorFacingTextSaysNoIdea(t *testing.T) {
	var texts []string
	for name, cmd := range commands {
		if name == dash.IdeaWorkflow || cmd.Hidden {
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
		if !strings.HasPrefix(strings.TrimSpace(line), "idea") {
			texts = append(texts, "usage: "+line)
		}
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
