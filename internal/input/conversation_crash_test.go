package input

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

func TestConversationInputCrashHelper(t *testing.T) {
	root := os.Getenv("MOE_EFFECT_CRASH_ROOT")
	if root == "" {
		return
	}
	t.Setenv("MOE_EFFECT_CRASH_PID", strconv.Itoa(os.Getpid()))
	var err error
	switch os.Getenv("MOE_EFFECT_CRASH_MODE") {
	case "note":
		_, err = AddWithOrigin(root, "moe", "destination", "uncommitted note", conversationOrigin("crash"))
	case "answer":
		_, err = AnswerWithOrigin(root, "moe", "destination", 1, "uncommitted answer", conversationOrigin("crash"))
	case "carry":
		_, err = CarryWithOrigin(root, "moe", "source", "moe", "destination", "", conversationOrigin("crash"))
	}
	t.Fatalf("crash hook did not kill writer: %v", err)
}

func TestConversationInputDeathRecoversBeforeOrdinaryWriter(t *testing.T) {
	for _, mode := range []string{"note", "answer", "carry"} {
		t.Run(mode, func(t *testing.T) {
			root := seedRoot(t)
			seedRun(t, root, "destination")
			seedRun(t, root, "source")
			seedRun(t, root, "other")
			if mode == "answer" {
				ask(t, root, "destination")
			}
			if mode == "carry" {
				add(t, root, "source", "pending source")
				md, err := run.Load(root, "moe", "source")
				if err != nil {
					t.Fatal(err)
				}
				md.Workflow, md.Status = "idea", run.StatusPromoted
				if err := run.Save(root, md); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, root, "add", "--", filepath.Join(run.Dir("moe", "source"), "run.json"))
				gittest.Run(t, root, "commit", "-m", "Promote source")
			}
			rel := Path("moe", "destination")
			before := readInputPath(t, root, rel)
			unrelated := stageUnrelatedInputWork(t, root)
			// Keep a distinct destination index/working version as well.
			if mode == "answer" {
				b := append([]byte(nil), before.body...)
				b = append(b, '\n')
				write(t, root, rel, string(b))
				gittest.Run(t, root, "add", "--", rel)
				write(t, root, rel, string(before.body))
				before = readInputPath(t, root, rel)
			}
			head := gittest.HeadSHA(t, root)
			hooks := t.TempDir()
			hook := filepath.Join(hooks, "pre-commit")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\nkill -STOP \"$MOE_EFFECT_CRASH_PID\"\nkill -KILL \"$MOE_EFFECT_CRASH_PID\"\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "config", "core.hooksPath", hooks)
			cmd := exec.Command(os.Args[0], "-test.run=^TestConversationInputCrashHelper$", "-test.timeout=15s")
			cmd.Env = append(os.Environ(), "MOE_EFFECT_CRASH_ROOT="+root, "MOE_EFFECT_CRASH_MODE="+mode)
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(err.Error(), "killed") {
				t.Fatalf("not killed: %v %s", err, out)
			}
			if gittest.HeadSHA(t, root) != head {
				t.Fatal("killed effect committed")
			}
			if got := readInputPath(t, root, rel); string(got.body) == string(before.body) {
				t.Fatal("missed publication window")
			}
			gittest.Run(t, root, "config", "--unset", "core.hooksPath")
			// A different ordinary writer must restore first; its commit cannot absorb
			// the dead agent's action or its staged candidate.
			add(t, root, "other", "ordinary followup")
			requireInputPath(t, root, rel, before)
			for path, want := range unrelated {
				requireInputPath(t, root, path, want)
			}
			f, err := Load(root, "moe", "other")
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if len(f.Notes) != want {
				t.Fatalf("ordinary result: %+v", f)
			}
			if got := gittest.Output(t, root, "log", "--format=%B", head+"..HEAD"); strings.Contains(got, "MoE-Conversation-Action:") {
				t.Fatalf("ordinary writer absorbed action: %s", got)
			}
			if _, err := os.Stat(filepath.Join(root, ".moe", "conversation", "effect.json")); !os.IsNotExist(err) {
				t.Fatalf("receipt retained: %v", err)
			}
		})
	}
}
