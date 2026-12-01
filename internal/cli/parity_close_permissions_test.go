package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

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

func TestRegisteredUntagChecksCheckoutBeforeNoop(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	md, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runopen.TagIdea(root, "tele", "capture", "sdlc", false); err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
	tagged, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	client, generation, message := openRegisteredToolTurn(t, root, "Untag tele/capture.")
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := Run([]string{"idea", "untag", "tele/capture"}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "uncommitted changes") {
		t.Errorf("CLI untag over dirty metadata: %d %s %s", code, &out, &stderr)
	}
	req := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
		Kind: "idea_untag", ID: "dirty", MessageID: message, Target: "tele/capture",
		Arguments: contextRequest(t, runTargetRequest{"tele", "capture"}),
	}}
	apply := func(want string) {
		t.Helper()
		var result conversation.ActionResult
		if err := client.Call(t.Context(), "action", req, &result); err != nil || result.State != want {
			t.Errorf("untag %q, want %s: %+v %v", req.Action.ID, want, result, err)
		}
	}
	apply("refused")
	assertGitFile(t, root, "HEAD:"+rel, string(tagged))
	assertGitFile(t, root, ":"+rel, string(tagged))
	writeFile(t, filepath.Join(root, rel), string(tagged))
	apply("refused")
	req.Action.ID = "fresh"
	apply("untagged")
	body, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "promote_to") {
		t.Errorf("fresh untag left the workflow tag: %s", body)
	}
	assertGitFile(t, root, "HEAD:"+rel, string(body))
	assertGitFile(t, root, ":"+rel, string(body))
	tip := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel)
	req.Action.ID = "already-untagged"
	apply("unchanged")
	if got := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel); got != tip {
		t.Errorf("untag no-op wrote metadata in %s", got)
	}
}

func TestIdeaTagPreservesPrivateMetadata(t *testing.T) {
	for _, caller := range []string{"CLI", "registered"} {
		t.Run(caller, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea"}); err != nil {
				t.Fatal(err)
			}
			rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
			if err := os.Chmod(filepath.Join(root, rel), 0o600); err != nil {
				t.Fatal(err)
			}
			if caller == "CLI" {
				var out, stderr bytes.Buffer
				if code := Run([]string{"idea", "tag", "tele/capture", "sdlc"}, &out, &stderr); code != 0 {
					t.Fatalf("tag: %d %s %s", code, &out, &stderr)
				}
			} else {
				client, generation, message := openRegisteredToolTurn(t, root, "Tag tele/capture sdlc.")
				req := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
					Kind: "idea_tag", ID: "tag", MessageID: message, Target: "tele/capture",
					Arguments: contextRequest(t, ideaTagRequest{Project: "tele", Run: "capture", Scope: "sdlc"}),
				}}
				var result conversation.ActionResult
				if err := client.Call(t.Context(), "action", req, &result); err != nil || result.State != "tagged" {
					t.Fatalf("tag: %+v %v", result, err)
				}
			}
			md, err := run.Load(root, "tele", "capture")
			if err != nil || md.PromoteTo != "sdlc" {
				t.Errorf("tagged metadata: %+v %v", md, err)
			}
			assertEditorModes(t, root, rel, 0o600, "100644")
		})
	}
}

func TestLoreEditPreservesFileModes(t *testing.T) {
	for _, tc := range []struct {
		name, caller string
		mode         os.FileMode
		reject       bool
	}{
		{"CLI success", "CLI", 0o700, false},
		{"registered success", "registered", 0o700, false},
		{"CLI rejected", "CLI", 0o700, true},
		{"registered rejected", "registered", 0o700, true},
		{"CLI mode ignored by Git", "CLI", 0o600, false},
		{"registered mode ignored by Git", "registered", 0o600, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			const rel = "lore/wire.md"
			const original = "---\ntitle: Wire\napplies-when: reading wire\n---\n\n# Wire\n\nThe first fact.\n"
			const newBody = "# Wire\n\nReplacement fact.\n"
			path := filepath.Join(root, rel)
			writeFile(t, path, original)
			if err := os.Chmod(path, 0o700); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "add", "--", rel)
			gittest.Run(t, root, "commit", "-m", "Seed executable lore")
			start := gittest.HeadSHA(t, root)
			if tc.mode != 0o700 {
				gittest.Run(t, root, "config", "core.filemode", "false")
				if err := os.Chmod(path, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			if tc.reject {
				rejectParityCommit(t, root, "Edit lore/wire")
			}
			revision := documentRevision([]byte(original))
			if tc.caller == "CLI" {
				var out, stderr bytes.Buffer
				code := runCLIWithReferenceBody(t, []string{"lore", "edit", "wire", "--revision", revision}, newBody, &out, &stderr)
				if tc.reject && (code != 1 || !strings.Contains(stderr.String(), "test commit rejected by hook")) || !tc.reject && code != 0 {
					t.Errorf("edit result: %d %s %s", code, &out, &stderr)
				}
			} else {
				client, generation, message := openRegisteredToolTurn(t, root, "Edit lore/wire with the replacement fact.")
				req := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
					Kind: "lore_edit", ID: "edit", MessageID: message, Target: "lore/wire",
					Arguments: contextRequest(t, referenceWriteRequest{Slug: "wire", Revision: revision, Body: newBody}),
				}}
				var result conversation.ActionResult
				err := client.Call(t.Context(), "action", req, &result)
				if tc.reject && (err == nil || !strings.Contains(err.Error(), "test commit rejected by hook")) ||
					!tc.reject && (err != nil || result.State != "edited") {
					t.Errorf("edit result: %+v %v", result, err)
				}
			}
			want := strings.Replace(original, "The first fact.", "Replacement fact.", 1)
			if tc.reject {
				want = original
				if tip := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel); tip != start {
					t.Errorf("rejected edit changed lore at %s", tip)
				}
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != want {
				t.Errorf("working reference: %q %v, want %q", body, err, want)
			}
			assertGitFile(t, root, "HEAD:"+rel, want)
			assertGitFile(t, root, ":"+rel, want)
			assertEditorModes(t, root, rel, tc.mode, "100755")
		})
	}
}

func assertEditorModes(t *testing.T, root, rel string, checkout os.FileMode, tracked string) {
	t.Helper()
	info, err := os.Stat(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != checkout {
		t.Errorf("%s checkout mode = %04o, want %04o", rel, got, checkout)
	}
	tree := gittest.Output(t, root, "ls-tree", "HEAD", "--", rel)
	index := gittest.Output(t, root, "ls-files", "--stage", "--", rel)
	if !strings.HasPrefix(tree, tracked+" ") || !strings.HasPrefix(index, tracked+" ") {
		t.Errorf("%s tree and index entries should both have mode %s: %s %s", rel, tracked, tree, index)
	}
	if status := gittest.Output(t, root, "status", "--porcelain", "--", rel); status != "" {
		t.Errorf("%s is dirty: %s", rel, status)
	}
}

func rejectParityCommit(t *testing.T, root, subject string) {
	t.Helper()
	hooks := t.TempDir()
	t.Setenv("MOE_TEST_REJECT_COMMIT_SUBJECT", subject)
	hook := `#!/bin/sh
IFS= read -r subject < "$1"
if [ "$subject" = "$MOE_TEST_REJECT_COMMIT_SUBJECT" ]; then
  echo 'test commit rejected by hook' >&2
  exit 1
fi
`
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
}

func advanceAfterCommit(t *testing.T, root string) {
	t.Helper()
	hooks := t.TempDir()
	hook := `#!/bin/sh
set -eu
tree=$(git rev-parse HEAD^{tree})
old=$(git rev-parse HEAD)
later=$(git commit-tree "$tree" -p "$old" -m "Record intervening work")
git update-ref HEAD "$later" "$old"
`
	if err := os.WriteFile(filepath.Join(hooks, "post-commit"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
}
