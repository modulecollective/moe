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
	"github.com/modulecollective/moe/internal/input"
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

func TestChoreEditRefusesLocalPromptChanges(t *testing.T) {
	for _, change := range []string{"staged prompt", "missing tracked prompt"} {
		t.Run(change, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			const committed = "# Committed prompt\n"
			const staged = "# Staged draft\n"
			before := chore.Spec{Cadence: "1d", Prompt: committed}
			if err := chore.Create(root, "tele", "check", before); err != nil {
				t.Fatal(err)
			}
			dir := chore.Dir("tele", "check")
			prompt := dir + "/prompt.md"
			abs := filepath.Join(root, prompt)
			visible := before
			indexBody := committed
			if change == "staged prompt" {
				writeFile(t, abs, staged)
				gittest.Run(t, root, "add", "--", prompt)
				writeFile(t, abs, committed)
				indexBody = staged
			} else {
				if err := os.Remove(abs); err != nil {
					t.Fatal(err)
				}
				visible.Prompt = ""
			}

			edit := registeredChoreEditor(t, root)
			next := visible
			next.Cadence = "2d"
			for range 2 {
				if got := edit("edit", visible, next); got.State != "refused" || !strings.Contains(got.Detail, prompt) {
					t.Errorf("registered edit: %+v", got)
				}
			}
			var out, stderr bytes.Buffer
			if code := Run([]string{"chore", "edit", "tele/check", "--cadence", "2d"}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), prompt) {
				t.Errorf("CLI edit: %d %s %s", code, &out, &stderr)
			}
			assertGitFile(t, root, "HEAD:"+prompt, committed)
			assertGitFile(t, root, ":"+prompt, indexBody)
			assertGitFile(t, root, "HEAD:"+dir+"/chore.json", "{\n  \"cadence\": \"1d\"\n}\n")
			if spec, err := chore.LoadSpec(root, "tele", "check"); err != nil || spec != visible {
				t.Errorf("checkout definition: %+v %v, want %+v", spec, err, visible)
			}

			gittest.Run(t, root, "restore", "--source=HEAD", "--staged", "--worktree", "--", prompt)
			next.Prompt = ""
			for range 2 {
				if got := edit("retry-restored", before, next); got.State != "edited" {
					t.Fatalf("edit restored definition: %+v", got)
				}
				ref := gittest.Output(t, root, "log", "-1", "--format=%H", "--", dir)
				assertCommitPaths(t, root, ref, dir+"/chore.json", prompt)
				assertGitFile(t, root, ref+":"+dir+"/chore.json", "{\n  \"cadence\": \"2d\"\n}\n")
				if got := gittest.Output(t, root, "ls-tree", ref, "--", prompt); got != "" {
					t.Errorf("removed prompt is in the commit: %s", got)
				}
				if spec, err := chore.LoadSpec(root, "tele", "check"); err != nil || spec != next {
					t.Errorf("saved definition: %+v %v, want %+v", spec, err, next)
				}
			}
		})
	}
}

func TestChoreEditDistinguishesUnchangedBlankPromptFromRemoval(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	if err := chore.Create(root, "tele", "check", chore.Spec{Cadence: "1d"}); err != nil {
		t.Fatal(err)
	}
	dir := chore.Dir("tele", "check")
	prompt := dir + "/prompt.md"
	const blank = "  \n"
	gittest.WriteAndCommit(t, root, prompt, blank, "Save a blank prompt")
	var out, stderr bytes.Buffer
	if code := Run([]string{"chore", "edit", "tele/check", "--cadence", "2d"}, &out, &stderr); code != 0 {
		t.Fatalf("CLI edit: %d %s %s", code, &out, &stderr)
	}
	assertCommitPaths(t, root, "HEAD", dir+"/chore.json")
	assertGitFile(t, root, "HEAD:"+prompt, blank)

	edit := registeredChoreEditor(t, root)
	before, after := chore.Spec{Cadence: "2d", Prompt: blank}, chore.Spec{Cadence: "2d"}
	if got := edit("clear-prompt", before, after); got.State != "edited" {
		t.Fatalf("clear the blank prompt: %+v", got)
	}
	ref := gittest.Output(t, root, "log", "-1", "--format=%H", "--", dir)
	assertCommitPaths(t, root, ref, prompt)
	if got := gittest.Output(t, root, "ls-tree", ref, "--", prompt); got != "" {
		t.Errorf("removed prompt is in the commit: %s", got)
	}
	if spec, err := chore.LoadSpec(root, "tele", "check"); err != nil || spec != after {
		t.Errorf("saved definition: %+v %v, want %+v", spec, err, after)
	}
}

func TestRegisteredChoreEditPreservesPromptMode(t *testing.T) {
	root := conversationContextFixture(t)
	const mode = 0751
	before := chore.Spec{Cadence: "1d", Prompt: "# Original prompt\n"}
	if err := chore.Create(root, "tele", "check", before); err != nil {
		t.Fatal(err)
	}
	dir := chore.Dir("tele", "check")
	prompt, manifest := dir+"/prompt.md", dir+"/chore.json"
	if err := os.Chmod(filepath.Join(root, prompt), mode); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", prompt)
	gittest.Commit(t, root, "Keep the prompt executable")
	edit := registeredChoreEditor(t, root)
	check := func(id string, previous, next chore.Spec, modified string) {
		t.Helper()
		for range 2 {
			if got := edit(id, previous, next); got.State != "edited" {
				t.Fatalf("registered %s: %+v", id, got)
			}
			ref := gittest.Output(t, root, "log", "-1", "--format=%H", "--", dir)
			assertCommitPaths(t, root, ref, modified)
			assertGitFile(t, root, ref+":"+prompt, next.Prompt)
			assertGitFile(t, root, ":"+prompt, next.Prompt)
			if got := gittest.Output(t, root, "ls-tree", ref, "--", prompt); !strings.HasPrefix(got, "100755 blob ") {
				t.Errorf("prompt commit mode: %s", got)
			}
			if info, err := os.Stat(filepath.Join(root, prompt)); err != nil || info.Mode().Perm() != mode {
				t.Errorf("prompt checkout mode: %v %v", info, err)
			}
			if spec, err := chore.LoadSpec(root, "tele", "check"); err != nil || spec != next {
				t.Errorf("saved definition: %+v %v, want %+v", spec, err, next)
			}
		}
	}
	rescheduled := before
	rescheduled.Cadence = "2d"
	check("cadence-only", before, rescheduled, manifest)
	revised := rescheduled
	revised.Prompt = "# Revised prompt\n"
	check("prompt-only", rescheduled, revised, prompt)
}

func registeredChoreEditor(t *testing.T, root string) func(id string, current, next chore.Spec) conversation.ActionResult {
	t.Helper()
	client, generation, message := openRegisteredToolTurn(t, root, "Update the definition for chore tele/check.")
	return func(id string, current, next chore.Spec) conversation.ActionResult {
		t.Helper()
		var rows []choreCheckResult
		q := conversation.ReadToolRequest{Generation: generation, Name: "chore_check", Arguments: contextRequest(t, map[string]string{"project": "tele"})}
		if err := client.Call(t.Context(), "read_tool", q, &rows); err != nil || len(rows) != 1 || rows[0].Spec == "" {
			t.Fatalf("chore_check: %+v %v", rows, err)
		}
		revision := chore.SpecRevision(current)
		if rows[0].Revision != revision && rows[0].Revision != chore.SpecRevision(next) {
			t.Fatalf("unexpected revision from chore_check: %+v", rows[0])
		}
		a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
			Kind: "chore_edit", ID: id, MessageID: message, Target: "tele/check",
			Arguments: contextRequest(t, choreSpecRequest{Project: "tele", Chore: "check", Revision: revision, Spec: next.Text()}),
		}}
		var result conversation.ActionResult
		if err := client.Call(t.Context(), "action", a, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
}

func TestRegisteredDirtyIdeaCloseLeavesTurnAvailable(t *testing.T) {
	root := conversationContextFixture(t)
	const original = "# Open idea\n"
	const draft = "# Local draft\n"
	if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea", SeedDocs: map[string]string{"idea": original}}); err != nil {
		t.Fatal(err)
	}
	client, generation, message := openRegisteredToolTurn(t, root, "Close tele/capture, check the project settings and note on tele/work to carry on.")
	path := filepath.Join(root, run.ContentPath("tele", "capture", "idea"))
	writeFile(t, path, draft)
	closeAction := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
		Kind: "idea_close", ID: "close", MessageID: message, Target: "tele/capture",
		Arguments: contextRequest(t, runTargetRequest{"tele", "capture"}),
	}}
	var result conversation.ActionResult
	if err := client.Call(t.Context(), "action", closeAction, &result); err != nil || result.State != "refused" || !strings.Contains(result.Detail, "uncommitted changes") {
		t.Errorf("dirty idea close: %+v %v", result, err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != draft {
		t.Errorf("local draft: %q %v", body, err)
	}
	if md, err := run.Load(root, "tele", "capture"); err != nil || md.Status != run.StatusInProgress {
		t.Errorf("idea status after refusal: %+v %v", md, err)
	}
	writeFile(t, path, original)
	q := conversation.ReadToolRequest{Generation: generation, Name: "project_ship", Arguments: contextRequest(t, map[string]string{"project": "tele"})}
	var route string
	if err := client.Call(t.Context(), "read_tool", q, &route); err != nil || route != "pr" {
		t.Errorf("project ship after refusal: %q %v", route, err)
	}
	note := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
		Kind: "note_run", ID: "note", MessageID: message, Target: "tele/work",
		Arguments: contextRequest(t, map[string]string{"project": "tele", "run": "work", "text": "Carry on."}),
	}}
	if err := client.Call(t.Context(), "action", note, &result); err != nil || result.State != "pending delivery" {
		t.Errorf("note after refusal: %+v %v", result, err)
	}
	if log, err := input.Load(root, "tele", "work"); err != nil || len(log.Notes) != 1 || log.Notes[0].Text != "Carry on." {
		t.Errorf("saved note: %+v %v", log, err)
	}
	if err := client.Call(t.Context(), "action", closeAction, &result); err != nil || result.State != "refused" {
		t.Errorf("replayed close refusal: %+v %v", result, err)
	}
	closeAction.Action.ID = "close-restored"
	if err := client.Call(t.Context(), "action", closeAction, &result); err != nil || result.State != "closed" {
		t.Errorf("fresh close after restoring: %+v %v", result, err)
	}
	if md, err := run.Load(root, "tele", "capture"); err != nil || md.Status != run.StatusClosed {
		t.Errorf("idea status after close: %+v %v", md, err)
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
