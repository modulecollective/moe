package runopen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
)

func conversationActionOrigin() *actionorigin.Origin {
	return &actionorigin.Origin{Conversation: "conversation", Turn: "turn", Message: "message", Action: strings.Repeat("a", 128)}
}

func TestConversationRunCrashHelper(t *testing.T) {
	root := os.Getenv("MOE_RUN_CRASH_ROOT")
	if root == "" {
		return
	}
	t.Setenv("MOE_RUN_CRASH_PID", strconv.Itoa(os.Getpid()))
	var err error
	if strings.HasPrefix(os.Getenv("MOE_RUN_CRASH_MODE"), "open") {
		_, err = OpenWithOrigin(root, "alpha", run.Options{ID: "uncommitted", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# Original complete seed\n"}}, conversationActionOrigin())
	} else {
		e := designEdit("", "# Uncommitted brief\n")
		e.Origin = conversationActionOrigin()
		err = EditCanvas(root, "alpha", "my-run", e)
	}
	t.Fatalf("crash hook did not kill writer: %v", err)
}

func TestConversationRunDeathRecoversBeforeOrdinaryWriter(t *testing.T) {
	for _, mode := range []string{"open", "edit", "open-project"} {
		t.Run(mode, func(t *testing.T) {
			root := newParkedRun(t, "alpha", "my-run", "# Original brief\n")
			rel := filepath.Join(run.Dir("alpha", "my-run"), "run.json")
			if mode == "edit" {
				rel = run.ContentPath("alpha", "my-run", "design")
			}
			body, err := os.ReadFile(filepath.Join(root, rel))
			if err != nil {
				t.Fatal(err)
			}
			beforeIndex := gittest.Output(t, root, "ls-files", "-s", "--", rel)
			head := gittest.HeadSHA(t, root)
			hooks := t.TempDir()
			if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nkill -STOP \"$MOE_RUN_CRASH_PID\"\nkill -KILL \"$MOE_RUN_CRASH_PID\"\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "config", "core.hooksPath", hooks)
			cmd := exec.Command(os.Args[0], "-test.run=^TestConversationRunCrashHelper$", "-test.timeout=15s")
			cmd.Env = append(os.Environ(), "MOE_RUN_CRASH_ROOT="+root, "MOE_RUN_CRASH_MODE="+mode)
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(err.Error(), "killed") {
				t.Fatalf("not killed: %v %s", err, out)
			}
			if gittest.HeadSHA(t, root) != head {
				t.Fatal("killed effect committed")
			}
			if _, err := os.Stat(filepath.Join(root, ".moe", "conversation", "effect.json")); err != nil {
				t.Fatal("missing intent", err)
			}
			// Commit-first: the writer died between its intent and its commit
			// and the checkout never moved (journal condition 3).
			if strings.HasPrefix(mode, "open") {
				if _, err := os.Stat(filepath.Join(root, run.Dir("alpha", "uncommitted"))); !os.IsNotExist(err) {
					t.Fatal("uncommitted run reached the checkout", err)
				}
			} else {
				if got := canvasOf(t, root, "my-run", "design"); got != "# Original brief\n" {
					t.Fatalf("uncommitted edit reached the checkout: %q", got)
				}
			}
			if err := run.Stage(root, "."); err == nil {
				t.Fatal("generic staging consumed unfinished effect")
			}
			candidate, err := run.Load(root, "alpha", "my-run")
			if err != nil {
				t.Fatal(err)
			}
			if err := run.Save(root, candidate); err == nil {
				t.Fatal("generic metadata save bypassed unfinished effect")
			}
			gittest.Run(t, root, "config", "--unset", "core.hooksPath")
			// Exercise an ordinary writer against the same source. Recovery runs
			// before its under-lock read and discards the dead intent.
			if mode == "open-project" {
				// This ordinary writer commits the existing index, unlike the
				// scoped input writer. Recovery must precede its first read.
				if err := repolock.With(root, repolock.Options{Purpose: "project-ship"}, func() error { return project.SetShip(root, "alpha", project.ShipMerge) }); err != nil {
					t.Fatal(err)
				}
				if paths := gittest.Output(t, root, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); paths != "projects/alpha/project.json" {
					t.Fatalf("project commit consumed unfinished run: %s", paths)
				}
			} else if _, err := input.Add(root, "alpha", "my-run", "Ordinary operator note"); err != nil {
				t.Fatal(err)
			}
			if got := gittest.Output(t, root, "ls-files", "-s", "--", rel); got != beforeIndex {
				t.Fatalf("index changed: %s want %s", got, beforeIndex)
			}
			after, err := os.ReadFile(filepath.Join(root, rel))
			if err != nil || string(after) != string(body) {
				t.Fatalf("metadata changed: %s %v", after, err)
			}
			if strings.HasPrefix(mode, "open") {
				if _, err := os.Stat(filepath.Join(root, run.Dir("alpha", "uncommitted"))); !os.IsNotExist(err) {
					t.Fatalf("uncommitted namespace retained: %v", err)
				}
			}
			if got := gittest.Output(t, root, "log", "--format=%B", head+"..HEAD"); strings.Contains(got, "MoE-Conversation-Action:") {
				t.Fatalf("ordinary writer absorbed action: %s", got)
			}
		})
	}
}
