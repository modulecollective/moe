package cli

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/session"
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
