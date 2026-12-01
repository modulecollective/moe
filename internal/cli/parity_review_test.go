package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestResolvePreservesHiddenTrackedDeletionAndMode(t *testing.T) {
	for _, tc := range []struct {
		name, status, flag string
		change             func(string) error
	}{
		{"deletion", " D", "--assume-unchanged", os.Remove},
		{"skip-worktree deletion", " D", "--skip-worktree", os.Remove},
		{"executable bit", " M", "--assume-unchanged", func(path string) error { return os.Chmod(path, 0755) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			kept := "tracked.txt"
			omitted := run.ThreadPathFor("codex", "tele", "other", "design")
			gittest.WriteAndCommit(t, root, kept, "tracked text\n", "Add tracked file")
			gittest.WriteAndCommit(t, root, omitted, "preserved archive\n", "Seed sparse archive")
			s, err := session.Open(root, "tele", "work", "design")
			if err != nil {
				t.Fatal(err)
			}
			rel := run.ContentPath("tele", "work", "design")
			tip := gittest.WriteAndCommit(t, s.WorktreePath, rel, "# Authored design\n", "Author design")
			main := gittest.HeadSHA(t, root)
			writeDeadClaim(t, s, false)
			gittest.Run(t, s.WorktreePath, "update-index", tc.flag, "--", kept)
			if _, err := os.Lstat(filepath.Join(s.WorktreePath, omitted)); !os.IsNotExist(err) {
				t.Fatalf("archive should be omitted by sparse checkout: %v", err)
			}
			file := filepath.Join(s.WorktreePath, kept)
			if err := tc.change(file); err != nil {
				t.Fatal(err)
			}
			if got := gittest.Output(t, s.WorktreePath, "status", "--porcelain"); got != "" {
				t.Fatalf("index flag did not hide the change: %q", got)
			}
			rows, err := readSessionEvidence(t.Context(), root, sessionListRequest{Target: "tele/work"})
			if err != nil || len(rows) != 1 || !slices.Equal(rows[0].Changes, []git.StatusEntry{{Path: kept, XY: tc.status}}) {
				t.Fatalf("inspection did not identify the hidden change alone: %+v %v", rows, err)
			}
			args := []string{"session", "resolve", s.Branch, "--revision", rows[0].Revision}
			var out, stderr bytes.Buffer
			if code := Run(args, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), kept) {
				t.Fatalf("CLI resolve: %d %s %s", code, &out, &stderr)
			}
			a := actionForSession(t, "session_resolve", rows[0])
			origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "resolve"}
			result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(t.Context(), a, origin)
			if err != nil || result.State != "refused" || !strings.Contains(result.Detail, kept) {
				t.Fatalf("registered resolve: %+v %v", result, err)
			}
			if gittest.HeadSHA(t, root) != main || gittest.Output(t, root, "rev-parse", s.Branch) != tip {
				t.Fatal("refusal moved a ref")
			}
			info, err := os.Lstat(file)
			if tc.status == " D" && !os.IsNotExist(err) || tc.status == " M" && (err != nil || info.Mode().Perm() != 0755) {
				t.Fatalf("refusal changed local work: %v %v", info, err)
			}
			if body, err := os.ReadFile(filepath.Join(s.WorktreePath, rel)); err != nil || string(body) != "# Authored design\n" {
				t.Fatalf("refusal lost authored checkout: %q %v", body, err)
			}
			writeFile(t, file, "tracked text\n")
			if err := os.Chmod(file, 0644); err != nil {
				t.Fatal(err)
			}
			rows, err = readSessionEvidence(t.Context(), root, sessionListRequest{Target: "tele/work"})
			if err != nil || len(rows) != 1 || len(rows[0].Changes) != 0 {
				t.Fatalf("clean sparse checkout: %+v %v", rows, err)
			}
			args[len(args)-1] = rows[0].Revision
			if code := Run(args, &out, &stderr); code != 0 {
				t.Fatalf("CLI resolve after restoring the path: %d %s %s", code, &out, &stderr)
			}
			if got := gittest.Output(t, root, "show", "HEAD:"+omitted); got != "preserved archive" {
				t.Fatalf("resolve lost archived data: %q", got)
			}
		})
	}
}

func TestCLICaptureSaveCommitScopeAndOutcome(t *testing.T) {
	for _, outcome := range []string{"acknowledged", "lost acknowledgement", "commit refused"} {
		t.Run(outcome, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			base := "# Before\n"
			if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea", SeedDocs: map[string]string{"idea": base}}); err != nil {
				t.Fatal(err)
			}
			head := gittest.WriteAndCommit(t, root, "independent.txt", "original\n", "Seed independent data")
			editor := filepath.Join(t.TempDir(), "editor")
			script := `#!/bin/sh
set -eu
printf 'staged\n' > "$MOE_HOME/independent.txt"
git -C "$MOE_HOME" add -- independent.txt
printf 'working\n' > "$MOE_HOME/independent.txt"
printf '# After\n' > "$1"
`
			if err := os.WriteFile(editor, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("VISUAL", editor)
			switch outcome {
			case "lost acknowledgement":
				gittest.LoseCommitAcknowledgment(t)
			case "commit refused":
				hooks := t.TempDir()
				if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, root, "config", "core.hooksPath", hooks)
			}
			var out, stderr bytes.Buffer
			code := Run([]string{"idea", "edit", "tele/capture"}, &out, &stderr)
			rel := run.ContentPath("tele", "capture", "idea")
			expected := "# After\n"
			_, draft, hasDraft := strings.Cut(stderr.String(), "your edited canvas is preserved at ")
			draft = strings.TrimSpace(draft)
			if hasDraft {
				t.Cleanup(func() { os.RemoveAll(filepath.Dir(draft)) })
			}
			if outcome == "commit refused" {
				if code != 1 || !strings.Contains(stderr.String(), "nothing recorded") || gittest.HeadSHA(t, root) != head {
					t.Fatalf("refused save: %d %s %s", code, &out, &stderr)
				}
				if !hasDraft {
					t.Fatalf("refusal omitted the recoverable edit: %s", &stderr)
				}
				if body, err := os.ReadFile(draft); err != nil || string(body) != expected {
					t.Fatalf("edited draft: %q %v", body, err)
				}
				expected = base
			} else {
				if code != 0 || !strings.Contains(out.String(), "refined idea tele/capture") {
					t.Fatalf("saved edit: %d %s %s", code, &out, &stderr)
				}
				assertCommitPaths(t, root, "HEAD", rel)
			}
			for object, want := range map[string]string{
				"HEAD:" + rel: expected, ":" + rel: expected,
				"HEAD:independent.txt": "original\n", ":independent.txt": "staged\n",
			} {
				if body, err := git.Output(root, "show", object); err != nil || body != want {
					t.Fatalf("%s = %q, %v; want %q", object, body, err, want)
				}
			}
			for path, expected := range map[string]string{rel: expected, "independent.txt": "working\n"} {
				if body, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(body) != expected {
					t.Fatalf("working %s = %q, %v; want %q", path, body, err, expected)
				}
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

func TestIdeaMovePreservesTrackedExecutableIgnoredAndSymlink(t *testing.T) {
	const executable, ignored, link, rules = "script.sh", "ignored.txt", "reference", ".gitignore"
	for _, tc := range []struct {
		name, caller string
		paths        []string
	}{
		{"cli", "cli", []string{executable, ignored, link, rules}},
		{"coordinator/executable", "coordinator", []string{executable}},
		{"coordinator/ignored", "coordinator", []string{ignored, rules}},
		{"coordinator/symlink", "coordinator", []string{link}},
		{"lost acknowledgement", "lost acknowledgement", []string{executable, ignored, link, rules}},
		{"commit refused", "commit refused", []string{executable, ignored, link, rules}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			trailerstest.SeedProject(t, root, "beta")
			if _, err := runopen.Open(root, "tele", run.Options{ID: "portable", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Portable\n"}}); err != nil {
				t.Fatal(err)
			}
			src, dst := run.Dir("tele", "portable"), run.Dir("beta", "portable")
			for _, path := range tc.paths {
				abs := filepath.Join(root, src, path)
				switch path {
				case executable:
					writeFile(t, abs, "#!/bin/sh\nexit 0\n")
					if err := os.Chmod(abs, 0755); err != nil {
						t.Fatal(err)
					}
				case ignored:
					writeFile(t, abs, "tracked but ignored\n")
				case link:
					if err := os.Symlink(ignored, abs); err != nil {
						t.Fatal(err)
					}
				case rules:
					writeFile(t, abs, ignored+"\nrun.json\n")
				}
			}
			if tc.caller == "lost acknowledgement" {
				if err := os.Chmod(filepath.Join(root, src, "run.json"), 0700); err != nil {
					t.Fatal(err)
				}
				// Only the destination normalizes the rewritten metadata's JSON.
				gittest.WriteAndCommit(t, root, ".gitattributes", filepath.Join(dst, "run.json")+" filter=indent\n", "Filter destination metadata")
				gittest.Run(t, root, "config", "filter.indent.clean", "sed 's/^  \"/    \"/'")
			}
			gittest.Run(t, root, "add", "--force", "--", src)
			gittest.Run(t, root, "commit", "-m", "Add committed idea attachments")
			before := gittest.HeadSHA(t, root)
			a := conversation.Action{Kind: "idea_move", Target: "tele/portable", Arguments: contextRequest(t, ideaMoveRequest{"tele", "portable", "beta"})}
			switch tc.caller {
			case "cli":
				var out, stderr bytes.Buffer
				if code := Run([]string{"idea", "move", a.Target, "beta"}, &out, &stderr); code != 0 {
					t.Fatalf("CLI move: %d %s %s", code, &out, &stderr)
				}
			case "coordinator":
				applyIdeaMoveInConversation(t, root, a)
			case "lost acknowledgement", "commit refused":
				origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "move"}
				tool := testTool(mustCommandCatalog(root), a.Kind)
				if tc.caller == "lost acknowledgement" {
					gittest.LoseCommitAcknowledgment(t)
				} else {
					hooks := t.TempDir()
					if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\necho intentional commit refusal >&2\nexit 1\n"), 0700); err != nil {
						t.Fatal(err)
					}
					gittest.Run(t, root, "config", "core.hooksPath", hooks)
				}
				result, err := tool.Apply(t.Context(), a, origin)
				diagnostic := "lost acknowledgment"
				if tc.caller == "commit refused" {
					diagnostic = "intentional commit refusal"
				}
				if err == nil || !strings.Contains(err.Error(), diagnostic) {
					t.Fatalf("expected %q: %+v %v", diagnostic, result, err)
				}
				if err := actionorigin.Guard(root); err != nil {
					t.Fatalf("move left a pending record: %v", err)
				}
				if tc.caller == "lost acknowledgement" {
					tip := gittest.HeadSHA(t, root)
					result, err := tool.Recover(t.Context(), a, origin)
					if err != nil || result.State != "moved" || result.Reference != "beta/portable" || gittest.HeadSHA(t, root) != tip {
						t.Fatalf("move recovery: %+v %v", result, err)
					}
					if replay, err := tool.Apply(t.Context(), a, origin); err != nil || replay != result || gittest.HeadSHA(t, root) != tip {
						t.Fatalf("move replay: %+v %v", replay, err)
					}
					rel := filepath.Join(dst, "run.json")
					assertEditorModes(t, root, rel, 0700, "100755")
					body, err := os.ReadFile(filepath.Join(root, rel))
					if err != nil || !strings.Contains(string(body), "\n  \"project\": \"beta\"") {
						t.Fatalf("rewritten checkout: %q %v", body, err)
					}
					filtered := strings.ReplaceAll(string(body), "\n  \"", "\n    \"")
					assertGitFile(t, root, "HEAD:"+rel, filtered)
					assertGitFile(t, root, ":"+rel, filtered)
				}
			}
			location, absent := dst, src
			if tc.caller == "commit refused" {
				location, absent = src, dst
				if gittest.HeadSHA(t, root) != before {
					t.Fatal("refused move created a commit")
				}
			}
			for _, path := range tc.paths {
				source := filepath.Join(src, path)
				want := strings.SplitN(gittest.Output(t, root, "ls-tree", before, "--", source), "\t", 2)[0]
				target := filepath.Join(location, path)
				committed := strings.SplitN(gittest.Output(t, root, "ls-tree", "HEAD", "--", target), "\t", 2)[0]
				index := strings.Fields(gittest.Output(t, root, "ls-files", "--stage", "--", target))
				parts := strings.Fields(want)
				if committed != want || len(index) < 3 || index[0] != parts[0] || index[1] != parts[2] {
					t.Fatalf("%s: expected %q, committed %q, index %q", target, want, committed, index)
				}
			}
			if slices.Contains(tc.paths, link) {
				if target, err := os.Readlink(filepath.Join(root, location, link)); err != nil || target != ignored {
					t.Fatalf("moved symlink: %q %v", target, err)
				}
			}
			if slices.Contains(tc.paths, executable) {
				if info, err := os.Lstat(filepath.Join(root, location, executable)); err != nil || info.Mode().Perm() != 0755 {
					t.Fatalf("moved executable: %v %v", info, err)
				}
			}
			if _, err := os.Lstat(filepath.Join(root, absent)); !os.IsNotExist(err) {
				t.Fatalf("unexpected idea directory %s: %v", absent, err)
			}
			if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("move left journal dirt: %s", status)
			}
		})
	}
}
