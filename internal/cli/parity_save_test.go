package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

func TestCLICaptureEditorPreservesStagedCanvas(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "unchanged"
		if changed {
			name = "changed"
		}
		t.Run(name, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			const before = "# Opened canvas\n"
			if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea", SeedDocs: map[string]string{"idea": before}}); err != nil {
				t.Fatal(err)
			}
			rel := run.ContentPath("tele", "capture", "idea")
			t.Setenv("TEST_CANVAS", rel)
			head := gittest.HeadSHA(t, root)
			editor := filepath.Join(t.TempDir(), "editor")
			script := `#!/bin/sh
set -eu
printf '# Staged separately\n' > "$MOE_HOME/$TEST_CANVAS"
git -C "$MOE_HOME" add -- "$TEST_CANVAS"
cat "$1" > "$MOE_HOME/$TEST_CANVAS"
`
			if changed {
				script += "printf '# Edited draft\\n' > \"$1\"\n"
			}
			if err := os.WriteFile(editor, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("VISUAL", editor)
			var out, stderr bytes.Buffer
			code := Run([]string{"idea", "edit", "tele/capture"}, &out, &stderr)
			if changed {
				_, draft, ok := strings.Cut(stderr.String(), "your edited canvas is preserved at ")
				if !ok {
					t.Fatalf("save did not retain the edited draft: %d %s %s", code, &out, &stderr)
				}
				draft = strings.TrimSpace(draft)
				t.Cleanup(func() { os.RemoveAll(filepath.Dir(draft)) })
				if body, err := os.ReadFile(draft); err != nil || string(body) != "# Edited draft\n" {
					t.Fatalf("retained draft: %q %v", body, err)
				}
				if code != 1 || !strings.Contains(stderr.String(), "canvas has staged changes") {
					t.Errorf("conflicting save: %d %s %s", code, &out, &stderr)
				}
			} else if code != 0 || !strings.Contains(out.String(), "idea tele/capture unchanged") {
				t.Errorf("unchanged save: %d %s %s", code, &out, &stderr)
			}
			assertGitFile(t, root, "HEAD:"+rel, before)
			assertGitFile(t, root, ":"+rel, "# Staged separately\n")
			if body, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(body) != before || gittest.HeadSHA(t, root) != head {
				t.Fatalf("capture save changed HEAD or working canvas: %q %v", body, err)
			}
		})
	}
}

func TestCLIChoreEditScopesCommitAndRecovery(t *testing.T) {
	for _, outcome := range []string{"success", "lost acknowledgement", "refused commit"} {
		t.Run(outcome, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			const prompt = "# Check\n"
			if err := chore.Create(root, "tele", "check", chore.Spec{Cadence: "1d", Prompt: prompt}); err != nil {
				t.Fatal(err)
			}
			head := gittest.HeadSHA(t, root)
			dir := chore.Dir("tele", "check")
			manifest, draft := dir+"/chore.json", dir+"/notes.md"
			writeFile(t, filepath.Join(root, draft), "private draft\n")
			switch outcome {
			case "lost acknowledgement":
				gittest.LoseCommitAcknowledgment(t)
			case "refused commit":
				hooks := t.TempDir()
				writeFile(t, filepath.Join(hooks, "commit-msg"), "#!/bin/sh\nexit 1\n")
				if err := os.Chmod(filepath.Join(hooks, "commit-msg"), 0700); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, root, "config", "core.hooksPath", hooks)
			}
			var out, stderr bytes.Buffer
			code := Run([]string{"chore", "edit", "tele/check", "--cadence", "2d"}, &out, &stderr)
			cadence := "2d"
			if outcome == "refused commit" {
				cadence = "1d"
				if code != 1 || !strings.Contains(stderr.String(), "nothing recorded") || gittest.HeadSHA(t, root) != head {
					t.Errorf("refused edit: %d %s %s", code, &out, &stderr)
				}
			} else {
				if code != 0 || !strings.Contains(out.String(), "edited chore tele/check") {
					t.Errorf("saved edit: %d %s %s", code, &out, &stderr)
				}
			}
			expected := "{\n  \"cadence\": \"" + cadence + "\"\n}\n"
			for path, want := range map[string]string{manifest: expected, dir + "/prompt.md": prompt} {
				assertGitFile(t, root, "HEAD:"+path, want)
				assertGitFile(t, root, ":"+path, want)
				if body, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(body) != want {
					t.Errorf("working %s: %q %v", path, body, err)
				}
			}
			if got := gittest.Output(t, root, "status", "--porcelain", "--untracked-files=all"); got != "?? "+draft {
				t.Errorf("status = %q, want the untracked draft alone", got)
			}
			if body, err := os.ReadFile(filepath.Join(root, draft)); err != nil || string(body) != "private draft\n" {
				t.Errorf("draft: %q %v", body, err)
			}
			if outcome != "refused commit" {
				assertCommitPaths(t, root, "HEAD", manifest)
			}
		})
	}
}

func TestRegisteredChoreRemovalPreservesMissingTrackedPrompt(t *testing.T) {
	for _, change := range []string{"unstaged", "staged", "assume-unchanged", "skip-worktree"} {
		t.Run(change, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			const original = "# Committed prompt\n"
			if err := chore.Create(root, "tele", "check", chore.Spec{Cadence: "1d", Prompt: original}); err != nil {
				t.Fatal(err)
			}
			dir := chore.Dir("tele", "check")
			prompt := dir + "/prompt.md"
			switch change {
			case "assume-unchanged", "skip-worktree":
				gittest.Run(t, root, "update-index", "--"+change, "--", prompt)
			}
			if err := os.Remove(filepath.Join(root, prompt)); err != nil {
				t.Fatal(err)
			}
			if change == "staged" {
				gittest.Run(t, root, "add", "-u", "--", prompt)
			}
			index := gittest.Output(t, root, "ls-files", "-v", "--stage", "--", dir)
			client, generation, message := openRegisteredToolTurn(t, root, "Remove chore tele/check.")
			head := gittest.HeadSHA(t, root)
			var rows []choreCheckResult
			q := conversation.ReadToolRequest{Generation: generation, Name: "chore_check", Arguments: contextRequest(t, map[string]string{"project": "tele"})}
			if err := client.Call(t.Context(), "read_tool", q, &rows); err != nil || len(rows) != 1 || rows[0].Revision == "" {
				t.Fatalf("chore_check: %+v %v", rows, err)
			}
			a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
				Kind: "chore_rm", ID: "remove", MessageID: message, Target: "tele/check",
				Arguments: contextRequest(t, map[string]string{"project": "tele", "chore": "check", "revision": rows[0].Revision}),
			}}
			for range 2 {
				var result conversation.ActionResult
				if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, prompt) {
					t.Fatalf("chore_rm: %+v %v", result, err)
				}
			}
			var out, stderr bytes.Buffer
			if code := Run([]string{"chore", "rm", "tele/check"}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), prompt) {
				t.Errorf("CLI chore rm: %d %s %s", code, &out, &stderr)
			}
			assertGitFile(t, root, "HEAD:"+prompt, original)
			if _, err := os.Stat(filepath.Join(root, prompt)); !os.IsNotExist(err) {
				t.Errorf("local prompt deletion was changed: %v", err)
			}
			if got := gittest.Output(t, root, "ls-files", "-v", "--stage", "--", dir); got != index {
				t.Fatalf("removal refusal changed the index: %q, want %q", got, index)
			}
			if got := gittest.Output(t, root, "log", "--format=%h", head+"..HEAD", "--", dir); got != "" {
				t.Fatalf("removal refusal created definition commits: %s", got)
			}
			switch change {
			case "staged":
				gittest.Run(t, root, "restore", "--staged", "--", prompt)
			case "assume-unchanged", "skip-worktree":
				gittest.Run(t, root, "update-index", "--no-"+change, "--", prompt)
			}
			writeFile(t, filepath.Join(root, prompt), original)
			if err := client.Call(t.Context(), "read_tool", q, &rows); err != nil || len(rows) != 1 {
				t.Fatalf("read restored definition: %+v %v", rows, err)
			}
			a.Action.ID = "remove-restored"
			a.Action.Arguments = contextRequest(t, map[string]string{"project": "tele", "chore": "check", "revision": rows[0].Revision})
			var result conversation.ActionResult
			if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != "removed" {
				t.Fatalf("remove restored definition: %+v %v", result, err)
			}
			effect := gittest.Output(t, root, "log", "-1", "--format=%H", "--", dir)
			assertCommitPaths(t, root, effect, dir+"/chore.json", prompt)
			if _, err := os.Stat(filepath.Join(root, dir)); !os.IsNotExist(err) {
				t.Errorf("removed definition directory remains: %v", err)
			}
		})
	}
}

func TestRegisteredWorkflowLogReturnsNextCursor(t *testing.T) {
	root := conversationContextFixture(t)
	writeThread(t, root, "tele", "work", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"first message"}}`,
		`{"type":"assistant","timestamp":"2026-05-16T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"final message"}]}}`,
	})
	client, generation, _ := openRegisteredToolTurn(t, root, "Read the design transcript for tele/work.")
	args := map[string]any{"project": "tele", "run": "work", "stage": "design", "limit": 1}
	for i, expected := range []string{"first message", "final message"} {
		q := conversation.ReadToolRequest{Generation: generation, Name: "sdlc_log", Arguments: contextRequest(t, args)}
		var page workflowLogResult
		if err := client.Call(t.Context(), "read_tool", q, &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Events) != 1 || page.Events[0].Text != expected || page.Agent != "claude" {
			t.Fatalf("page %d: %+v", i, page)
		}
		if want := []int{1, 0}[i]; page.Next != want {
			t.Fatalf("page %d, next = %d, want %d", i, page.Next, want)
		}
		args["offset"] = page.Next
	}
}

func assertGitFile(t *testing.T, root, object, want string) {
	t.Helper()
	if got, err := git.Output(root, "show", object); err != nil || got != want {
		t.Errorf("%s = %q, %v; want %q", object, got, err, want)
	}
}

func openRegisteredToolTurn(t *testing.T, root, text string) (conversation.Client, string, string) {
	t.Helper()
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	entered := make(chan string, 1)
	c, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{
		Catalog: mustCommandCatalog(root),
		Worker: func(ctx context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
			if err := emit(conversation.Status, conversation.TurnStatus{State: "replying"}); err != nil {
				return conversation.WorkerResult{}, err
			}
			entered <- x.Generation
			<-ctx.Done()
			return conversation.WorkerResult{}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := conversation.ListenEndpoint(c); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	turn, err := c.Submit("request", text)
	if err != nil {
		t.Fatal(err)
	}
	var message conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &message); err != nil {
		t.Fatal(err)
	}
	select {
	case generation := <-entered:
		return conversation.Client{Root: root}, generation, message.MessageID
	case <-time.After(5 * time.Second):
		t.Fatal("conversation worker did not start")
	}
	return conversation.Client{}, "", ""
}
