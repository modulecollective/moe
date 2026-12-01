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
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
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
	if r := do("idea_untag", "Remove the tag from tele/idea.", "tele/idea", runTargetRequest{"tele", "idea"}); r.State != "unchanged" {
		t.Fatalf("already untagged idea: %+v", r)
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
