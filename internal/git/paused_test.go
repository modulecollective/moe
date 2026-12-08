package git

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
)

var pausedOps = []struct {
	name, state string
	op          []string
}{
	{"merge", "MERGE_HEAD", []string{"merge", "side"}},
	{"cherry-pick", "CHERRY_PICK_HEAD", []string{"cherry-pick", "side"}},
	{"revert", "REVERT_HEAD", []string{"revert", "--no-edit", "side"}},
	{"rebase", "rebase-merge", []string{"rebase", "main"}},
	{"rebase-apply", "rebase-apply", []string{"rebase", "--apply", "main"}},
}

func requirePaused(t *testing.T, err error, state string) {
	t.Helper()
	var p *PausedError
	if !errors.As(err, &p) || p.State != state {
		t.Fatalf("err = %v; want *PausedError for %s", err, state)
	}
}

// While an operation is paused, a commit through internal/git is refused
// before Git starts, in both commit shapes moe uses: path-limited (which
// Git itself would land on the paused HEAD) and whole-index after the
// operator resolved and added the conflict (which Git would land carrying
// the resolution). Once the operation is aborted the same commit succeeds.
func TestCommitRefusedWhilePaused(t *testing.T) {
	for _, tc := range pausedOps {
		for _, shape := range []string{"path-limited", "whole-index-resolved"} {
			t.Run(tc.name+"/"+shape, func(t *testing.T) {
				dir := gittest.InitSeeded(t)
				gittest.Pause(t, dir, tc.op...)
				writeFile(t, filepath.Join(dir, "a.md"), "a\n")
				gittest.Run(t, dir, "add", "--", "a.md")
				args := []string{"commit", "-m", "m", "--", "a.md"}
				if shape == "whole-index-resolved" {
					writeFile(t, filepath.Join(dir, "conflict.md"), "resolved\n")
					gittest.Run(t, dir, "add", "--", "conflict.md")
					args = []string{"commit", "-m", "m"}
				}
				head := gittest.HeadSHA(t, dir)
				statePath := gittest.Output(t, dir, "rev-parse", "--path-format=absolute", "--git-path", tc.state)

				err := Run(dir, args...)
				requirePaused(t, err, tc.state)
				if !strings.Contains(err.Error(), "git "+tc.op[0]+" --continue or --abort") {
					t.Fatalf("err = %v; want the operation's own recovery pair", err)
				}
				if got := gittest.HeadSHA(t, dir); got != head {
					t.Fatalf("HEAD moved %s -> %s", head, got)
				}
				if _, err := os.Lstat(statePath); err != nil {
					t.Fatalf("paused operation concluded: %v", err)
				}

				gittest.Run(t, dir, tc.op[0], "--abort")
				writeFile(t, filepath.Join(dir, "a.md"), "a\n")
				gittest.Run(t, dir, "add", "--", "a.md")
				if err := Run(dir, "commit", "-m", "m", "--", "a.md"); err != nil {
					t.Fatalf("commit after abort: %v", err)
				}
			})
		}
	}
}

// Stream is the other exec point and refuses the same way.
func TestStreamCommitRefusedWhilePaused(t *testing.T) {
	dir := gittest.InitSeeded(t)
	gittest.Pause(t, dir, "rebase", "main")
	head := gittest.HeadSHA(t, dir)
	var out bytes.Buffer
	err := Stream(dir, &out, &out, "commit", "--allow-empty", "-m", "m")
	requirePaused(t, err, "rebase-merge")
	if got := gittest.HeadSHA(t, dir); got != head {
		t.Fatalf("HEAD moved %s -> %s", head, got)
	}
}

// Leading -c pairs do not hide the subcommand; everything that is not a
// commit runs normally during the pause, including the abort that ends it.
func TestPausedCheckOnlyGatesCommit(t *testing.T) {
	dir := gittest.InitSeeded(t)
	gittest.Pause(t, dir, "rebase", "main")
	err := Run(dir, "-c", "user.name=x", "-c", "core.quotePath=false", "commit", "--allow-empty", "-m", "m")
	requirePaused(t, err, "rebase-merge")
	writeFile(t, filepath.Join(dir, "a.md"), "a\n")
	if err := Run(dir, "add", "--", "a.md"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := Output(dir, "status", "--porcelain"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if err := Run(dir, "rebase", "--abort"); err != nil {
		t.Fatalf("rebase --abort: %v", err)
	}
	if p, err := PausedOperation(dir); err != nil || p != nil {
		t.Fatalf("PausedOperation after abort = %v, %v", p, err)
	}
}

// State paths resolve per worktree: a pause in the main checkout does not
// refuse a linked worktree's commit, and the reverse.
func TestPausedCheckIsPerWorktree(t *testing.T) {
	main := gittest.InitSeeded(t)
	wt := filepath.Join(t.TempDir(), "wt")
	gittest.Run(t, main, "worktree", "add", "-q", "-b", "wt", wt, "main")
	gittest.Pause(t, main, "merge", "side")
	if err := Run(wt, "commit", "--allow-empty", "-m", "wt"); err != nil {
		t.Fatalf("linked worktree commit during main's pause: %v", err)
	}
	gittest.Run(t, main, "merge", "--abort")

	gittest.Run(t, wt, "checkout", "-q", "-b", "wt-side")
	writeFile(t, filepath.Join(wt, "w.md"), "side\n")
	gittest.Run(t, wt, "add", "w.md")
	gittest.Run(t, wt, "commit", "-q", "-m", "wt-side")
	gittest.Run(t, wt, "checkout", "-q", "wt")
	writeFile(t, filepath.Join(wt, "w.md"), "wt\n")
	gittest.Run(t, wt, "add", "w.md")
	gittest.Run(t, wt, "commit", "-q", "-m", "wt")
	if _, err := Output(wt, "merge", "wt-side"); err == nil {
		t.Fatal("worktree merge did not stop on a conflict")
	}
	requirePaused(t, Run(wt, "commit", "--allow-empty", "-m", "m"), "MERGE_HEAD")
	if err := Run(main, "commit", "--allow-empty", "-m", "main"); err != nil {
		t.Fatalf("main checkout commit during worktree's pause: %v", err)
	}
}

// Every paused state names its operation for the status surfaces. Driven
// by a real pause per state, so a state added to the table without an Op
// renders " paused" and fails here.
func TestPausedSummaryAndRecovery(t *testing.T) {
	ops := map[string]string{"merge": "merge", "cherry-pick": "cherry-pick", "revert": "revert", "rebase": "rebase", "rebase-apply": "rebase"}
	for _, tc := range pausedOps {
		t.Run(tc.name, func(t *testing.T) {
			dir := gittest.InitSeeded(t)
			gittest.Pause(t, dir, tc.op...)
			p, err := PausedOperation(dir)
			if err != nil || p == nil || p.State != tc.state {
				t.Fatalf("PausedOperation = %+v, %v; want %s", p, err, tc.state)
			}
			op := ops[tc.name]
			if got, want := p.Summary(), op+" paused"; got != want {
				t.Errorf("Summary() = %q, want %q", got, want)
			}
			if got, want := p.Recovery(), "git "+op+" --continue or --abort"; got != want {
				t.Errorf("Recovery() = %q, want %q", got, want)
			}
		})
	}
	if len(pausedOps) != len(pausedStates) {
		t.Fatalf("%d paused states, %d driven here", len(pausedStates), len(pausedOps))
	}
}

// RebaseInProgress sees a paused rebase under either backend and nothing
// else; a like-named regular file is not a stopped rebase.
func TestRebaseInProgress(t *testing.T) {
	for _, tc := range pausedOps {
		t.Run(tc.name, func(t *testing.T) {
			dir := gittest.InitSeeded(t)
			gittest.Pause(t, dir, tc.op...)
			want := strings.HasPrefix(tc.state, "rebase-")
			if got, err := RebaseInProgress(dir); err != nil || got != want {
				t.Fatalf("RebaseInProgress = %v, %v; want %v", got, err, want)
			}
		})
	}
	t.Run("clean", func(t *testing.T) {
		if got, err := RebaseInProgress(gittest.InitSeeded(t)); err != nil || got {
			t.Fatalf("RebaseInProgress = %v, %v on a clean worktree", got, err)
		}
	})
	t.Run("regular-file-not-dir", func(t *testing.T) {
		dir := gittest.InitSeeded(t)
		writeFile(t, filepath.Join(dir, ".git", "rebase-merge"), "x")
		if got, err := RebaseInProgress(dir); got || err == nil {
			t.Fatalf("RebaseInProgress = %v, %v for a regular file named rebase-merge", got, err)
		}
	})
}
