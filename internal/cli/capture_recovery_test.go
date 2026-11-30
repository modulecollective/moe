package cli

import (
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
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// The FIFO keeps the original file read open while we publish a save
	// at the same path. A second open would read the new bytes.
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	type read struct {
		result canvasReadResult
		err    error
	}
	reads := make(chan read, 1)
	go func() {
		result, err := readWorkflowCanvas(root, "idea", canvasReadRequest{"tele", "idea", "idea"})
		reads <- read{result, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	var writer *os.File
	for {
		var err error
		writer, err = os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
			t.Fatalf("canvas reader did not open its original file: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer writer.Close()
	temp := filepath.Join(filepath.Dir(path), "updated.md")
	writeFile(t, temp, newer)
	if err := os.Rename(temp, path); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", rel)
	head := gittest.Commit(t, root, "Save a concurrent idea edit")
	if _, err := writer.WriteString(old); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var got read
	select {
	case got = <-reads:
	case <-time.After(5 * time.Second):
		t.Fatal("canvas read did not complete")
	}
	if got.err != nil || got.result.Body != old || got.result.Revision != documentRevision([]byte(old)) {
		t.Fatalf("canvas read paired different generations: %+v %v", got.result, got.err)
	}
	a := conversation.Action{Kind: "idea_edit", Target: "tele/idea",
		Arguments: contextRequest(t, captureEditRequest{"tele", "idea", got.result.Revision, "# Idea\n\nStale edit.\n"})}
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "message", Action: "edit"}
	result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(t.Context(), a, origin)
	if err != nil || result.State != "refused" || gittest.HeadSHA(t, root) != head {
		t.Fatalf("old revision changed the journal: %+v %v", result, err)
	}
	if saved, err := os.ReadFile(path); err != nil || string(saved) != newer {
		t.Fatalf("concurrent save was lost: %q %v", saved, err)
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
	if r := do("note_run", "Note on tele/work to carry on.", "tele/work", map[string]string{"project": "tele", "run": "work", "text": "Carry on."}); r.State != "pending delivery" {
		t.Fatalf("later action on the same coordinator: %+v", r)
	}
	if log, err := input.Load(root, "tele", "work"); err != nil || len(log.Notes) != 1 || log.Notes[0].Text != "Carry on." {
		t.Fatalf("subsequent note: %+v %v", log, err)
	}
}
