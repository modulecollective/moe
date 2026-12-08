package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
)

// fakeChoreEditor installs a $EDITOR that records the buffer it was
// handed and replaces it with replacement. It returns the path the
// handed-in buffer is copied to.
func fakeChoreEditor(t *testing.T, replacement string) string {
	t.Helper()
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	repl := filepath.Join(dir, "replacement")
	if err := os.WriteFile(repl, []byte(replacement), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "editor")
	body := "#!/bin/sh\ncp \"$1\" '" + seen + "'\ncp '" + repl + "' \"$1\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", script)
	return seen
}

// editorMustNotRun makes any editor launch fail the test loudly.
func editorMustNotRun(t *testing.T) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "editor")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", script)
	t.Cleanup(func() {
		if _, err := os.Stat(marker); err == nil {
			t.Error("the editor ran")
		}
	})
}

func readChoreJSON(t *testing.T, root, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "projects/moe/chores", name, "chore.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestChoreEditOneFlagChangesOneKey(t *testing.T) {
	root := seedChoreRootWith(t, "7d")
	editorMustNotRun(t)
	var out, errb bytes.Buffer
	if code := runChoreEdit([]string{"moe/readme-refresh", "--cooldown", "30d"}, &out, &errb); code != 0 {
		t.Fatalf("edit = %d: %s", code, errb.String())
	}
	if got := readChoreJSON(t, root, "readme-refresh"); got != "{\n  \"trigger\": \"README.md\",\n  \"cooldown\": \"30d\"\n}\n" {
		t.Fatalf("chore.json = %q", got)
	}
	if subj := gittest.Output(t, root, "log", "-1", "--format=%s"); strings.TrimSpace(subj) != "Edit chore moe/readme-refresh" {
		t.Errorf("subject %q", subj)
	}
	// An empty value clears the field.
	if code := runChoreEdit([]string{"--cooldown", "", "moe/readme-refresh"}, &out, &errb); code != 0 {
		t.Fatalf("clear = %d: %s", code, errb.String())
	}
	if got := readChoreJSON(t, root, "readme-refresh"); got != "{\n  \"trigger\": \"README.md\"\n}\n" {
		t.Fatalf("chore.json after clear = %q", got)
	}
	// Switching family in one call.
	if code := runChoreEdit([]string{"moe/readme-refresh", "--when", "docs drifted", "--trigger", ""}, &out, &errb); code != 0 {
		t.Fatalf("family switch = %d: %s", code, errb.String())
	}
	if got := readChoreJSON(t, root, "readme-refresh"); got != "{\n  \"when\": \"docs drifted\"\n}\n" {
		t.Fatalf("chore.json after switch = %q", got)
	}
}

func TestChoreEditRefusesUnregisteredWorkflow(t *testing.T) {
	root := seedChoreRoot(t)
	editorMustNotRun(t)
	before := gittest.Output(t, root, "rev-parse", "HEAD")
	var out, errb bytes.Buffer
	if code := runChoreEdit([]string{"moe/readme-refresh", "--workflow", "no-such"}, &out, &errb); code != 1 {
		t.Fatalf("edit = %d, want 1", code)
	}
	if !strings.Contains(errb.String(), "no-such") {
		t.Errorf("stderr %q", errb.String())
	}
	if gittest.Output(t, root, "rev-parse", "HEAD") != before {
		t.Fatal("committed")
	}
}

func TestChoreNewWritesWhatTheEditorReturns(t *testing.T) {
	root := seedChoreRoot(t)
	seen := fakeChoreEditor(t, "trigger:\ncadence: 30d\ncooldown: 30d\nwhen:\nworkflow:\n---\n# prices\n\nrefresh them\n")
	var out, errb bytes.Buffer
	if code := runChoreNew([]string{"moe/prices", "--cadence", "30d"}, &out, &errb); code != 0 {
		t.Fatalf("new = %d: %s", code, errb.String())
	}
	handed, _ := os.ReadFile(seen)
	if string(handed) != "trigger:\ncadence: 30d\ncooldown:\nwhen:\nonce_if_missing:\nworkflow:\n---\n# prices\n" {
		t.Errorf("editor was handed %q", handed)
	}
	s, err := chore.LoadSpec(root, "moe", "prices")
	if err != nil {
		t.Fatal(err)
	}
	if s != (chore.Spec{Cadence: "30d", Cooldown: "30d", Prompt: "# prices\n\nrefresh them\n"}) {
		t.Fatalf("spec %+v", s)
	}
	if !strings.Contains(out.String(), "added chore moe/prices") {
		t.Errorf("stdout %q", out.String())
	}
}

func TestChoreNewRefusesBeforeTheEditor(t *testing.T) {
	seedChoreRoot(t)
	editorMustNotRun(t)
	for _, args := range [][]string{
		{"moe/Bad_Name"},
		{"moe/x", "--cadence", "soon"},
		{"moe/x", "--trigger", "["},
		{"moe/x", "--workflow", "no-such"},
		{"moe/readme-refresh"}, // exists
		{"ghost/x"},            // no project
	} {
		var out, errb bytes.Buffer
		if code := runChoreNew(args, &out, &errb); code == 0 {
			t.Errorf("%v: accepted", args)
		}
	}
}

func TestChoreNewKeepsTextOnARefusedSave(t *testing.T) {
	root := seedChoreRoot(t)
	// Both families: parses, then Validate refuses.
	typed := "trigger: *.go\ncadence:\ncooldown:\nwhen: it rains\nworkflow:\n---\nmy careful words\n"
	fakeChoreEditor(t, typed)
	before := gittest.Output(t, root, "rev-parse", "HEAD")
	var out, errb bytes.Buffer
	if code := runChoreNew([]string{"moe/x"}, &out, &errb); code != 1 {
		t.Fatalf("new = %d, want 1", code)
	}
	if gittest.Output(t, root, "rev-parse", "HEAD") != before {
		t.Fatal("committed")
	}
	_, path, ok := strings.Cut(errb.String(), "preserved at ")
	if !ok {
		t.Fatalf("no preserved path in %q", errb.String())
	}
	b, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil || string(b) != typed {
		t.Fatalf("preserved %q, %v", b, err)
	}
	if !strings.Contains(errb.String(), "exclusive") {
		t.Errorf("stderr should say why: %q", errb.String())
	}
}

func TestChoreEditInEditorAndRm(t *testing.T) {
	root := seedChoreRoot(t)
	fakeChoreEditor(t, "trigger: docs/*\ncadence:\ncooldown:\nwhen:\nworkflow:\n---\n# docs\n")
	var out, errb bytes.Buffer
	if code := runChoreEdit([]string{"moe/readme-refresh"}, &out, &errb); code != 0 {
		t.Fatalf("edit = %d: %s", code, errb.String())
	}
	if s, _ := chore.LoadSpec(root, "moe", "readme-refresh"); s != (chore.Spec{Trigger: "docs/*", Prompt: "# docs\n"}) {
		t.Fatalf("spec %+v", s)
	}
	if code := runChoreRm([]string{"moe/readme-refresh"}, &out, &errb); code != 0 {
		t.Fatalf("rm = %d: %s", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(root, "projects/moe/chores/readme-refresh")); !os.IsNotExist(err) {
		t.Fatalf("still there: %v", err)
	}
	if code := runChoreRm([]string{"moe/readme-refresh"}, &out, &errb); code != 1 {
		t.Fatalf("second rm = %d, want 1", code)
	}
}

// Removing a chore whose run is still open leaves the run working:
// the gathers that read chores and runs both carry on.
func TestChoreRmWithOpenRun(t *testing.T) {
	root := seedChoreRoot(t)
	if _, err := openChoreInProcess(root, "moe", "readme-refresh", choreOpenForced); err != nil {
		t.Fatal(err)
	}
	openRun := choreOpenRun(t, root, "readme-refresh")
	if openRun == "" {
		t.Fatal("no open run")
	}
	var out, errb bytes.Buffer
	if code := runChoreRm([]string{"moe/readme-refresh"}, &out, &errb); code != 0 {
		t.Fatalf("rm = %d: %s", code, errb.String())
	}
	states, err := gatherChoreStates(root, "")
	if err != nil || len(states) != 0 {
		t.Fatalf("states %v, %v", states, err)
	}
	if _, err := gatherDashSnapshot(root, time.Now(), dashFilter{}); err != nil {
		t.Fatalf("dash gather after rm: %v", err)
	}
}

// An editor save that changes nothing commits nothing and says so.
func TestChoreEditUnchangedSaysSo(t *testing.T) {
	root := seedChoreRoot(t)
	cur, err := chore.LoadSpec(root, "moe", "readme-refresh")
	if err != nil {
		t.Fatal(err)
	}
	fakeChoreEditor(t, cur.Text())
	before := gittest.Output(t, root, "rev-parse", "HEAD")
	var out, errb bytes.Buffer
	if code := runChoreEdit([]string{"moe/readme-refresh"}, &out, &errb); code != 0 {
		t.Fatalf("edit = %d: %s", code, errb.String())
	}
	if gittest.Output(t, root, "rev-parse", "HEAD") != before {
		t.Fatal("an unchanged save committed")
	}
	if !strings.Contains(out.String(), "moe/readme-refresh unchanged") {
		t.Fatalf("stdout %q", out.String())
	}
}

// Saving the prefilled form untouched still registers the chore, and
// says so: the seed is a proposal, not the definition on disk.
func TestChoreNewWithAnUntouchedFormSaysAdded(t *testing.T) {
	root := seedChoreRoot(t)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "true")
	var out, errb bytes.Buffer
	if code := runChoreNew([]string{"moe/prices", "--cadence", "30d"}, &out, &errb); code != 0 {
		t.Fatalf("new = %d: %s", code, errb.String())
	}
	if _, err := chore.LoadSpec(root, "moe", "prices"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "added chore moe/prices") {
		t.Fatalf("stdout %q", out.String())
	}
}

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

			gittest.WriteFile(t, abs, draft)
			create("draft-present", true)
			gittest.WriteFile(t, filepath.Join(root, ".git", "info", "exclude"), "/"+prompt+"\n")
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
			gittest.WriteFile(t, filepath.Join(root, ".git", "info", "exclude"), "")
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

func TestChoreMutationRefusesFIFOAndReleasesJournal(t *testing.T) {
	spec := chore.Spec{Cadence: "1d", Prompt: "# Check\n"}
	for _, mode := range []string{"new", "edit"} {
		for _, leaf := range []string{"chore.json", "prompt.md"} {
			t.Run(mode+"/"+leaf, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				dir := filepath.Join(root, chore.Dir("tele", "check"))
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
				q := choreSpecRequest{Project: "tele", Chore: "check", Spec: spec.Text()}
				var sibling, siblingBody string
				if mode == "edit" {
					if err := chore.Create(root, "tele", "check", spec); err != nil {
						t.Fatal(err)
					}
					q.Revision = chore.SpecRevision(spec)
					sibling = "chore.json"
					if leaf == sibling {
						sibling = "prompt.md"
					}
					body, err := os.ReadFile(filepath.Join(dir, sibling))
					if err != nil {
						t.Fatal(err)
					}
					siblingBody = string(body)
				}
				path := filepath.Join(dir, leaf)
				if mode == "edit" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
				if err := syscall.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
				toolName := "chore_" + mode
				a := conversation.Action{Kind: toolName, Target: "tele/check", Arguments: contextRequest(t, q)}
				origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "chore"}
				before := gittest.HeadSHA(t, root)
				result, err := testTool(mustCommandCatalog(root), toolName).Apply(t.Context(), a, origin)
				if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "not a regular file") || !strings.Contains(result.Detail, leaf) {
					t.Fatalf("registered chore mutation: %+v %v", result, err)
				}
				if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeNamedPipe == 0 || gittest.HeadSHA(t, root) != before {
					t.Fatalf("refusal changed the FIFO or journal: %v %v", info, err)
				}
				if sibling != "" {
					if b, err := os.ReadFile(filepath.Join(dir, sibling)); err != nil || string(b) != siblingBody {
						t.Fatalf("refusal changed the other definition file: %q %v", b, err)
					}
				}
				writeIndependentReference(t, root)
			})
		}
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
			gittest.WriteFile(t, filepath.Join(root, draft), "private draft\n")
			switch outcome {
			case "lost acknowledgement":
				gittest.LoseCommitAcknowledgment(t)
			case "refused commit":
				hooks := t.TempDir()
				gittest.WriteFile(t, filepath.Join(hooks, "commit-msg"), "#!/bin/sh\nexit 1\n")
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
			gittest.WriteFile(t, filepath.Join(root, prompt), original)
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
				gittest.WriteFile(t, abs, staged)
				gittest.Run(t, root, "add", "--", prompt)
				gittest.WriteFile(t, abs, committed)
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
