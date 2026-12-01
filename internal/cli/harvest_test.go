package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// runStatus reads a run's on-disk status straight from run.json so a
// harvest test can prove the status flip never happened.
func runStatus(t *testing.T, root, projectID, runID string) string {
	t.Helper()
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		t.Fatalf("load run %s/%s: %v", projectID, runID, err)
	}
	return md.Status
}

// TestHarvestCommandRegistered confirms the verb landed in every
// workflow group that can host an agent session — the capture
// workflows included, since `edit --chat` lets a session file captures
// on a run whose close deliberately skips harvest.
func TestHarvestCommandRegistered(t *testing.T) {
	for _, wf := range []string{"sdlc", "chat", "idea", "intent"} {
		g, ok := groups[wf]
		if !ok {
			t.Fatalf("group %q not registered", wf)
		}
		if g.Lookup("harvest") == nil {
			t.Errorf("%s: expected a harvest subcommand", wf)
		}
	}
}

// TestHarvestArgKindPerWorkflow pins the completion token kind: the
// capture workflows have their own candidate sources, and
// argProjectRun deliberately excludes their runs — so wiring them to it
// would leave `moe idea harvest <tab>` offering nothing.
func TestHarvestArgKindPerWorkflow(t *testing.T) {
	cases := map[string]argKind{
		"sdlc":              argProjectRun,
		dash.IdeaWorkflow:   argIdea,
		dash.IntentWorkflow: argIntent,
	}
	for wf, want := range cases {
		if got := harvestCommand(wf).argKind; got != want {
			t.Errorf("%s harvest argKind = %v, want %v", wf, got, want)
		}
	}
}

// TestHarvestFreshEntries is the happy path: fresh `- [ ]` entries fan
// out into ideas, the lines flip to `- [x]`, followups.md commits, and
// the run's status is left untouched.
func TestHarvestFreshEntries(t *testing.T) {
	root := seedCloseFixture(t, "tele", "ship-it", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	writeFollowups(t, root, "tele", "ship-it", strings.Join([]string{
		"# Follow-ups",
		"",
		"- [ ] `cleanup-foo` — Clean up foo helper",
		"- [ ] `chase-zlib` — Chase the zlib upgrade",
		"",
	}, "\n"))

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "harvest", "tele/ship-it"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "harvested sdlc tele/ship-it") {
		t.Fatalf("missing harvest confirmation: %q", out.String())
	}

	for _, slug := range []string{"cleanup-foo", "chase-zlib"} {
		if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", slug, "run.json")); err != nil {
			t.Fatalf("expected idea %s: %v", slug, err)
		}
	}

	got := readFollowups(t, root, "tele", "ship-it")
	for _, want := range []string{
		"- [x] `cleanup-foo` — Clean up foo helper",
		"- [x] `chase-zlib` — Chase the zlib upgrade",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in followups.md after harvest:\n%s", want, got)
		}
	}

	// The rewritten file rides a harvest commit, and run.json status is
	// untouched — harvest does not flip the run.
	head := gitLog(t, root, "-1", "--format=%s%n%b")
	if !strings.Contains(head, "Harvest tele/ship-it") {
		t.Fatalf("HEAD is not the harvest commit:\n%s", head)
	}
	for _, want := range []string{"MoE-Run: ship-it", "MoE-Project: tele", "MoE-Workflow: sdlc"} {
		if !strings.Contains(head, want) {
			t.Fatalf("harvest commit missing trailer %q:\n%s", want, head)
		}
	}
	if st := runStatus(t, root, "tele", "ship-it"); st != run.StatusInProgress {
		t.Fatalf("harvest must not flip run status, got %q", st)
	}
}

// TestHarvestIsIdempotent proves a re-run over an already-harvested
// (all-`[x]`) file is a clean no-op: no error, no new commit.
func TestHarvestIsIdempotent(t *testing.T) {
	root := seedCloseFixture(t, "tele", "ship-it", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	writeFollowups(t, root, "tele", "ship-it", "- [ ] `cleanup-foo` — Clean up foo helper\n")

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "harvest", "tele/ship-it"}, &out, &errb); code != 0 {
		t.Fatalf("first harvest: exit=%d stderr=%q", code, errb.String())
	}
	afterFirst := gitLog(t, root, "-1", "--format=%H")

	out.Reset()
	errb.Reset()
	if code := Run([]string{"sdlc", "harvest", "tele/ship-it"}, &out, &errb); code != 0 {
		t.Fatalf("second harvest: exit=%d stderr=%q", code, errb.String())
	}
	if afterSecond := gitLog(t, root, "-1", "--format=%H"); afterSecond != afterFirst {
		t.Fatalf("idempotent re-run created a commit:\nfirst=%s second=%s", afterFirst, afterSecond)
	}
}

// TestHarvestOnClosedRun is the reported scenario: a stage re-run
// regenerates followups.md on an already-closed run; close refuses
// (terminal), but harvest still fans the entries out.
func TestHarvestOnClosedRun(t *testing.T) {
	root := seedCloseFixture(t, "tele", "ship-it", "sdlc", run.StatusClosed)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	writeFollowups(t, root, "tele", "ship-it", "- [ ] `late-idea` — Regenerated after close\n")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "harvest", "tele/ship-it"}, &out, &errb)
	if code != 0 {
		t.Fatalf("harvest on closed run should succeed, exit=%d stderr=%q", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", "late-idea", "run.json")); err != nil {
		t.Fatalf("expected idea harvested from closed run: %v", err)
	}
	if st := runStatus(t, root, "tele", "ship-it"); st != run.StatusClosed {
		t.Fatalf("harvest must leave closed status intact, got %q", st)
	}
}

// TestHarvestRejectsStrayContent proves the close-time backstop surfaces
// identically through the harvest verb.
func TestHarvestRejectsStrayContent(t *testing.T) {
	root := seedCloseFixture(t, "tele", "ship-it", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	writeFollowups(t, root, "tele", "ship-it", "- clean up foo without a checkbox\n")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "harvest", "tele/ship-it"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero on stray content, stdout=%q", out.String())
	}
	if !strings.Contains(errb.String(), "has content but no") {
		t.Fatalf("expected stray-content error, got: %q", errb.String())
	}
}

// TestHarvestRejectsWrongWorkflow guards the workflow match: a sdlc run
// can't be harvested through another workflow's verb.
func TestHarvestRejectsWrongWorkflow(t *testing.T) {
	root := seedCloseFixture(t, "tele", "ship-it", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"chat", "harvest", "tele/ship-it"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected refusal harvesting a sdlc run as chat, stdout=%q", out.String())
	}
	if !strings.Contains(errb.String(), "is a sdlc run, not chat") {
		t.Fatalf("expected wrong-workflow error, got: %q", errb.String())
	}
}

// TestHarvestPromotesLore is the gap the verb shipped with: lore was
// left out with a note that a separate verb could cover it if it ever
// bit. A conversational session that stranded a lore entry alongside
// its followups is that bite — so the one verb fans out both, in
// enterTerminal's order and with its staging (the promoted lore/ file
// rides the same commit as the rewritten scratch files).
func TestHarvestPromotesLore(t *testing.T) {
	root := seedCloseFixture(t, "tele", "ship-it", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	writeFollowups(t, root, "tele", "ship-it", "- [ ] `chase-zlib` — Chase the zlib upgrade\n")
	writeLoreFeedback(t, root, "tele", "ship-it", strings.Join([]string{
		"- [ ] `sandbox-pid-hidden` — A sandbox pid check false-negatives",
		"",
		"  applies-when: code decides liveness from a recorded pid inside a sandbox",
		"",
		"  A stage sandbox gets its own PID namespace.",
		"",
	}, "\n"))

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "harvest", "tele/ship-it"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}

	if entry := readLoreEntry(t, root, "sandbox-pid-hidden"); !strings.Contains(entry, "own PID namespace") {
		t.Fatalf("promoted lore entry missing its body:\n%s", entry)
	}
	if got := readLoreFeedback(t, root, "tele", "ship-it"); !strings.Contains(got, "- [x] `sandbox-pid-hidden`") {
		t.Fatalf("lore entry not marked harvested:\n%s", got)
	}
	// Both scratch files and the promoted lore file ride one commit —
	// which is also what leaves the tree clean for a later close.
	if st := gittest.Output(t, root, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Fatalf("harvest left the tree dirty:\n%s", st)
	}
	files := gitLog(t, root, "-1", "--name-only", "--format=")
	for _, want := range []string{
		"projects/tele/runs/ship-it/followups.md",
		"projects/tele/runs/ship-it/feedback/lore.md",
		"lore/sandbox-pid-hidden.md",
	} {
		if !strings.Contains(files, want) {
			t.Errorf("harvest commit missing %s:\n%s", want, files)
		}
	}
}

// TestHarvestLoreIsIdempotent: a second pass over an all-`[x]` lore
// file is a clean no-op. Session-end harvest reruns on every session
// exit, so "nothing new" has to cost nothing — no error, no commit, no
// re-promoted entry.
func TestHarvestLoreIsIdempotent(t *testing.T) {
	root := seedCloseFixture(t, "tele", "ship-it", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	writeLoreFeedback(t, root, "tele", "ship-it", strings.Join([]string{
		"- [ ] `one-fact` — One portable fact",
		"",
		"  applies-when: always",
		"",
		"  The body.",
		"",
	}, "\n"))

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "harvest", "tele/ship-it"}, &out, &errb); code != 0 {
		t.Fatalf("first harvest: exit=%d stderr=%q", code, errb.String())
	}
	afterFirst := gitLog(t, root, "-1", "--format=%H")

	out.Reset()
	errb.Reset()
	if code := Run([]string{"sdlc", "harvest", "tele/ship-it"}, &out, &errb); code != 0 {
		t.Fatalf("second harvest: exit=%d stderr=%q", code, errb.String())
	}
	if afterSecond := gitLog(t, root, "-1", "--format=%H"); afterSecond != afterFirst {
		t.Fatalf("idempotent re-run created a commit:\nfirst=%s second=%s", afterFirst, afterSecond)
	}
}

// TestHarvestAcceptsCaptureRuns: the idea refusal the verb shipped with
// ("the run *is* the capture") died with `idea edit --chat`. A capture
// run's close never harvests, so a refusal here would leave a session's
// captures with no path out at all.
func TestHarvestAcceptsCaptureRuns(t *testing.T) {
	for _, wf := range []string{dash.IdeaWorkflow, dash.IntentWorkflow} {
		t.Run(wf, func(t *testing.T) {
			root := seedCloseFixture(t, "tele", "sharpen-me", wf, run.StatusInProgress)
			t.Setenv("MOE_HOME", root)
			t.Setenv("NO_COLOR", "1")

			writeFollowups(t, root, "tele", "sharpen-me", "- [ ] `spotted-this` — Spotted mid-conversation\n")

			var out, errb bytes.Buffer
			if code := Run([]string{wf, "harvest", "tele/sharpen-me"}, &out, &errb); code != 0 {
				t.Fatalf("exit=%d stderr=%q", code, errb.String())
			}
			if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", "spotted-this", "run.json")); err != nil {
				t.Fatalf("expected the capture run's followup to fan out: %v", err)
			}
		})
	}
}

func TestRegisteredHarvestReportsErrorAfterEarlierExtraction(t *testing.T) {
	root := conversationContextFixture(t)
	blocked := run.ContentPath("tele", "second", "idea")
	gittest.WriteAndCommit(t, root, ".gitattributes", blocked+" filter=recode\n", "Protect the second followup destination")
	gittest.Run(t, root, "config", "filter.recode.clean", "sed s/Second/Rewritten/")
	rel := run.FollowupsPath("tele", "work")
	writeFile(t, filepath.Join(root, rel), "- [ ] `first` — First\n- [ ] `second` — Second\n")
	a := conversation.Action{Kind: "sdlc_harvest", Target: "tele/work", Arguments: contextRequest(t, runTargetRequest{"tele", "work"})}
	tool := testTool(mustCommandCatalog(root), a.Kind)
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: "partial"}
	got, err := tool.Apply(t.Context(), a, origin)
	var changed *journal.Refusal
	if !errors.As(err, &changed) || changed.Path != blocked || !errors.Is(err, errHarvestProgressUncertain) || refusal.Is(err) || got.State != "" {
		t.Fatalf("partial extraction: %+v %v", got, err)
	}
	if got := gittest.Output(t, root, "show", "HEAD:"+rel); !strings.Contains(got, "- [x] `first`") || !strings.Contains(got, "- [ ] `second`") {
		t.Fatalf("partial progress record: %s", got)
	}
	first := mustLoad(t, root, "tele", "first")
	if first.Workflow != "idea" {
		t.Fatalf("unexpected effect: %+v", first)
	}
	head := gittest.HeadSHA(t, root)
	if got, err := tool.Recover(t.Context(), a, origin); err != nil || got.State != "unknown" || gittest.HeadSHA(t, root) != head {
		t.Fatalf("partial harvest recovery: %+v %v", got, err)
	}
	gittest.Run(t, root, "config", "--unset", "filter.recode.clean")
	origin.Action = "fresh"
	if got, err := tool.Apply(t.Context(), a, origin); err != nil || got.State != "harvested" {
		t.Fatalf("retry after repair: %+v %v", got, err)
	}
	if runs, err := run.Scan(root); err != nil || len(runs) != 3 {
		t.Fatalf("retry should create only the remaining idea: %+v %v", runs, err)
	}
	t.Log("a refused child conversion retained earlier harvest progress and recovery did not replay it")
}

func TestRegisteredHarvestRefusalBeforeAnyExtraction(t *testing.T) {
	for _, tc := range []struct {
		workflow, first, reason string
		conversion              bool
	}{
		{"sdlc", "absent/first", "project absent not registered", false},
		{"sdlc", "first", "Git would convert", true},
		{"idea", "absent/first", "project absent not registered", false},
		{"intent", "absent/first", "project absent not registered", false},
		{"chat", "absent/first", "project absent not registered", false},
	} {
		t.Run(tc.workflow+"/"+tc.first, func(t *testing.T) {
			root := conversationContextFixture(t)
			source := "work"
			if tc.workflow != "sdlc" {
				source = "source"
				if _, err := runopen.Open(root, "tele", run.Options{ID: source, Workflow: tc.workflow}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.conversion {
				dst := run.ContentPath("tele", "first", "idea")
				gittest.WriteAndCommit(t, root, ".gitattributes", dst+" filter=recode\n", "Protect first destination")
				gittest.Run(t, root, "config", "filter.recode.clean", "sed s/First/Rewritten/")
			}
			const repaired = "- [ ] `first` — First\n"
			body := "- [ ] `" + tc.first + "` — First\n"
			path := filepath.Join(root, run.FollowupsPath("tele", source))
			writeFile(t, path, body)

			a := conversation.Action{Kind: tc.workflow + "_harvest", ID: "blocked", Target: "tele/" + source,
				Arguments: contextRequest(t, runTargetRequest{"tele", source})}
			origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: a.ID}
			head := gittest.HeadSHA(t, root)
			tool := testTool(mustCommandCatalog(root), a.Kind)
			direct, err := tool.Apply(t.Context(), a, origin)
			if err != nil || direct.State != "refused" || !strings.Contains(direct.Detail, tc.reason) || gittest.HeadSHA(t, root) != head {
				t.Fatalf("first filing: %+v %v", direct, err)
			}
			c, entered, _ := captureRecoveryCoordinator(t, root)
			_, x, message := submitCaptureRecoveryTurn(t, c, entered)
			a.MessageID = message
			if got, err := c.Do(t.Context(), x.Generation, a); err != nil || got != direct {
				t.Fatalf("coordinator refusal: %+v %v", got, err)
			}
			if kept, err := os.ReadFile(path); err != nil || string(kept) != body {
				t.Fatalf("filing after refusal: %q %v", kept, err)
			}
			if _, err := run.Load(root, "tele", "first"); !errors.Is(err, run.ErrRunNotFound) {
				t.Fatalf("child exists after refusal: %v", err)
			}
			read := conversation.ReadToolRequest{Generation: x.Generation, Name: "project_ship", Arguments: contextRequest(t, projectRequest{"tele"})}
			if route, err := c.ReadTool(t.Context(), read); err != nil || route != project.ShipPR {
				t.Fatalf("read in the same generation: %+v %v", route, err)
			}
			if tc.conversion {
				gittest.Run(t, root, "config", "--unset", "filter.recode.clean")
			} else {
				writeFile(t, path, repaired)
			}
			if replayed, err := c.Do(t.Context(), x.Generation, a); err != nil || replayed != direct {
				t.Fatalf("replay after repair: %+v %v", replayed, err)
			}
			a.ID = "fresh"
			if got, err := c.Do(t.Context(), x.Generation, a); err != nil || got.State != "harvested" {
				t.Fatalf("fresh harvest after repair: %+v %v", got, err)
			}
			if md := mustLoad(t, root, "tele", "first"); md.Workflow != dash.IdeaWorkflow {
				t.Fatalf("unexpected child: %+v", md)
			}
		})
	}
}

func TestRegisteredHarvestTracksProgressAcrossScratchFiles(t *testing.T) {
	for _, earlier := range []string{"checked filing", "followup", "lore"} {
		t.Run(earlier, func(t *testing.T) {
			root := conversationContextFixture(t)
			followups := run.FollowupsPath("tele", "work")
			lore := run.FeedbackPath("tele", "work", "lore")
			switch earlier {
			case "checked filing":
				writeFile(t, filepath.Join(root, followups), "- [x] `first` — Already harvested\n")
			case "followup":
				writeFile(t, filepath.Join(root, followups), "- [ ] `first` — First\n")
			case "lore":
				writeFile(t, filepath.Join(root, lore), "- [ ] `first` — First\n\n    applies-when: A harvest probe needs an earlier effect.\n\n    An earlier effect remains available on retry.\n")
			}
			twin := run.FeedbackPath("tele", "work", "twin")
			writeFile(t, filepath.Join(root, twin), "- [ ] `second` — Second\n")
			blocked := run.ContentPath("tele", "second", "idea")
			gittest.WriteAndCommit(t, root, ".gitattributes", blocked+" filter=recode\n", "Protect twin observation destination")
			gittest.Run(t, root, "config", "filter.recode.clean", "sed s/Second/Rewritten/")
			a := conversation.Action{Kind: "sdlc_harvest", Target: "tele/work", Arguments: contextRequest(t, runTargetRequest{"tele", "work"})}
			origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: "across-files"}
			tool := testTool(mustCommandCatalog(root), a.Kind)
			got, err := tool.Apply(t.Context(), a, origin)
			if earlier == "checked filing" {
				if err != nil || got.State != "refused" || !strings.Contains(got.Detail, blocked) {
					t.Fatalf("twin filing was the first write: %+v %v", got, err)
				}
			} else {
				var changed *journal.Refusal
				if got.State != "" || !errors.Is(err, errHarvestProgressUncertain) || !errors.As(err, &changed) || changed.Path != blocked || refusal.Is(err) {
					t.Fatalf("refusal after %s: %+v %v", earlier, got, err)
				}
				path := followups
				if earlier == "lore" {
					path = lore
					if _, err := os.Stat(filepath.Join(root, "lore", "first.md")); err != nil {
						t.Fatalf("earlier lore entry missing: %v", err)
					}
				} else {
					mustLoad(t, root, "tele", "first")
				}
				if body, err := os.ReadFile(filepath.Join(root, path)); err != nil || !strings.Contains(string(body), "- [x] `first`") {
					t.Fatalf("earlier mark: %q %v", body, err)
				}
			}
			gittest.Run(t, root, "config", "--unset", "filter.recode.clean")
			origin.Action = "fresh"
			if got, err := tool.Apply(t.Context(), a, origin); err != nil || got.State != "harvested" {
				t.Fatalf("retry the twin filing: %+v %v", got, err)
			}
			if md := mustLoad(t, root, "tele", "second"); md.Workflow != dash.IdeaWorkflow {
				t.Fatalf("unexpected twin followup: %+v", md)
			}
		})
	}
}

func TestRegisteredHarvestTracksRootProjectBootstrap(t *testing.T) {
	root := conversationContextFixture(t)
	path := filepath.Join(root, run.FollowupsPath("tele", "work"))
	writeFile(t, path, "- [ ] `_cabinet/first` — First\n- [ ] `absent/second` — Second\n")
	a := conversation.Action{Kind: "sdlc_harvest", Target: "tele/work", Arguments: contextRequest(t, runTargetRequest{"tele", "work"})}
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: "root-bootstrap"}
	tool := testTool(mustCommandCatalog(root), a.Kind)
	if got, err := tool.Apply(t.Context(), a, origin); got.State != "" || !errors.Is(err, errHarvestProgressUncertain) || !strings.Contains(err.Error(), "project absent not registered") {
		t.Fatalf("validation after bootstrap: %+v %v", got, err)
	}
	if got := gittest.Output(t, root, "log", "-1", "--format=%s"); got != "Create root project "+project.RootID {
		t.Fatalf("root bootstrap was not recorded: %q", got)
	}
	if _, err := run.Load(root, project.RootID, "first"); !errors.Is(err, run.ErrRunNotFound) {
		t.Fatalf("validation should precede idea creation: %v", err)
	}
	origin.Action = "with-root-present"
	if got, err := tool.Apply(t.Context(), a, origin); err != nil || got.State != "refused" || !strings.Contains(got.Detail, "project absent not registered") {
		t.Fatalf("validation with root already created: %+v %v", got, err)
	}
}
