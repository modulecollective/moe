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
	"github.com/modulecollective/moe/internal/journal"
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

func TestUnchangedLoreRequiresCommittedTarget(t *testing.T) {
	const rel = "lore/wire.md"
	const original = "# Wire\n\nFirst fact.\n"
	const draft = "# Wire\n\nLocal fact.\n"
	for _, caller := range []string{"cli", "registered"} {
		for _, kind := range []string{"unstaged", "staged", "assume-unchanged", "skip-worktree", "cached stat"} {
			t.Run(caller+"/"+kind, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				gittest.WriteAndCommit(t, root, "other.md", "old", "Seed independent file")
				gittest.WriteAndCommit(t, root, rel, original, "Seed lore")
				loreCommit := gittest.HeadSHA(t, root)
				var client conversation.Client
				var generation, message string
				if caller == "registered" {
					client, generation, message = openRegisteredToolTurn(t, root, "Save lore/wire.")
				}
				writeFile(t, filepath.Join(root, "other.md"), "unrelated draft")
				indexBody := original
				oldTime := time.Unix(1600000000, 0)
				path := filepath.Join(root, rel)
				switch kind {
				case "cached stat":
					gittest.Run(t, root, "config", "core.trustctime", "false")
					if err := os.Chtimes(path, oldTime, oldTime); err != nil {
						t.Fatal(err)
					}
					gittest.Run(t, root, "add", "--", rel)
				case "staged":
					indexBody = "different staged fact\n"
					writeFile(t, filepath.Join(root, rel), indexBody)
					gittest.Run(t, root, "add", "--", rel)
				case "assume-unchanged", "skip-worktree":
					gittest.Run(t, root, "update-index", "--"+kind, "--", rel)
				}
				writeFile(t, path, draft)
				if kind == "cached stat" {
					if err := os.Chtimes(path, oldTime, oldTime); err != nil {
						t.Fatal(err)
					}
					if status := gittest.Output(t, root, "status", "--porcelain", "--", rel); status != "" {
						t.Fatalf("expected Git to trust the cached file stat: %s", status)
					}
				}
				edit := func(id, body, want string) {
					t.Helper()
					revision := documentRevision([]byte(body))
					if caller == "cli" {
						var out, stderr bytes.Buffer
						code := runCLIWithReferenceBody(t, []string{"lore", "edit", "wire", "--revision", revision}, body, &out, &stderr)
						if want == "refused" {
							if code != 1 || !strings.Contains(stderr.String(), "journal: "+rel) {
								t.Fatalf("lore draft: %d %s %s", code, &out, &stderr)
							}
						} else if code != 0 || strings.TrimSpace(out.String()) != "unchanged lore/wire" {
							t.Fatalf("clean lore: %d %s %s", code, &out, &stderr)
						}
						return
					}
					a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
						Kind: "lore_edit", ID: id, MessageID: message, Target: "lore/wire",
						Arguments: contextRequest(t, referenceWriteRequest{Slug: "wire", Revision: revision, Body: body}),
					}}
					var result conversation.ActionResult
					if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != want ||
						(want == "refused" && !strings.Contains(result.Detail, "journal: "+rel)) {
						t.Fatalf("registered edit: %+v %v", result, err)
					}
				}
				edit("edit", draft, "refused")
				assertGitFile(t, root, "HEAD:"+rel, original)
				assertGitFile(t, root, ":"+rel, indexBody)
				if b, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(b) != draft {
					t.Fatalf("working draft: %q %v", b, err)
				}
				if kind == "assume-unchanged" || kind == "skip-worktree" {
					gittest.Run(t, root, "update-index", "--no-"+kind, "--", rel)
				}
				gittest.Run(t, root, "restore", "--source=HEAD", "--staged", "--", rel)
				writeFile(t, path, original)
				if caller == "registered" {
					edit("edit", draft, "refused")
				}
				edit("fresh", original, "unchanged")
				if got := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel); got != loreCommit {
					t.Fatalf("unexpected lore commit %s", got)
				}
				if b, err := os.ReadFile(filepath.Join(root, "other.md")); err != nil || string(b) != "unrelated draft" {
					t.Fatalf("unrelated draft: %q %v", b, err)
				}
			})
		}
	}
}

func TestUnchangedLoreCheckoutEvidence(t *testing.T) {
	const rel = "lore/wire.md"
	const attributesFile = ".gitattributes"
	const originalAttributes = "# Lore uses the default attributes.\n"
	const markdown = "# Wire\n\nOriginal.\n"
	const frontmatter = "---\ntitle: Wire\napplies-when: checking checkout evidence\n---\n\n"
	const original = frontmatter + markdown
	const replaced = frontmatter + "# Wire\n\nReplaced.\n"
	const restoreOriginal = "sed s/Replaced/Original/g"
	const smudgeReplacement = "sed s/Original/Replaced/g"
	for _, tc := range []struct {
		name, attributes, clean, smudge string
		checkout, draft                 string
		localAttributes                 string
	}{
		{
			name: "lossy clean filter", attributes: "filter=normalize",
			clean: restoreOriginal, checkout: original, draft: replaced,
		},
		{
			name: "unstaged attributes", attributes: "filter=normalize",
			clean: restoreOriginal, smudge: smudgeReplacement,
			checkout: original, draft: replaced, localAttributes: "unstaged",
		},
		{
			name: "staged attributes", attributes: "filter=normalize",
			clean: restoreOriginal, smudge: smudgeReplacement,
			checkout: original, draft: replaced, localAttributes: "staged",
		},
		{
			name: "CRLF", attributes: "text eol=crlf",
			checkout: strings.ReplaceAll(original, "\n", "\r\n"),
		},
		{
			name: "round-trip filter", attributes: "filter=normalize",
			clean: "sed s/Checkout/Original/g", smudge: "sed s/Original/Checkout/g",
			checkout: frontmatter + "# Wire\n\nCheckout.\n",
		},
	} {
		for _, caller := range []string{"cli", "registered"} {
			t.Run(caller+"/"+tc.name, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				gittest.Run(t, root, "config", "core.autocrlf", "false")
				attributes := rel + " " + tc.attributes + "\n"
				committedAttributes := attributes
				if tc.localAttributes != "" {
					committedAttributes = originalAttributes
				}
				gittest.WriteAndCommit(t, root, attributesFile, committedAttributes, "Set lore attributes")
				if tc.clean != "" {
					gittest.Run(t, root, "config", "filter.normalize.clean", tc.clean)
				}
				if tc.smudge != "" {
					gittest.Run(t, root, "config", "filter.normalize.smudge", tc.smudge)
				}
				var out, stderr bytes.Buffer
				args := []string{"lore", "add", "wire", "--title", "Wire", "--applies-when", "checking checkout evidence"}
				if code := runCLIWithReferenceBody(t, args, "Original.\n", &out, &stderr); code != 0 {
					t.Fatalf("CLI add: %d %s %s", code, &out, &stderr)
				}
				loreCommit := gittest.HeadSHA(t, root)
				path := filepath.Join(root, rel)
				restoreCheckout := func() {
					t.Helper()
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					gittest.Run(t, root, "restore", "--worktree", "--", rel)
				}
				restoreCheckout()
				var client conversation.Client
				var generation, message string
				if caller == "registered" {
					client, generation, message = openRegisteredToolTurn(t, root, "Save the exact lore/wire text.")
				}
				read := func(want string) referenceDocument {
					t.Helper()
					var out, stderr bytes.Buffer
					var doc referenceDocument
					if code := Run([]string{"lore", "read", "wire"}, &out, &stderr); code != 0 {
						t.Fatalf("CLI read: %d %s", code, &stderr)
					}
					if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.Body != want {
						t.Fatalf("CLI read body: %q %v, want %q", doc.Body, err, want)
					}
					return doc
				}
				assertUnmodified := func() {
					t.Helper()
					assertGitFile(t, root, "HEAD:"+rel, original)
					assertGitFile(t, root, ":"+rel, original)
					if got := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel); got != loreCommit {
						t.Errorf("unexpected lore commit %s", got)
					}
				}
				edit := func(id string, doc referenceDocument, want string) {
					t.Helper()
					body := doc.Body[strings.Index(doc.Body, "# Wire"):]
					if caller == "cli" {
						var out, stderr bytes.Buffer
						args := []string{"lore", "edit", "wire", "--revision", doc.Revision}
						code := runCLIWithReferenceBody(t, args, body, &out, &stderr)
						if want == "refused" {
							if code != 1 || !strings.Contains(stderr.String(), "journal: "+rel) {
								t.Errorf("CLI draft: %d %s %s", code, &out, &stderr)
							}
						} else if code != 0 || out.String() != "unchanged lore/wire\n" {
							t.Errorf("CLI unchanged: %d %s %s", code, &out, &stderr)
						}
						return
					}
					action := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
						Kind: "lore_edit", ID: id, MessageID: message, Target: "lore/wire",
						Arguments: contextRequest(t, referenceWriteRequest{Slug: "wire", Revision: doc.Revision, Body: body}),
					}}
					var result conversation.ActionResult
					if err := client.Call(t.Context(), "action", action, &result); err != nil || result.State != want ||
						(want == "refused" && !strings.Contains(result.Detail, "journal: "+rel)) {
						t.Errorf("registered edit: %+v %v, want %s", result, err, want)
					}
					q := conversation.ReadToolRequest{Generation: generation, Name: "project_ship", Arguments: contextRequest(t, projectRequest{"tele"})}
					var route string
					if err := client.Call(t.Context(), "read_tool", q, &route); err != nil || route != "pr" {
						t.Errorf("project ship after lore edit: %q %v", route, err)
					}
				}
				read(tc.checkout)
				if tc.draft != "" {
					indexAttributes := committedAttributes
					if tc.localAttributes != "" {
						writeFile(t, filepath.Join(root, attributesFile), attributes)
						if tc.localAttributes == "staged" {
							gittest.Run(t, root, "add", "--", attributesFile)
							indexAttributes = attributes
						}
					}
					writeFile(t, path, tc.draft)
					if status := gittest.Output(t, root, "status", "--porcelain", "--", rel); status != "" {
						t.Fatalf("expected clean status after filtering the draft: %s", status)
					}
					draft := read(tc.draft)
					edit("draft", draft, "refused")
					read(tc.draft)
					assertUnmodified()
					if tc.localAttributes != "" {
						assertGitFile(t, root, "HEAD:"+attributesFile, committedAttributes)
						assertGitFile(t, root, ":"+attributesFile, indexAttributes)
						if b, err := os.ReadFile(filepath.Join(root, attributesFile)); err != nil || string(b) != attributes {
							t.Fatalf("working attributes: %q %v", b, err)
						}
						gittest.Run(t, root, "restore", "--source=HEAD", "--staged", "--worktree", "--", attributesFile)
					}
					restoreCheckout()
					if caller == "registered" {
						edit("draft", draft, "refused")
					}
				}
				// A checkout Git smudged differs from HEAD's bytes, so the
				// byte-exact journal refuses it as unsettled (condition 5).
				fresh := "unchanged"
				if tc.checkout != original {
					fresh = "refused"
				}
				edit("fresh", read(tc.checkout), fresh)
				read(tc.checkout)
				assertUnmodified()
			})
		}
	}
}

func TestLocalLoreCommitOutcome(t *testing.T) {
	const rel = "lore/wire.md"
	const original = "# Wire\n\nOriginal.\n"
	const replacement = "# Wire\n\nReplacement.\n"
	for _, tc := range []struct {
		outcome, count, diagnostic string
		code                       int
	}{
		{"lost reply", "1", "", 0},
		{"rejected", "0", "test commit rejected by hook", 1},
		{"ambiguous", "2", journal.ErrOutcomeUnknown.Error(), 1},
		// Byte-exact journal paths: conversion is refused (condition 7).
		{"normalized to original", "0", "Git would convert", 1},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			gittest.WriteAndCommit(t, root, rel, original, "Seed lore")
			gittest.WriteAndCommit(t, root, "other.md", "original", "Seed independent file")
			writeFile(t, filepath.Join(root, "other.md"), "staged")
			gittest.Run(t, root, "add", "other.md")
			writeFile(t, filepath.Join(root, "other.md"), "local")
			switch tc.outcome {
			case "rejected":
				rejectParityCommit(t, root, "Edit lore/wire")
			case "normalized to original":
				// Repository-local attributes leave the unrelated staged file alone.
				info := gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "info/attributes")
				writeFile(t, info, rel+" filter=normalize\n")
				gittest.Run(t, root, "config", "filter.normalize.clean", "sed s/Replacement/Original/g")
			default:
				if tc.outcome == "ambiguous" {
					advanceAfterCommit(t, root)
				}
				gittest.LoseCommitAcknowledgment(t, "Edit lore/wire")
			}
			before := gittest.HeadSHA(t, root)
			var out, stderr bytes.Buffer
			code := runCLIWithReferenceBody(t, []string{"lore", "edit", "wire", "--revision", documentRevision([]byte(original))}, replacement, &out, &stderr)
			if code != tc.code || !strings.Contains(stderr.String(), tc.diagnostic) || (code == 0 && strings.TrimSpace(out.String()) != "edited lore/wire") {
				t.Fatalf("CLI edit: %d %s %s", code, &out, &stderr)
			}
			if count := gittest.Output(t, root, "rev-list", "--count", before+"..HEAD"); count != tc.count {
				t.Fatalf("edit added %s commits, want %s", count, tc.count)
			}
			want := replacement
			if tc.count == "0" {
				want = original
			}
			assertGitFile(t, root, "HEAD:"+rel, want)
			if tc.outcome == "ambiguous" {
				// Outcome unknown: the checkout is preserved, not published.
				want = original
			}
			assertGitFile(t, root, ":"+rel, want)
			assertGitFile(t, root, "HEAD:other.md", "original")
			assertGitFile(t, root, ":other.md", "staged")
			for path, content := range map[string]string{rel: want, "other.md": "local"} {
				if b, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(b) != content {
					t.Fatalf("working %s: %q %v, want %q", path, b, err, content)
				}
			}
		})
	}
}
