package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

func TestChoreCreateRefusesExistingPrompt(t *testing.T) {
	for _, caller := range []string{"CLI", "registered"} {
		t.Run(caller, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			t.Setenv("VISUAL", "true")
			const draft = "# Private draft\n"
			dir := chore.Dir("tele", "check")
			prompt := dir + "/prompt.md"
			manifest := dir + "/chore.json"
			abs := filepath.Join(root, prompt)
			var create func(id string, wantRefusal bool)
			if caller == "CLI" {
				create = func(_ string, wantRefusal bool) {
					var out, stderr bytes.Buffer
					code := Run([]string{"chore", "new", "tele/check", "--cadence", "1d"}, &out, &stderr)
					if _, saved, ok := strings.Cut(stderr.String(), "your edited definition is preserved at "); ok {
						t.Cleanup(func() { os.RemoveAll(filepath.Dir(strings.TrimSpace(saved))) })
					}
					if wantRefusal {
						if code != 1 || !strings.Contains(stderr.String(), prompt) {
							t.Errorf("create over draft: %d %s %s", code, &out, &stderr)
						}
					} else if code != 0 || !strings.Contains(out.String(), "added chore tele/check") {
						t.Errorf("create after moving draft: %d %s %s", code, &out, &stderr)
					}
				}
			} else {
				client, generation, message := openRegisteredToolTurn(t, root, "Create tele/check with a daily cadence and the prompt # check.")
				a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
					Kind: "chore_new", MessageID: message, Target: "tele/check",
					Arguments: contextRequest(t, map[string]string{"project": "tele", "chore": "check", "spec": (chore.Spec{Cadence: "1d", Prompt: "# check\n"}).Text()}),
				}}
				create = func(id string, wantRefusal bool) {
					a.Action.ID = id
					var result conversation.ActionResult
					err := client.Call(t.Context(), "action", a, &result)
					if wantRefusal {
						if err != nil || result.State != "refused" || !strings.Contains(result.Detail, prompt) {
							t.Errorf("create over draft: %+v %v", result, err)
						}
					} else if err != nil || result.State != "created" {
						t.Errorf("create after moving draft: %+v %v", result, err)
					}
				}
			}

			writeFile(t, abs, draft)
			create("draft-present", true)
			writeFile(t, filepath.Join(root, ".git", "info", "exclude"), "/"+prompt+"\n")
			create("draft-ignored", true)
			if body, err := os.ReadFile(abs); err != nil || string(body) != draft {
				t.Errorf("draft after refusal: %q %v", body, err)
			}
			if _, err := os.Stat(filepath.Join(root, manifest)); !os.IsNotExist(err) {
				t.Fatalf("manifest after refusal: %v", err)
			}
			if got := gittest.Output(t, root, "ls-files", "--", dir); got != "" {
				t.Fatalf("refused creation changed the index: %s", got)
			}
			saved := filepath.Join(t.TempDir(), "prompt.md")
			if err := os.Rename(abs, saved); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(root, ".git", "info", "exclude"), "")
			create("draft-moved", false)
			effect := gittest.Output(t, root, "log", "-1", "--format=%H", "--", dir)
			assertCommitPaths(t, root, effect, manifest, prompt)
			assertGitFile(t, root, effect+":"+manifest, "{\n  \"cadence\": \"1d\"\n}\n")
			assertGitFile(t, root, effect+":"+prompt, "# check\n")
			if body, err := os.ReadFile(saved); err != nil || string(body) != draft {
				t.Errorf("saved draft: %q %v", body, err)
			}
		})
	}
}

func TestIdeaTagsPreserveStagedMetadata(t *testing.T) {
	for _, verb := range []string{"tag", "untag"} {
		t.Run(verb, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			md, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea"})
			if err != nil {
				t.Fatal(err)
			}
			wantTag := "sdlc"
			if verb == "untag" {
				if err := runopen.TagIdea(root, "tele", "capture", wantTag, false); err != nil {
					t.Fatal(err)
				}
				wantTag = ""
				md.PromoteTo = "sdlc"
			}
			rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
			abs := filepath.Join(root, rel)
			original, err := os.ReadFile(abs)
			if err != nil {
				t.Fatal(err)
			}
			client, generation, message := openRegisteredToolTurn(t, root, verb+" tele/capture (use sdlc for a tag).")
			md.Agent = "codex"
			if err := run.Save(root, md); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "add", "--", rel)
			staged := gittest.Output(t, root, "rev-parse", ":"+rel)
			writeFile(t, abs, string(original))
			before := gittest.Output(t, root, "rev-parse", "HEAD:"+rel)
			argv := []string{"idea", verb, "tele/capture"}
			var out, stderr bytes.Buffer
			if code := Run(argv, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "uncommitted changes") {
				t.Errorf("CLI %s with staged metadata: %d %s %s", verb, code, &out, &stderr)
			}
			a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
				Kind: "idea_" + verb, ID: "staged", MessageID: message, Target: "tele/capture",
				Arguments: contextRequest(t, runTargetRequest{"tele", "capture"}),
			}}
			var result conversation.ActionResult
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, rel) {
				t.Errorf("registered %s with staged metadata: %+v %v", verb, result, err)
			}
			if got := gittest.Output(t, root, "rev-parse", ":"+rel); got != staged {
				t.Errorf("staged metadata = %s, want %s", got, staged)
			}
			if got := gittest.Output(t, root, "rev-parse", "HEAD:"+rel); got != before {
				t.Errorf("HEAD metadata = %s, want %s", got, before)
			}
			if body, err := os.ReadFile(abs); err != nil || !bytes.Equal(body, original) {
				t.Errorf("working metadata after refusal: %s %v", body, err)
			}
			gittest.Run(t, root, "restore", "--staged", "--", rel)
			gittest.Run(t, root, "update-index", "--assume-unchanged", "--", rel)
			if err := run.Save(root, md); err != nil {
				t.Fatal(err)
			}
			a.Action.ID = "hidden-edit"
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, "assume-unchanged index entry") {
				t.Errorf("registered %s with an assume-unchanged edit: %+v %v", verb, result, err)
			}
			if md, err := run.Load(root, "tele", "capture"); err != nil || md.Agent != "codex" {
				t.Errorf("hidden edit after refusal: %+v %v", md, err)
			}
			gittest.Run(t, root, "update-index", "--no-assume-unchanged", "--", rel)
			writeFile(t, abs, string(original))
			const unrelated = "operator-draft.txt"
			writeFile(t, filepath.Join(root, unrelated), "staged separately\n")
			gittest.Run(t, root, "add", "--", unrelated)
			a.Action.ID = "clean"
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != verb+"ged" {
				t.Fatalf("registered %s after cleaning metadata: %+v %v", verb, result, err)
			}
			effect := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel)
			assertCommitPaths(t, root, effect, rel)
			if md, err := run.Load(root, "tele", "capture"); err != nil || md.PromoteTo != wantTag || md.Agent != "" {
				t.Errorf("metadata after %s: %+v %v", verb, md, err)
			}
			body, err := os.ReadFile(abs)
			if err != nil {
				t.Fatal(err)
			}
			assertGitFile(t, root, effect+":"+rel, string(body))
			assertGitFile(t, root, ":"+rel, string(body))
			assertGitFile(t, root, ":"+unrelated, "staged separately\n")
		})
	}
}

func TestCLIMetadataCommitRecovery(t *testing.T) {
	for _, command := range []struct {
		workflow, verb, tag string
	}{
		{"idea", "tag", "sdlc"},
		{"idea", "untag", ""},
		{"idea", "reopen", ""},
		{"intent", "reopen", ""},
	} {
		for _, lostReply := range []bool{true, false} {
			outcome := "commit refused"
			if lostReply {
				outcome = "lost acknowledgement"
			}
			t.Run(command.workflow+" "+command.verb+"/"+outcome, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: command.workflow}); err != nil {
					t.Fatal(err)
				}
				if command.verb == "reopen" {
					if err := runopen.CloseCapture(root, "tele", "capture"); err != nil {
						t.Fatal(err)
					}
				}
				if command.verb == "untag" {
					if err := runopen.TagIdea(root, "tele", "capture", "sdlc", false); err != nil {
						t.Fatal(err)
					}
				}
				rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
				abs := filepath.Join(root, rel)
				original, err := os.ReadFile(abs)
				if err != nil {
					t.Fatal(err)
				}
				head := gittest.HeadSHA(t, root)
				argv := []string{command.workflow, command.verb, "tele/capture"}
				if lostReply {
					gittest.LoseCommitAcknowledgment(t)
				} else {
					hooks := t.TempDir()
					if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
						t.Fatal(err)
					}
					gittest.Run(t, root, "config", "core.hooksPath", hooks)
					var out, stderr bytes.Buffer
					if code := Run(argv, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "nothing recorded") {
						t.Errorf("genuine commit refusal: %d %s %s", code, &out, &stderr)
					}
					if gittest.HeadSHA(t, root) != head {
						t.Error("refused commit advanced HEAD")
					}
					assertGitFile(t, root, ":"+rel, string(original))
					if body, err := os.ReadFile(abs); err != nil || !bytes.Equal(body, original) {
						t.Errorf("working metadata after rollback: %s %v", body, err)
					}
					gittest.Run(t, root, "config", "--unset", "core.hooksPath")
				}
				var out, stderr bytes.Buffer
				if code := Run(argv, &out, &stderr); code != 0 {
					t.Errorf("%s: %d %s %s", outcome, code, &out, &stderr)
				}
				if parent := gittest.Output(t, root, "rev-parse", "HEAD^"); parent != head {
					t.Errorf("commit parent = %s, want %s", parent, head)
				}
				assertCommitPaths(t, root, "HEAD", rel)
				md, err := run.Load(root, "tele", "capture")
				if err != nil || md.Status != run.StatusInProgress || md.PromoteTo != command.tag {
					t.Errorf("committed metadata: %+v %v", md, err)
				}
				body, err := os.ReadFile(abs)
				if err != nil {
					t.Fatal(err)
				}
				assertGitFile(t, root, "HEAD:"+rel, string(body))
				assertGitFile(t, root, ":"+rel, string(body))
				if got := gittest.Output(t, root, "status", "--porcelain"); got != "" {
					t.Errorf("status after successful commit: %s", got)
				}
			})
		}
	}
}

func TestRegisteredDirtyReopenLeavesTurnAvailable(t *testing.T) {
	for _, workflow := range []string{"idea", "intent"} {
		t.Run(workflow, func(t *testing.T) {
			root := conversationContextFixture(t)
			const original = "# Closed capture\n"
			const draft = "# Local draft\n"
			if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: workflow, SeedDocs: map[string]string{workflow: original}}); err != nil {
				t.Fatal(err)
			}
			if err := runopen.CloseCapture(root, "tele", "capture"); err != nil {
				t.Fatal(err)
			}
			client, generation, message := openRegisteredToolTurn(t, root, "Reopen tele/capture and check the project settings.")
			path := filepath.Join(root, run.ContentPath("tele", "capture", workflow))
			writeFile(t, path, draft)
			a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
				Kind: workflow + "_reopen", ID: "dirty", MessageID: message, Target: "tele/capture",
				Arguments: contextRequest(t, runTargetRequest{"tele", "capture"}),
			}}
			var result conversation.ActionResult
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, "uncommitted changes") {
				t.Errorf("dirty reopen: %+v %v", result, err)
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != draft {
				t.Errorf("local draft: %q %v", body, err)
			}
			if md, err := run.Load(root, "tele", "capture"); err != nil || md.Status != run.StatusClosed {
				t.Errorf("status after refusal: %+v %v", md, err)
			}
			writeFile(t, path, original)
			q := conversation.ReadToolRequest{Generation: generation, Name: "project_ship", Arguments: contextRequest(t, map[string]string{"project": "tele"})}
			var route string
			if err := client.Call(t.Context(), "read_tool", q, &route); err != nil || route != "pr" {
				t.Errorf("project ship after refusal: %q %v", route, err)
			}
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" {
				t.Errorf("replayed reopen refusal: %+v %v", result, err)
			}
			a.Action.ID = "restored"
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "reopened" {
				t.Fatalf("fresh reopen after restoring: %+v %v", result, err)
			}
			if md, err := run.Load(root, "tele", "capture"); err != nil || md.Status != run.StatusInProgress {
				t.Errorf("status after reopen: %+v %v", md, err)
			}
			rel := filepath.Join(run.Dir("tele", "capture"), "run.json")
			effect := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel)
			assertCommitPaths(t, root, effect, rel)
		})
	}
}

func TestRegisteredDirtyCreationLeavesTurnAvailable(t *testing.T) {
	for _, tc := range []struct {
		kind, success string
		request       any
	}{
		{"open_idea", "created", openIdeaRequest{Project: "tele", Slug: "fresh", Body: "# New idea\n", Automatic: "none"}},
		{"intent_new", "created", intentOpenRequest{"tele", "fresh", "# New intent\n"}},
		{"sdlc_new", "created", parkedRunRequest{"tele", "fresh", "# New work\n"}},
		{"start_run", "launching", startRunRequest{"tele", "fresh", "new", "# New design\n", "design"}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			root := conversationContextFixture(t)
			gittest.WriteAndCommit(t, root, "draft.md", "original", "Seed independent file")
			client, generation, message := openRegisteredToolTurn(t, root, "Create tele/fresh and check its ship policy.")
			writeFile(t, filepath.Join(root, "draft.md"), "local draft")
			a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
				Kind: tc.kind, ID: "create", MessageID: message, Target: "tele/fresh", Arguments: contextRequest(t, tc.request),
			}}
			var result conversation.ActionResult
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, "uncommitted changes") {
				t.Fatalf("dirty creation: %+v %v", result, err)
			}
			q := conversation.ReadToolRequest{Generation: generation, Name: "project_ship", Arguments: contextRequest(t, projectRequest{"tele"})}
			var route string
			if err := client.Call(t.Context(), "read_tool", q, &route); err != nil || route != "pr" {
				t.Fatalf("ship policy after refusal: %q %v", route, err)
			}
			if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "fresh"))); !os.IsNotExist(err) {
				t.Fatalf("run after refusal: %v", err)
			}
			store := &conversation.Store{Root: root}
			history, err := store.LaunchHistory(a.Action.Target)
			if err != nil || len(history) != 0 {
				t.Fatalf("launch history after refusal: %+v %v", history, err)
			}
			if b, err := os.ReadFile(filepath.Join(root, "draft.md")); err != nil || string(b) != "local draft" {
				t.Fatalf("draft: %q %v", b, err)
			}
			gittest.Run(t, root, "restore", "--", "draft.md")
			var replay conversation.ActionResult
			if err := client.Call(t.Context(), "action", a, &replay); err != nil || replay != result {
				t.Fatalf("replayed refusal: %+v %v", replay, err)
			}
			a.Action.ID = "fresh"
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != tc.success || result.Reference != a.Action.Target {
				t.Fatalf("fresh creation: %+v %v", result, err)
			}
			if _, err := run.Load(root, "tele", "fresh"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
