package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
	"github.com/modulecollective/moe/internal/ui"
)

func TestUIConversationUsesSharedOwnerAndRetainsOfflineDraft(t *testing.T) {
	root := conversationContextFixture(t)
	network := runsocktest.New()
	restore := conversation.SetLocalTransport(network.Listen, network.Dial)
	defer restore()
	c, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{Worker: func(ctx context.Context, _ conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
		if err := emit(conversation.Assistant, conversation.Message{ID: "reply", Text: "Original live reply."}); err != nil {
			return conversation.WorkerResult{}, err
		}
		<-ctx.Done()
		return conversation.WorkerResult{}, ctx.Err()
	}})
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := conversation.ListenEndpoint(c)
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.Close()
	if err = c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	io := uiConversation(root, "fixture-tty")
	head := gittest.HeadSHA(t, root)
	draft := ui.ConversationDraft{Text: "next local draft", Outbox: &conversation.SubmitRequest{RequestID: "tty-original", Text: "original terminal request"}}
	if err = io.Save(draft); err != nil {
		t.Fatal(err)
	}
	reopened := uiConversation(root, "fixture-tty")
	if reopened.Draft.Text != draft.Text || *reopened.Draft.Outbox != *draft.Outbox {
		t.Fatal("lost private restart draft/identity")
	}
	status, statusErr := git.Output(root, "status", "--porcelain")
	if gittest.HeadSHA(t, root) != head || statusErr != nil || status != "" {
		t.Fatal("draft touched journal")
	}
	info, err := os.Stat(filepath.Join(root, ".moe/ui-drafts/moe-fixture-tty.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("draft is not private", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sent := io.Call(ctx, ui.ConversationRequest{Kind: "send", Send: *draft.Outbox})
	if sent.Error != "" || sent.Accepted == nil {
		t.Fatalf("send: %+v", sent)
	}
	retry := io.Call(ctx, ui.ConversationRequest{Kind: "send", Send: *draft.Outbox})
	if retry.Accepted == nil || retry.Accepted.ID != sent.Accepted.ID {
		t.Fatal("duplicated retry")
	}
	var read ui.ConversationResult
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		read = io.Call(ctx, ui.ConversationRequest{Kind: "read"})
		if len(read.Pages) > 0 && len(read.Pages[0].Events) > 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if read.Error != "" || len(read.References) != 1 || len(read.Pages) != 1 {
		t.Fatalf("read: %+v", read)
	}
	if got := io.Call(ctx, ui.ConversationRequest{Kind: "stop", TurnID: sent.Accepted.ID}); got.Error != "" {
		t.Fatal(got.Error)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	offline := io.Call(ctx, ui.ConversationRequest{Kind: "read"})
	if offline.Error != "" || offline.Status.State != "unavailable" || len(offline.References) != 1 {
		t.Fatalf("offline history: %+v", offline)
	}
	sealed := io.Call(ctx, ui.ConversationRequest{Kind: "read", Cursors: map[string]ui.ConversationCursor{sent.Accepted.ID: {Sealed: true}}})
	if sealed.Error != "" || len(sealed.References) != 1 || len(sealed.Pages) != 0 {
		t.Fatalf("idle refresh reread the sealed exchange: %+v", sealed)
	}
	original := io.Call(ctx, ui.ConversationRequest{Kind: "original", TurnID: sent.Accepted.ID, Event: 1})
	if original.Error != "" || original.Original == nil || !strings.Contains(original.Original.Data, "original terminal request") {
		t.Fatal("offline original inaccessible", original.Error)
	}
	refused := io.Call(ctx, ui.ConversationRequest{Kind: "send", Send: conversation.SubmitRequest{RequestID: "not-accepted", Text: "keep locally"}})
	if refused.Error == "" || refused.Accepted != nil {
		t.Fatal("stopped send accepted")
	}
	reopened = uiConversation(root, "fixture-tty")
	if reopened.Draft.Text != draft.Text || *reopened.Draft.Outbox != *draft.Outbox {
		t.Fatal("network refusal rewrote draft")
	}
	state, err := (&conversation.Store{Root: root}).Snapshot()
	if err != nil || len(state.Turns) != 1 {
		t.Fatal("stopped client queued locally")
	}
}
