package conversation

import (
	"errors"
	"github.com/modulecollective/moe/internal/conversation/checkpoint"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
)

// This subprocess is killed by its real Git hook after checkpoint files/index
// have changed. Deferred rollback and repolock release cannot run in the child.
func TestCheckpointCrashHelper(t *testing.T) {
	root := os.Getenv("MOE_CHECKPOINT_CRASH_ROOT")
	if root == "" {
		return
	}
	if err := os.Setenv("MOE_CHECKPOINT_CRASH_PID", strconv.Itoa(os.Getpid())); err != nil {
		t.Fatal(err)
	}
	store := &Store{Root: root}
	mode := os.Getenv("MOE_CHECKPOINT_CRASH_MODE")
	if mode == "accept" {
		if _, err := store.Accept("retry-accept", "original request", instant); err != nil {
			t.Fatal(err)
		}
	} else {
		body, err := os.ReadFile(os.Getenv("MOE_CHECKPOINT_CRASH_SPOOL"))
		if err != nil {
			t.Fatal(err)
		}
		events, err := parseEvents(body, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Checkpoint(events[0].TurnID, events, nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("crash hook did not kill helper")
}

func TestProcessDeathDuringCheckpointRestoresBeforeSpoolImport(t *testing.T) {
	for _, mode := range []string{"accept", "checkpoint"} {
		t.Run(mode, func(t *testing.T) {
			store := fixture(t)
			owner := own(t, store)
			var turn Turn
			var spoolPath string
			if mode == "checkpoint" {
				turn = accept(t, store, "existing")
				spool, err := owner.BeginSpool(store, turn.Reference.ID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := spool.Append(instant, Assistant, Message{ID: "reply", Text: "original partial reply", Partial: true}); err != nil {
					t.Fatal(err)
				}
				spoolPath = spool.file.Name()
				if err := spool.Close(); err != nil {
					t.Fatal(err)
				}
			}
			head := gittest.HeadSHA(t, store.Root)
			hooks := t.TempDir()
			// Stop the writer first, so it cannot race into its normal rollback after
			// git exits. Git itself exits normally through the refusing hook and clears
			// its own index lock; this test grants no stale-lock deletion permission.
			body := "#!/bin/sh\nkill -STOP \"$MOE_CHECKPOINT_CRASH_PID\"\nkill -KILL \"$MOE_CHECKPOINT_CRASH_PID\"\nexit 1\n"
			if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, store.Root, "config", "core.hooksPath", hooks)
			cmd := exec.Command(os.Args[0], "-test.run=^TestCheckpointCrashHelper$", "-test.timeout=15s")
			cmd.Env = append(os.Environ(), "MOE_CHECKPOINT_CRASH_ROOT="+store.Root, "MOE_CHECKPOINT_CRASH_MODE="+mode, "MOE_CHECKPOINT_CRASH_SPOOL="+spoolPath)
			if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(err.Error(), "killed") {
				t.Fatalf("helper did not die: %v %s", err, output)
			}
			if gittest.HeadSHA(t, store.Root) != head {
				t.Fatal("killed writer committed")
			}
			if dirty := gittest.Output(t, store.Root, "status", "--porcelain"); dirty == "" {
				t.Fatal("test missed dirty checkpoint window")
			}
			if _, err := os.Stat(checkpoint.Path(store.Root)); err != nil {
				t.Fatal("no rollback receipt")
			}
			gittest.Run(t, store.Root, "config", "--unset", "core.hooksPath")
			// Another ordinary writer can acquire the journal before serve restarts.
			// Its unscoped commit must contain only the work it explicitly staged.
			note := "ordinary.txt"
			if err := os.WriteFile(filepath.Join(store.Root, note), []byte("ordinary work"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := repolock.With(store.Root, repolock.Options{Purpose: "ordinary-write"}, func() error {
				return run.StageAndCommit(store.Root, "Record ordinary work", note)
			}); err != nil {
				t.Fatal(err)
			}
			if got := gittest.Output(t, store.Root, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); got != note {
				t.Fatalf("ordinary commit absorbed uncommitted conversation paths: %s", got)
			}

			if err := owner.Recover(store, instant); err != nil {
				t.Fatal(err)
			}
			clean(t, store)
			if _, err := os.Stat(checkpoint.Path(store.Root)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("rollback receipt not settled")
			}
			if mode == "accept" {
				state, err := store.Snapshot()
				if err != nil || len(state.Turns) != 0 {
					t.Fatalf("unaccepted message acknowledged: %+v %v", state, err)
				}
				if _, err := store.Accept("retry-accept", "original request", instant); err != nil {
					t.Fatal(err)
				}
			} else {
				recovered, err := store.Read(turn.Reference.ID)
				if err != nil || !recovered.Sealed() || len(recovered.Events) != 3 {
					t.Fatalf("spool import: %+v %v", recovered, err)
				}
			}
			clean(t, store)
		})
	}
}

func TestCommittedCheckpointWithUnremovedReceiptIsRecognized(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	original := removeCheckpoint
	removeCheckpoint = func(string) error { return errors.New("receipt removal failed") }
	t.Cleanup(func() { removeCheckpoint = original })
	if _, err := store.Accept("request", "original", instant); err == nil || !strings.Contains(err.Error(), "checkpoint committed") {
		t.Fatalf("cleanup failure: %v", err)
	}
	removeCheckpoint = original
	head := gittest.HeadSHA(t, store.Root)
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	if head != gittest.HeadSHA(t, store.Root) {
		t.Fatal("recovery repeated committed acceptance")
	}
	state, err := store.Snapshot()
	if err != nil || len(state.Turns) != 1 {
		t.Fatalf("lost committed acceptance: %+v %v", state, err)
	}
	clean(t, store)
}

func TestCheckpointRecoveryRefusesUnrelatedOperatorEdits(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	turn := accept(t, store, "request")
	body, err := os.ReadFile(filepath.Join(store.Root, turn.Reference.Path()))
	if err != nil {
		t.Fatal(err)
	}
	entry := gittest.Output(t, store.Root, "ls-files", "-s", "--", turn.Reference.Path()) + "\n"
	pending := checkpoint.Receipt{Version: checkpoint.Version, ID: "checkpoint", Before: gittest.HeadSHA(t, store.Root), Files: []checkpoint.File{{Path: turn.Reference.Path(), Before: body, Existed: true, Index: entry, After: []byte("expected attempted checkpoint\n")}}}
	if err := checkpoint.Begin(store.Root, pending); err != nil {
		t.Fatal(err)
	}
	operator := []byte("operator recovery work\n")
	if err := os.WriteFile(filepath.Join(store.Root, turn.Reference.Path()), operator, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := owner.Recover(store, instant); err == nil {
		t.Fatal("overwrote later operator work")
	}
	got, err := os.ReadFile(filepath.Join(store.Root, turn.Reference.Path()))
	if err != nil || string(got) != string(operator) {
		t.Fatal("operator bytes lost")
	}
}

func TestLostGitAcknowledgmentDoesNotRollbackCommittedCheckpoint(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	original := commitCheckpoint
	commitCheckpoint = func(root, msg string, paths ...string) error {
		if err := original(root, msg, paths...); err != nil {
			return err
		}
		return errors.New("lost acknowledgment after ref update")
	}
	t.Cleanup(func() { commitCheckpoint = original })
	before := gittest.HeadSHA(t, store.Root)
	if _, err := store.Accept("request", "retain original", instant); err == nil || !strings.Contains(err.Error(), "checkpoint committed") {
		t.Fatalf("ambiguous commit: %v", err)
	}
	commitCheckpoint = original
	head := gittest.HeadSHA(t, store.Root)
	if head == before {
		t.Fatal("fixture did not commit")
	}
	clean(t, store)
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	if head != gittest.HeadSHA(t, store.Root) {
		t.Fatal("repeated committed acceptance")
	}
	state, err := store.Snapshot()
	if err != nil || len(state.Turns) != 1 {
		t.Fatalf("committed message lost: %+v %v", state, err)
	}
	clean(t, store)
}
