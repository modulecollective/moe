package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestCaptureReadPinsTheRevisionToReturnedBytes(t *testing.T) {
	root := conversationContextFixture(t)
	const old = "# Idea\n\nOld body without final newline."
	const newer = "# Idea\n\nSave that arrived during the read.\n"
	if _, err := runopen.Open(root, "tele", run.Options{ID: "idea", Workflow: "idea", SeedDocs: map[string]string{"idea": old}}); err != nil {
		t.Fatal(err)
	}
	rel := run.ContentPath("tele", "idea", "idea")
	path := filepath.Join(root, rel)
	got, err := readWorkflowCanvas(root, "idea", canvasReadRequest{"tele", "idea", "idea"})
	if err != nil || got.Body != old || got.Revision != documentRevision([]byte(old)) {
		t.Fatalf("canvas and revision: %+v %v", got, err)
	}
	head := gittest.WriteAndCommit(t, root, rel, newer, "Save a concurrent idea edit")
	a := conversation.Action{Kind: "idea_edit", Target: "tele/idea",
		Arguments: contextRequest(t, captureEditRequest{"tele", "idea", got.Revision, "# Idea\n\nStale edit.\n"})}
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "message", Action: "edit"}
	result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(t.Context(), a, origin)
	if err != nil || result.State != "refused" || gittest.HeadSHA(t, root) != head {
		t.Fatalf("old revision changed the journal: %+v %v", result, err)
	}
	if saved, err := os.ReadFile(path); err != nil || string(saved) != newer {
		t.Fatalf("concurrent save was lost: %q %v", saved, err)
	}
}

func TestRegisteredCanvasRejectsLinksAndSpecialFiles(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	if _, err := runopen.Open(root, "tele", run.Options{ID: "aim", Workflow: "intent", SeedDocs: map[string]string{"intent": "# Aim\n"}}); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	writeFile(t, outside, "external content")
	for _, tc := range []struct {
		tool, workflow, slug, stage, path string
	}{
		{"sdlc_cat", "sdlc", "work", "design", run.ContentPath("tele", "work", "design")},
		{"sdlc_cat", "sdlc", "work", "build", run.ContentFilePath("tele", "work", "build", "code.md")},
		{"intent_cat", "intent", "aim", "intent", filepath.Join(run.Dir("tele", "aim"), "status.md")},
	} {
		t.Run(tc.path, func(t *testing.T) {
			checkout := root
			if tc.workflow == "sdlc" {
				live, err := session.Open(root, "tele", tc.slug, tc.stage)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := session.Abandon(live); err != nil {
						t.Error(err)
					}
				})
				checkout = live.WorktreePath
			}
			path := filepath.Join(checkout, tc.path)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(path)
			request := canvasReadRequest{"tele", tc.slug, tc.stage}
			for name, create := range map[string]func() error{
				"symlink": func() error { return os.Symlink(outside, path) },
				"fifo":    func() error { return syscall.Mkfifo(path, 0o600) },
			} {
				t.Run(name, func(t *testing.T) {
					if err := create(); err != nil {
						t.Fatal(err)
					}
					defer os.Remove(path)
					done := make(chan error, 1)
					go func() {
						_, err := testCatalogRead(root, tc.tool)(t.Context(), contextRequest(t, request))
						done <- err
					}()
					select {
					case err := <-done:
						if err == nil {
							t.Fatal("registered read accepted a link or special file")
						}
					case <-time.After(2 * time.Second):
						t.Fatal("registered read blocked on a FIFO")
					}
					var out, stderr bytes.Buffer
					args := []string{tc.workflow, "cat", "tele/" + tc.slug}
					if tc.workflow == "sdlc" {
						args = append(args, tc.stage)
					}
					if code := Run(args, &out, &stderr); code == 0 || strings.Contains(out.String(), "external content") {
						t.Fatalf("CLI read: %d %q %q", code, &out, &stderr)
					}
				})
			}
		})
	}
}

func TestRegisteredPreflightRefusalsKeepConversationAvailable(t *testing.T) {
	root := conversationContextFixture(t)
	const idea = "# Idea\n\nKeep this wording.\n"
	if _, err := runopen.Open(root, "tele", run.Options{ID: "idea", Workflow: "idea", SeedDocs: map[string]string{"idea": idea}}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Open(root, "tele", "idea", "idea"); err != nil {
		t.Fatal(err)
	}

	c, entered, release := captureRecoveryCoordinator(t, root)
	do := func(kind, msg, target string, args any) conversation.ActionResult {
		t.Helper()
		turn, err := c.Submit(kind, msg)
		if err != nil {
			t.Fatalf("submission after earlier action: %v", err)
		}
		select {
		case exec := <-entered:
			var user conversation.OperatorMessage
			if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
				t.Fatal(err)
			}
			a := conversation.Action{Kind: kind, Target: target, ID: "requested", MessageID: user.MessageID, Arguments: contextRequest(t, args)}
			result, err := c.Do(t.Context(), exec.Generation, a)
			if err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			select {
			case release <- struct{}{}:
			case <-time.After(5 * time.Second):
				t.Fatal("conversation worker did not accept release")
			}
			return result
		case <-time.After(5 * time.Second):
			t.Fatal("conversation worker did not start")
			return conversation.ActionResult{}
		}
	}
	if r := do("sdlc_harvest", "Harvest tele/missing.", "tele/missing", runTargetRequest{"tele", "missing"}); r.State != "refused" || !strings.Contains(r.Detail, "does not exist") {
		t.Fatalf("missing harvest: %+v", r)
	}
	if r := do("idea_edit", "Change the wording of tele/idea.", "tele/idea", captureEditRequest{"tele", "idea", documentRevision([]byte(idea)), "# Would replace live work\n"}); r.State != "refused" || !strings.Contains(r.Detail, "unresolved sessions") {
		t.Fatalf("reserved idea edit: %+v", r)
	}
	if r := do("note_run", "Note on tele/work to carry on.", "tele/work", map[string]string{"project": "tele", "run": "work", "text": "Carry on."}); r.State != "pending delivery" {
		t.Fatalf("later action on the same coordinator: %+v", r)
	}
	if log, err := input.Load(root, "tele", "work"); err != nil || len(log.Notes) != 1 || log.Notes[0].Text != "Carry on." {
		t.Fatalf("subsequent note: %+v %v", log, err)
	}
}

func captureRecoveryCoordinator(t *testing.T, root string) (*conversation.Coordinator, <-chan conversation.Execution, chan<- struct{}) {
	t.Helper()
	entered := make(chan conversation.Execution, 1)
	release := make(chan struct{})
	c, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{
		Catalog: mustCommandCatalog(root),
		Worker: func(ctx context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
			if err := emit(conversation.Status, conversation.TurnStatus{State: "replying"}); err != nil {
				return conversation.WorkerResult{}, err
			}
			entered <- x
			select {
			case <-release:
				return conversation.WorkerResult{}, nil
			case <-ctx.Done():
				return conversation.WorkerResult{}, ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return c, entered, release
}

func TestRegisteredDirtyReopenAndPromotionKeepGeneration(t *testing.T) {
	for _, tc := range []struct {
		kind, state string
	}{
		{"sdlc_reopen", "created"},
		{"idea_promote", "promoted"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			root := conversationContextFixture(t)
			const target = "tele/prior"
			if tc.kind == "sdlc_reopen" {
				if _, err := runopen.Open(root, "tele", run.Options{ID: "prior", Workflow: "sdlc"}); err != nil {
					t.Fatal(err)
				}
				t.Setenv("MOE_HOME", root)
				var stdout, stderr bytes.Buffer
				if code := Run([]string{"sdlc", "close", target}, &stdout, &stderr); code != 0 {
					t.Fatalf("close the source run: %d %q %q", code, stdout.String(), stderr.String())
				}
			} else if _, err := runopen.Open(root, "tele", run.Options{
				ID: "prior", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Source idea\n"},
			}); err != nil {
				t.Fatal(err)
			}
			const rel = "operator.md"
			gittest.WriteAndCommit(t, root, rel, "original\n", "Track an unrelated file")
			c, entered, _ := captureRecoveryCoordinator(t, root)
			turn, x, message := submitCaptureRecoveryTurn(t, c, entered)
			const draft = "unsaved operator draft\n"
			writeFile(t, filepath.Join(root, rel), draft)
			a := conversation.Action{
				Kind: tc.kind, ID: "blocked", Target: target, MessageID: message,
				Arguments: contextRequest(t, runTargetRequest{"tele", "prior"}),
			}
			refused, err := c.Do(t.Context(), x.Generation, a)
			if err != nil || refused.State != "refused" || refused.Reference != "" || !strings.Contains(refused.Detail, run.ErrDirtyWorkingTree.Error()) {
				t.Fatalf("dirty %s: %+v %v", tc.kind, refused, err)
			}
			projectShip := conversation.ReadToolRequest{Generation: x.Generation, Name: "project_ship", Arguments: contextRequest(t, projectRequest{"tele"})}
			if route, err := c.ReadTool(t.Context(), projectShip); err != nil || route != project.ShipPR {
				t.Fatalf("project_ship in the same generation: %+v %v", route, err)
			}
			assertNoEffect := func() {
				t.Helper()
				if runs, err := run.Scan(root); err != nil || len(runs) != 2 {
					t.Fatalf("run allocation before a fresh ID: %+v %v", runs, err)
				}
				pattern := trailers.GrepPattern("MoE-Conversation-Action", turn.Reference.ID+"/"+a.ID)
				if out := gittest.Output(t, root, "log", "--format=%H", "--grep", pattern, "--"); out != "" {
					t.Fatalf("refused action wrote a domain receipt: %s", out)
				}
			}
			assertNoEffect()
			if body, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(body) != draft {
				t.Fatalf("untouched draft: %q %v", body, err)
			}
			gittest.Run(t, root, "restore", "--", rel)
			if replayed, err := c.Do(t.Context(), x.Generation, a); err != nil || replayed != refused {
				t.Fatalf("replay: %+v %v, want %+v", replayed, err, refused)
			}
			assertNoEffect()
			store := &conversation.Store{Root: root}
			saved, err := store.Read(turn.Reference.ID)
			if err != nil {
				t.Fatal(err)
			}
			outcomes := 0
			for _, event := range saved.Events {
				if event.Kind != conversation.ActionOutcome {
					continue
				}
				outcomes++
				var outcome conversation.Action
				if err := json.Unmarshal(event.Payload, &outcome); err != nil || outcome.ID != a.ID || outcome.Outcome != refused.State || outcome.Detail != refused.Detail {
					t.Fatalf("journal outcome: %+v %v", outcome, err)
				}
			}
			if outcomes != 1 {
				t.Fatalf("journal outcomes after replay = %d, want 1", outcomes)
			}
			a.ID = "fresh"
			result, err := c.Do(t.Context(), x.Generation, a)
			if err != nil || result.State != tc.state || result.Reference == target {
				t.Fatalf("fresh action: %+v %v", result, err)
			}
			if replayed, err := c.Do(t.Context(), x.Generation, a); err != nil || replayed != result {
				t.Fatalf("fresh action replay: %+v %v, want %+v", replayed, err, result)
			}
			runs, err := run.Scan(root)
			if err != nil || len(runs) != 3 {
				t.Fatalf("fresh action should create exactly one run: %+v %v", runs, err)
			}
			_, successor, _ := strings.Cut(result.Reference, "/")
			if md := mustLoad(t, root, "tele", successor); md.Workflow != "sdlc" || md.Status != run.StatusInProgress || (tc.kind == "sdlc_reopen" && md.ReopenOf != "prior") {
				t.Fatalf("unexpected successor: %+v", md)
			}
			t.Logf("%s: one durable refusal, project_ship read, identical replay, and one successor from a fresh ID", tc.kind)
		})
	}
}

func TestRegisteredReopenSurfacesMalformedMetadata(t *testing.T) {
	root := conversationContextFixture(t)
	rel := filepath.Join(run.Dir("tele", "work"), "run.json")
	gittest.WriteAndCommit(t, root, rel, "{broken\n", "Damage the run record")
	c, entered, _ := captureRecoveryCoordinator(t, root)
	turn, x, message := submitCaptureRecoveryTurn(t, c, entered)
	a := conversation.Action{Kind: "sdlc_reopen", ID: "reopen", Target: "tele/work", MessageID: message,
		Arguments: contextRequest(t, runTargetRequest{"tele", "work"})}
	result, err := c.Do(t.Context(), x.Generation, a)
	var syntax *json.SyntaxError
	if !errors.As(err, &syntax) || result.State != "" {
		t.Fatalf("malformed source reported as an outcome: %+v %v", result, err)
	}
	store := &conversation.Store{Root: root}
	saved, err := store.Read(turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	var intents int
	for _, event := range saved.Events {
		switch event.Kind {
		case conversation.ActionIntent:
			intents++
		case conversation.ActionOutcome:
			t.Fatalf("inspection failure wrote an outcome: %s", event.Payload)
		}
	}
	if intents != 1 {
		t.Fatalf("journal intents = %d, want 1", intents)
	}
	projectShip := conversation.ReadToolRequest{Generation: x.Generation, Name: "project_ship", Arguments: contextRequest(t, projectRequest{"tele"})}
	if _, err := c.ReadTool(t.Context(), projectShip); !errors.Is(err, conversation.ErrExpired) {
		t.Fatalf("failed inspection did not inhibit the original generation: %v", err)
	}
	t.Log("malformed reopen: JSON error, durable intent, zero action outcomes")
}

func submitCaptureRecoveryTurn(t *testing.T, c *conversation.Coordinator, entered <-chan conversation.Execution) (conversation.Turn, conversation.Execution, string) {
	t.Helper()
	turn, err := c.Submit("request", "Act on the exact run and check the project ship route.")
	if err != nil {
		t.Fatal(err)
	}
	var operator conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &operator); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-entered:
		return turn, x, operator.MessageID
	case <-time.After(5 * time.Second):
		t.Fatal("conversation worker did not start")
		return conversation.Turn{}, conversation.Execution{}, ""
	}
}

func TestRegisteredCreationRecoverySeparatesPublicationAndReadbackFailures(t *testing.T) {
	root := conversationContextFixture(t)
	rel := filepath.Join(run.Dir("tele", "created"), "run.json")
	hooks := t.TempDir()
	hook := filepath.Join(hooks, "post-commit")
	body := "#!/bin/sh\nmkdir -p " + filepath.Dir(rel) + "\nprintf 'local residue\\n' > " + rel + "\n"
	if err := os.WriteFile(hook, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	a := conversation.Action{Kind: "open_idea", Target: "tele/created",
		Arguments: contextRequest(t, openIdeaRequest{Project: "tele", Slug: "created", Body: "# Created\n"})}
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: "create"}
	tool := testTool(mustCommandCatalog(root), a.Kind)
	created, err := tool.Apply(t.Context(), a, origin)
	if err != nil || created.State != "created" || created.Reference != a.Target {
		t.Fatalf("creation with blocked publication: %+v %v", created, err)
	}
	landed := gittest.HeadSHA(t, root)
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	for _, handle := range []conversation.ActionHandler{tool.Apply, conversation.ActionHandler(tool.Recover)} {
		got, err := handle(t.Context(), a, origin)
		var blocked *journal.Refusal
		if !errors.As(err, &blocked) || blocked.Path != rel || refusal.Is(err) || got.State != "" {
			t.Fatalf("landed publication error: %+v %v", got, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(got) != "local residue\n" {
		t.Fatalf("publication changed local bytes: %q %v", got, err)
	}
	if err := os.Remove(filepath.Join(root, rel)); err != nil {
		t.Fatal(err)
	}
	if got, err := tool.Recover(t.Context(), a, origin); err != nil || got != created || gittest.HeadSHA(t, root) != landed {
		t.Fatalf("repair and recover the original creation: %+v %v", got, err)
	}
	gittest.Run(t, root, "rm", "--", rel)
	gittest.Commit(t, root, "Remove the created run record while retaining the receipt")
	for _, handle := range []conversation.ActionHandler{tool.Apply, conversation.ActionHandler(tool.Recover)} {
		got, err := handle(t.Context(), a, origin)
		if !errors.Is(err, run.ErrRunNotFound) || refusal.Is(err) || got.State != "" {
			t.Fatalf("missing run during receipt readback: %+v %v", got, err)
		}
	}
	t.Log("publication conflict stayed an error, repair replayed the landed creation, and missing receipt metadata stayed an error")
}

func TestRegisteredPromotionWithRefusedMarkRetainsDestination(t *testing.T) {
	root := conversationContextFixture(t)
	rel := filepath.Join(run.Dir("tele", "idea"), "run.json")
	if _, err := runopen.Open(root, "tele", run.Options{
		ID: "idea", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Original idea\n"},
	}); err != nil {
		t.Fatal(err)
	}
	hooks := t.TempDir()
	body := "#!/bin/sh\nprintf ' \\n' >> " + rel + "\n"
	if err := os.WriteFile(filepath.Join(hooks, "post-commit"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	a := conversation.Action{Kind: "idea_promote", Target: "tele/idea",
		Arguments: contextRequest(t, runTargetRequest{"tele", "idea"})}
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: "promote"}
	tool := testTool(mustCommandCatalog(root), a.Kind)
	got, err := tool.Apply(t.Context(), a, origin)
	if err != nil || got.State != "unknown" || !strings.Contains(got.Detail, "uncommitted edit in the checkout") {
		t.Fatalf("partially applied promotion: %+v %v", got, err)
	}
	projectID, slug, ok := strings.Cut(got.Reference, "/")
	if !ok || projectID != "tele" || slug == "idea" || mustLoad(t, root, projectID, slug).Workflow != "sdlc" {
		t.Fatalf("promotion omitted the created destination: %+v", got)
	}
	landed := gittest.HeadSHA(t, root)
	recovered, err := tool.Recover(t.Context(), a, origin)
	if err != nil || recovered.State != "unknown" || recovered.Reference != got.Reference || gittest.HeadSHA(t, root) != landed {
		t.Fatalf("partial promotion recovery: %+v %v", recovered, err)
	}
	if md := mustLoad(t, root, "tele", "idea"); md.Status != run.StatusInProgress {
		t.Fatalf("the source was marked despite a refused mark: %+v", md)
	}
	t.Log("a refused source mark preserved the created destination and recovered as unknown")
}

func TestRunAdvanceCLIPrintsRefusalAndExitsOne(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"run", "advance", "tele/missing", "design"}, &stdout, &stderr); code != 1 ||
		stdout.Len() != 0 || stderr.String() != "run advance: tele/missing: run not found\n" {
		t.Fatalf("CLI advance: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	t.Logf("exit 1, stderr %q", stderr.String())
}

func TestRegisteredPreflightPropagatesFailedInspections(t *testing.T) {
	root := conversationContextFixture(t)
	if _, err := runopen.Open(root, "tele", run.Options{ID: "idea", Workflow: "idea"}); err != nil {
		t.Fatal(err)
	}
	s, err := session.Open(root, "tele", "work", "design")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, session.ClaimPath(root, s.Project, s.Run, s.Doc), "{broken\n")
	brokenProject := filepath.Join(root, "projects", "unreadable")
	if err := os.Symlink("unreadable", brokenProject); err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, root, filepath.Join(run.Dir("tele", "work"), "run.json"), "{broken\n", "Break the run record")
	catalog := mustCommandCatalog(root)
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg"}
	apply := func(kind, target string, q any) (conversation.ActionResult, error) {
		a := conversation.Action{Kind: kind, Target: target, Arguments: contextRequest(t, q)}
		origin.Action = kind
		return testTool(catalog, a.Kind).Apply(t.Context(), a, origin)
	}
	head := gittest.HeadSHA(t, root)
	if got, err := apply("idea_move", "tele/idea", ideaMoveRequest{"tele", "idea", "missing"}); err != nil || got.State != "refused" || !strings.Contains(got.Detail, "not registered") {
		t.Fatalf("absent destination: %+v %v", got, err)
	}
	for _, tc := range []struct {
		kind, target string
		request      any
	}{
		{"idea_move", "tele/idea", ideaMoveRequest{"tele", "idea", "unreadable"}},
		{"knowledge_add", "knowledge/unreadable/entry", referenceWriteRequest{Project: "unreadable", Slug: "entry", Body: "# Entry\n"}},
		{"sdlc_design", "tele/work", conversation.StageTarget{Project: "tele", Run: "work"}},
		{"control_resume", "tele/work", controlRequest{Project: "tele", Run: "work", Revision: 1}},
		{"session_resolve", s.Branch, sessionRecoveryRequest{Branch: s.Branch, Revision: strings.Repeat("0", 64)}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			got, err := apply(tc.kind, tc.target, tc.request)
			var syntax *json.SyntaxError
			if (tc.kind == "idea_move" || tc.kind == "knowledge_add") && !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("unreadable project: %+v %v", got, err)
			}
			if tc.kind != "idea_move" && tc.kind != "knowledge_add" && !errors.As(err, &syntax) {
				t.Fatalf("corrupt metadata or claim: %+v %v", got, err)
			}
			if got.State == "refused" || gittest.HeadSHA(t, root) != head {
				t.Fatalf("failed inspection settled the action: %+v %v", got, err)
			}
		})
	}
}

func TestIdeaCloseCommitRecovery(t *testing.T) {
	const subject = "Close idea tele/capture"
	for _, caller := range []string{"CLI", "registered", "local capture writer"} {
		for _, outcome := range []string{"lost acknowledgement", "commit rejected"} {
			t.Run(caller+"/"+outcome, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea"}); err != nil {
					t.Fatal(err)
				}
				rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
				start := gittest.HeadSHA(t, root)
				lost := outcome == "lost acknowledgement"
				if lost {
					gittest.LoseCommitAcknowledgment(t, subject)
				} else {
					rejectParityCommit(t, root, subject)
				}

				switch caller {
				case "CLI":
					var stdout, stderr bytes.Buffer
					status := Run([]string{"idea", "close", "tele/capture"}, &stdout, &stderr)
					if lost && status != 0 || !lost && (status != 1 || !strings.Contains(stderr.String(), "test commit rejected by hook")) {
						t.Errorf("close result: %d %s %s", status, &stdout, &stderr)
					}
				case "local capture writer":
					err := runopen.CloseCapture(root, "tele", "capture")
					if lost && err != nil || !lost && (err == nil || !strings.Contains(err.Error(), "test commit rejected by hook")) {
						t.Errorf("close result: %v", err)
					}
				case "registered":
					client, generation, message := openRegisteredToolTurn(t, root, "Close tele/capture.")
					req := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
						Kind: "idea_close", ID: "close", MessageID: message, Target: "tele/capture",
						Arguments: contextRequest(t, runTargetRequest{"tele", "capture"}),
					}}
					var result conversation.ActionResult
					err := client.Call(t.Context(), "action", req, &result)
					if lost {
						if err != nil || result.State != "closed" {
							t.Errorf("registered close: %+v %v", result, err)
						}
						head := gittest.HeadSHA(t, root)
						var replay conversation.ActionResult
						if err := client.Call(t.Context(), "action", req, &replay); err != nil || replay.State != "closed" ||
							replay.Reference != "tele/capture" || gittest.HeadSHA(t, root) != head {
							t.Errorf("replayed close: %+v %v", replay, err)
						}
					} else if err == nil || !strings.Contains(err.Error(), "test commit rejected by hook") {
						t.Errorf("rejected close: %+v %v", result, err)
					}
				}

				tip := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel)
				want := run.StatusInProgress
				if lost {
					want = run.StatusClosed
					assertCommitPaths(t, root, tip, rel)
					if caller == "registered" {
						msg := gittest.Output(t, root, "show", "-s", "--format=%B", tip)
						if !strings.Contains(msg, "MoE-Conversation-Action:") {
							t.Errorf("close commit lacks an action receipt: %s", msg)
						}
					}
				} else if tip != start {
					t.Errorf("rejected close advanced the run journal from %s to %s", start, tip)
				}
				md, err := run.Load(root, "tele", "capture")
				if err != nil || md.Status != want {
					t.Errorf("working metadata after close, want %s: %+v %v", want, md, err)
				}
				body, err := os.ReadFile(filepath.Join(root, rel))
				if err != nil {
					t.Fatal(err)
				}
				assertGitFile(t, root, "HEAD:"+rel, string(body))
				assertGitFile(t, root, ":"+rel, string(body))
				if got := gittest.Output(t, root, "status", "--porcelain", "--", rel); got != "" {
					t.Errorf("close left metadata dirty: %s", got)
				}
			})
		}
	}
}

func TestIdeaCloseUncertainOutcomePreservesMetadata(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea"}); err != nil {
		t.Fatal(err)
	}
	advanceAfterCommit(t, root)
	gittest.LoseCommitAcknowledgment(t, "Close idea tele/capture")

	var out, stderr bytes.Buffer
	if code := Run([]string{"idea", "close", "tele/capture"}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "commit outcome requires reconciliation") {
		t.Errorf("uncertain close: %d %s %s", code, &out, &stderr)
	}
	if subject := gittest.Output(t, root, "show", "-s", "--format=%s", "HEAD"); strings.TrimSpace(subject) != "Record intervening work" {
		t.Errorf("intervening commit missing: %q", subject)
	}
	md, err := run.Load(root, "tele", "capture")
	if err != nil || md.Status != run.StatusClosed {
		t.Errorf("working metadata after uncertain close: %+v %v", md, err)
	}
	rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
	body, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	assertGitFile(t, root, "HEAD:"+rel, string(body))
	assertGitFile(t, root, ":"+rel, string(body))
}

func TestRegisteredDirtyIdeaCloseLeavesTurnAvailable(t *testing.T) {
	root := conversationContextFixture(t)
	const original = "# Open idea\n"
	const draft = "# Local draft\n"
	if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea", SeedDocs: map[string]string{"idea": original}}); err != nil {
		t.Fatal(err)
	}
	client, generation, message := openRegisteredToolTurn(t, root, "Close tele/capture, check the project settings and note on tele/work to carry on.")
	path := filepath.Join(root, run.ContentPath("tele", "capture", "idea"))
	writeFile(t, path, draft)
	closeAction := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
		Kind: "idea_close", ID: "close", MessageID: message, Target: "tele/capture",
		Arguments: contextRequest(t, runTargetRequest{"tele", "capture"}),
	}}
	var result conversation.ActionResult
	if err := client.Call(t.Context(), "action", closeAction, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, "uncommitted changes") {
		t.Errorf("dirty idea close: %+v %v", result, err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != draft {
		t.Errorf("local draft: %q %v", body, err)
	}
	if md, err := run.Load(root, "tele", "capture"); err != nil || md.Status != run.StatusInProgress {
		t.Errorf("idea status after refusal: %+v %v", md, err)
	}
	writeFile(t, path, original)
	q := conversation.ReadToolRequest{Generation: generation, Name: "project_ship", Arguments: contextRequest(t, map[string]string{"project": "tele"})}
	var route string
	if err := client.Call(t.Context(), "read_tool", q, &route); err != nil || route != "pr" {
		t.Errorf("project ship after refusal: %q %v", route, err)
	}
	note := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
		Kind: "note_run", ID: "note", MessageID: message, Target: "tele/work",
		Arguments: contextRequest(t, map[string]string{"project": "tele", "run": "work", "text": "Carry on."}),
	}}
	if err := client.Call(t.Context(), "action", note, &result); err != nil || result.State != "pending delivery" {
		t.Errorf("note after refusal: %+v %v", result, err)
	}
	if log, err := input.Load(root, "tele", "work"); err != nil || len(log.Notes) != 1 || log.Notes[0].Text != "Carry on." {
		t.Errorf("saved note: %+v %v", log, err)
	}
	if err := client.Call(t.Context(), "action", closeAction, &result); err != nil || result.State != "refused" {
		t.Errorf("replayed close refusal: %+v %v", result, err)
	}
	closeAction.Action.ID = "close-restored"
	if err := client.Call(t.Context(), "action", closeAction, &result); err != nil || result.State != "closed" {
		t.Errorf("fresh close after restoring: %+v %v", result, err)
	}
	if md, err := run.Load(root, "tele", "capture"); err != nil || md.Status != run.StatusClosed {
		t.Errorf("idea status after close: %+v %v", md, err)
	}
}

func TestCLIMetadataCommitRecovery(t *testing.T) {
	for _, command := range []struct {
		workflow, verb string
	}{
		{"idea", "reopen"},
		{"intent", "reopen"},
	} {
		for _, lostReply := range []bool{true, false} {
			outcome := "commit refused"
			if lostReply {
				outcome = "lost acknowledgement"
			}
			t.Run(command.workflow+" "+command.verb+"/"+outcome, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: command.workflow}); err != nil {
					t.Fatal(err)
				}
				if command.verb == "reopen" {
					if err := runopen.CloseCapture(root, "tele", "capture"); err != nil {
						t.Fatal(err)
					}
				}
				rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
				abs := filepath.Join(root, rel)
				original, err := os.ReadFile(abs)
				if err != nil {
					t.Fatal(err)
				}
				head := gittest.HeadSHA(t, root)
				argv := []string{command.workflow, command.verb, "tele/capture"}
				if lostReply {
					gittest.LoseCommitAcknowledgment(t)
				} else {
					hooks := t.TempDir()
					if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
						t.Fatal(err)
					}
					gittest.Run(t, root, "config", "core.hooksPath", hooks)
					var out, stderr bytes.Buffer
					if code := Run(argv, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "nothing recorded") {
						t.Errorf("genuine commit refusal: %d %s %s", code, &out, &stderr)
					}
					if gittest.HeadSHA(t, root) != head {
						t.Error("refused commit advanced HEAD")
					}
					assertGitFile(t, root, ":"+rel, string(original))
					if body, err := os.ReadFile(abs); err != nil || !bytes.Equal(body, original) {
						t.Errorf("working metadata after rollback: %s %v", body, err)
					}
					gittest.Run(t, root, "config", "--unset", "core.hooksPath")
				}
				var out, stderr bytes.Buffer
				if code := Run(argv, &out, &stderr); code != 0 {
					t.Errorf("%s: %d %s %s", outcome, code, &out, &stderr)
				}
				if parent := gittest.Output(t, root, "rev-parse", "HEAD^"); parent != head {
					t.Errorf("commit parent = %s, want %s", parent, head)
				}
				assertCommitPaths(t, root, "HEAD", rel)
				md, err := run.Load(root, "tele", "capture")
				if err != nil || md.Status != run.StatusInProgress {
					t.Errorf("committed metadata: %+v %v", md, err)
				}
				body, err := os.ReadFile(abs)
				if err != nil {
					t.Fatal(err)
				}
				assertGitFile(t, root, "HEAD:"+rel, string(body))
				assertGitFile(t, root, ":"+rel, string(body))
				if got := gittest.Output(t, root, "status", "--porcelain"); got != "" {
					t.Errorf("status after successful commit: %s", got)
				}
			})
		}
	}
}

func TestRegisteredDirtyReopenLeavesTurnAvailable(t *testing.T) {
	for _, workflow := range []string{"idea", "intent"} {
		t.Run(workflow, func(t *testing.T) {
			root := conversationContextFixture(t)
			const original = "# Closed capture\n"
			const draft = "# Local draft\n"
			if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: workflow, SeedDocs: map[string]string{workflow: original}}); err != nil {
				t.Fatal(err)
			}
			if err := runopen.CloseCapture(root, "tele", "capture"); err != nil {
				t.Fatal(err)
			}
			client, generation, message := openRegisteredToolTurn(t, root, "Reopen tele/capture and check the project settings.")
			path := filepath.Join(root, run.ContentPath("tele", "capture", workflow))
			writeFile(t, path, draft)
			a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
				Kind: workflow + "_reopen", ID: "dirty", MessageID: message, Target: "tele/capture",
				Arguments: contextRequest(t, runTargetRequest{"tele", "capture"}),
			}}
			var result conversation.ActionResult
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, "uncommitted changes") {
				t.Errorf("dirty reopen: %+v %v", result, err)
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != draft {
				t.Errorf("local draft: %q %v", body, err)
			}
			if md, err := run.Load(root, "tele", "capture"); err != nil || md.Status != run.StatusClosed {
				t.Errorf("status after refusal: %+v %v", md, err)
			}
			writeFile(t, path, original)
			q := conversation.ReadToolRequest{Generation: generation, Name: "project_ship", Arguments: contextRequest(t, map[string]string{"project": "tele"})}
			var route string
			if err := client.Call(t.Context(), "read_tool", q, &route); err != nil || route != "pr" {
				t.Errorf("project ship after refusal: %q %v", route, err)
			}
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" {
				t.Errorf("replayed reopen refusal: %+v %v", result, err)
			}
			a.Action.ID = "restored"
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "reopened" {
				t.Fatalf("fresh reopen after restoring: %+v %v", result, err)
			}
			if md, err := run.Load(root, "tele", "capture"); err != nil || md.Status != run.StatusInProgress {
				t.Errorf("status after reopen: %+v %v", md, err)
			}
			rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
			effect := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel)
			assertCommitPaths(t, root, effect, rel)
		})
	}
}

func TestRegisteredDirtyCreationLeavesTurnAvailable(t *testing.T) {
	for _, tc := range []struct {
		kind, success string
		request       any
	}{
		{"open_idea", "created", openIdeaRequest{Project: "tele", Slug: "fresh", Body: "# New idea\n"}},
		{"intent_new", "created", intentOpenRequest{"tele", "fresh", "# New intent\n"}},
		{"sdlc_new", "created", parkedRunRequest{"tele", "fresh", "# New work\n"}},
		{"start_run", "launching", startRunRequest{"tele", "fresh", "new", "# New design\n", "design"}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			root := conversationContextFixture(t)
			gittest.WriteAndCommit(t, root, "draft.md", "original", "Seed independent file")
			client, generation, message := openRegisteredToolTurn(t, root, "Create tele/fresh and check its ship policy.")
			writeFile(t, filepath.Join(root, "draft.md"), "local draft")
			a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
				Kind: tc.kind, ID: "create", MessageID: message, Target: "tele/fresh", Arguments: contextRequest(t, tc.request),
			}}
			var result conversation.ActionResult
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, "uncommitted changes") {
				t.Fatalf("dirty creation: %+v %v", result, err)
			}
			q := conversation.ReadToolRequest{Generation: generation, Name: "project_ship", Arguments: contextRequest(t, projectRequest{"tele"})}
			var route string
			if err := client.Call(t.Context(), "read_tool", q, &route); err != nil || route != "pr" {
				t.Fatalf("ship policy after refusal: %q %v", route, err)
			}
			if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "fresh"))); !os.IsNotExist(err) {
				t.Fatalf("run after refusal: %v", err)
			}
			store := &conversation.Store{Root: root}
			history, err := store.LaunchHistory(a.Action.Target)
			if err != nil || len(history) != 0 {
				t.Fatalf("launch history after refusal: %+v %v", history, err)
			}
			if b, err := os.ReadFile(filepath.Join(root, "draft.md")); err != nil || string(b) != "local draft" {
				t.Fatalf("draft: %q %v", b, err)
			}
			gittest.Run(t, root, "restore", "--", "draft.md")
			var replay conversation.ActionResult
			if err := client.Call(t.Context(), "action", a, &replay); err != nil || replay != result {
				t.Fatalf("replayed refusal: %+v %v", replay, err)
			}
			a.Action.ID = "fresh"
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != tc.success || result.Reference != a.Action.Target {
				t.Fatalf("fresh creation: %+v %v", result, err)
			}
			if _, err := run.Load(root, "tele", "fresh"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCanvasMutationsRefuseFIFOWithoutHoldingJournal(t *testing.T) {
	const diagnostic = "not a regular file"
	for _, tc := range []struct {
		workflow, stage, tool string
		args                  []string
	}{
		{"idea", "idea", "idea_edit", []string{"idea", "edit", "tele/target"}},
		{"intent", "intent", "intent_edit", []string{"intent", "edit", "tele/target"}},
		{"idea", "idea", "idea_promote", []string{"sdlc", "new", "--park", "--from-idea=tele/target"}},
		{"sdlc", "design", "sdlc_reopen", []string{"sdlc", "reopen", "--park", "tele/target"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			t.Setenv("VISUAL", "true")
			status := run.StatusInProgress
			if tc.tool == "sdlc_reopen" {
				status = run.StatusClosed
			}
			trailerstest.SeedRun(t, root, "tele", "target", tc.workflow, status)
			rel := run.ContentPath("tele", "target", tc.stage)
			fifo := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(fifo), 0755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(fifo, 0600); err != nil {
				t.Fatal(err)
			}
			var req any = runTargetRequest{"tele", "target"}
			if strings.HasSuffix(tc.tool, "_edit") {
				req = captureEditRequest{"tele", "target", documentRevision(nil), "# Edited\n"}
			}
			a := conversation.Action{Kind: tc.tool, Target: "tele/target", Arguments: contextRequest(t, req)}
			origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "fifo"}
			head := gittest.HeadSHA(t, root)
			result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(t.Context(), a, origin)
			// A journal target is refused, reaching chat as a refusal; the
			// promotion and reopen verbs still read the canvas themselves.
			refused := err == nil && result.State == "refused" && strings.Contains(result.Detail, diagnostic)
			if !refused && (err == nil || !strings.Contains(err.Error(), diagnostic)) {
				t.Fatalf("registered mutation: %+v %v", result, err)
			}
			var out, stderr bytes.Buffer
			if code := Run(tc.args, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), diagnostic) {
				t.Fatalf("CLI mutation: %d %s %s", code, &out, &stderr)
			}
			if info, err := os.Lstat(fifo); err != nil || info.Mode()&os.ModeNamedPipe == 0 || gittest.HeadSHA(t, root) != head {
				t.Fatalf("refusal changed the FIFO or journal: %v %v", info, err)
			}
			writeIndependentReference(t, root)
		})
	}
}

func TestCLICaptureSaveCommitScopeAndOutcome(t *testing.T) {
	for _, outcome := range []string{"acknowledged", "lost acknowledgement", "commit refused"} {
		t.Run(outcome, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			base := "# Before\n"
			if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea", SeedDocs: map[string]string{"idea": base}}); err != nil {
				t.Fatal(err)
			}
			head := gittest.WriteAndCommit(t, root, "independent.txt", "original\n", "Seed independent data")
			editor := filepath.Join(t.TempDir(), "editor")
			script := `#!/bin/sh
set -eu
printf 'staged\n' > "$MOE_HOME/independent.txt"
git -C "$MOE_HOME" add -- independent.txt
printf 'working\n' > "$MOE_HOME/independent.txt"
printf '# After\n' > "$1"
`
			if err := os.WriteFile(editor, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("VISUAL", editor)
			switch outcome {
			case "lost acknowledgement":
				gittest.LoseCommitAcknowledgment(t)
			case "commit refused":
				hooks := t.TempDir()
				if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, root, "config", "core.hooksPath", hooks)
			}
			var out, stderr bytes.Buffer
			code := Run([]string{"idea", "edit", "tele/capture"}, &out, &stderr)
			rel := run.ContentPath("tele", "capture", "idea")
			expected := "# After\n"
			_, draft, hasDraft := strings.Cut(stderr.String(), "your edited canvas is preserved at ")
			draft = strings.TrimSpace(draft)
			if hasDraft {
				t.Cleanup(func() { os.RemoveAll(filepath.Dir(draft)) })
			}
			if outcome == "commit refused" {
				if code != 1 || !strings.Contains(stderr.String(), "nothing recorded") || gittest.HeadSHA(t, root) != head {
					t.Fatalf("refused save: %d %s %s", code, &out, &stderr)
				}
				if !hasDraft {
					t.Fatalf("refusal omitted the recoverable edit: %s", &stderr)
				}
				if body, err := os.ReadFile(draft); err != nil || string(body) != expected {
					t.Fatalf("edited draft: %q %v", body, err)
				}
				expected = base
			} else {
				if code != 0 || !strings.Contains(out.String(), "refined idea tele/capture") {
					t.Fatalf("saved edit: %d %s %s", code, &out, &stderr)
				}
				assertCommitPaths(t, root, "HEAD", rel)
			}
			for object, want := range map[string]string{
				"HEAD:" + rel: expected, ":" + rel: expected,
				"HEAD:independent.txt": "original\n", ":independent.txt": "staged\n",
			} {
				if body, err := git.Output(root, "show", object); err != nil || body != want {
					t.Fatalf("%s = %q, %v; want %q", object, body, err, want)
				}
			}
			for path, expected := range map[string]string{rel: expected, "independent.txt": "working\n"} {
				if body, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(body) != expected {
					t.Fatalf("working %s = %q, %v; want %q", path, body, err, expected)
				}
			}
		})
	}
}

func TestCLICaptureEditorPreservesStagedCanvas(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "unchanged"
		if changed {
			name = "changed"
		}
		t.Run(name, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			const before = "# Opened canvas\n"
			if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea", SeedDocs: map[string]string{"idea": before}}); err != nil {
				t.Fatal(err)
			}
			rel := run.ContentPath("tele", "capture", "idea")
			t.Setenv("TEST_CANVAS", rel)
			head := gittest.HeadSHA(t, root)
			editor := filepath.Join(t.TempDir(), "editor")
			script := `#!/bin/sh
set -eu
printf '# Staged separately\n' > "$MOE_HOME/$TEST_CANVAS"
git -C "$MOE_HOME" add -- "$TEST_CANVAS"
cat "$1" > "$MOE_HOME/$TEST_CANVAS"
`
			if changed {
				script += "printf '# Edited draft\\n' > \"$1\"\n"
			}
			if err := os.WriteFile(editor, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("VISUAL", editor)
			var out, stderr bytes.Buffer
			code := Run([]string{"idea", "edit", "tele/capture"}, &out, &stderr)
			if changed {
				_, draft, ok := strings.Cut(stderr.String(), "your edited canvas is preserved at ")
				if !ok {
					t.Fatalf("save did not retain the edited draft: %d %s %s", code, &out, &stderr)
				}
				draft = strings.TrimSpace(draft)
				t.Cleanup(func() { os.RemoveAll(filepath.Dir(draft)) })
				if body, err := os.ReadFile(draft); err != nil || string(body) != "# Edited draft\n" {
					t.Fatalf("retained draft: %q %v", body, err)
				}
			}
			// The staged canvas is unsettled, so even an unchanged save is
			// refused rather than reported unchanged (journal condition 5).
			if code != 1 || !strings.Contains(stderr.String(), "staged change differs from HEAD") {
				t.Errorf("save over a staged canvas: %d %s %s", code, &out, &stderr)
			}
			assertGitFile(t, root, "HEAD:"+rel, before)
			assertGitFile(t, root, ":"+rel, "# Staged separately\n")
			if body, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(body) != before || gittest.HeadSHA(t, root) != head {
				t.Fatalf("capture save changed HEAD or working canvas: %q %v", body, err)
			}
		})
	}
}
