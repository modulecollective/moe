package conversation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestLinkedWorktreeClientsShareCanonicalOwnerAndAcceptance(t *testing.T) {
	store := fixture(t)
	stage := filepath.Join(t.TempDir(), "stage")
	gittest.Run(t, store.Root, "worktree", "add", "--detach", stage, "HEAD")
	c, client := localEndpoint(t, store, func(ctx context.Context, _ Execution, _ func(string, any) error) (WorkerResult, error) {
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	})
	_ = c
	if _, err := Acquire(stage); !errors.Is(err, ErrOwned) {
		t.Fatalf("second worktree owner: %v", err)
	}
	var turn Turn
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := (Client{Root: stage}).Call(ctx, "submit", SubmitRequest{RequestID: "stage-client", Text: "one shared original"}, &turn); err != nil {
		t.Fatal(err)
	}
	var retry Turn
	if err := client.Call(ctx, "submit", SubmitRequest{RequestID: "stage-client", Text: "one shared original"}, &retry); err != nil || retry.Reference.ID != turn.Reference.ID {
		t.Fatalf("canonical retry: %+v %v", retry, err)
	}
	if _, err := os.Stat(filepath.Join(stage, ".moe", "conversation")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage acquired private queue: %v", err)
	}
	if _, err := store.Read(turn.Reference.ID); err != nil {
		t.Fatal(err)
	}
	// The detached branch remains an honest forensic snapshot, not live state.
	state, err := (&Store{Root: stage}).Snapshot()
	if err != nil || len(state.Turns) != 0 {
		t.Fatalf("forensic read silently moved refs: %+v %v", state, err)
	}
}
