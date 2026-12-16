package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestRunMoveMetadata(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      os.FileMode
		indexMode string
	}{
		{"private", 0600, "100644"},
		{"executable", 0700, "100755"},
		{"separate modes", 0600, "100755"},
	} {
		for _, caller := range []string{"cli", "registered"} {
			outcomes := []string{"success", "rejected"}
			if caller == "cli" && tc.name == "private" {
				outcomes = append(outcomes, "lost reply", "ambiguous")
			}
			for _, outcome := range outcomes {
				t.Run(tc.name+"/"+caller+"/"+outcome, func(t *testing.T) {
					testMoveMetadata(t, caller, outcome, tc.mode, tc.indexMode)
				})
			}
		}
	}
}

func testMoveMetadata(t *testing.T, caller, outcome string, mode os.FileMode, tracked string) {
	t.Helper()
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	trailerstest.SeedProject(t, root, "beta")
	if _, err := runopen.Open(root, "tele", parkedRunOptions("portable", "# Portable\n")); err != nil {
		t.Fatal(err)
	}
	source := run.Dir("tele", "portable")
	destination := run.Dir("beta", "portable")
	rel := filepath.Join(source, "run.json")
	original, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if tracked == "100755" {
		gittest.Run(t, root, "update-index", "--chmod=+x", "--", rel)
		gittest.Run(t, root, "commit", "-m", "Track executable metadata")
	}
	if mode == 0600 && tracked == "100755" {
		gittest.Run(t, root, "config", "core.filemode", "false")
	}
	if err := os.Chmod(filepath.Join(root, rel), mode); err != nil {
		t.Fatal(err)
	}
	const subject = "Move run tele/portable to beta"
	wantCount, wantCode, diagnostic := "1", 0, ""
	switch outcome {
	case "rejected":
		wantCount, wantCode, diagnostic = "0", 1, "test commit rejected by hook"
		rejectParityCommit(t, root, subject)
	case "ambiguous":
		wantCount, wantCode, diagnostic = "2", 1, journal.ErrOutcomeUnknown.Error()
		advanceAfterCommit(t, root)
		fallthrough
	case "lost reply":
		gittest.LoseCommitAcknowledgment(t, subject)
	}
	before := gittest.HeadSHA(t, root)
	if caller == "cli" {
		var out, stderr bytes.Buffer
		code := Run([]string{"run", "move", "tele/portable", "beta"}, &out, &stderr)
		if code != wantCode || !strings.Contains(stderr.String(), diagnostic) ||
			(code == 0 && !strings.Contains(out.String(), "moved run tele/portable to beta/portable")) {
			t.Fatalf("CLI move: %d %s %s", code, &out, &stderr)
		}
		if count := gittest.Output(t, root, "rev-list", "--count", before+"..HEAD"); count != wantCount {
			t.Fatalf("move added %s commits, want %s", count, wantCount)
		}
	} else {
		client, generation, message := openRegisteredToolTurn(t, root, "Move tele/portable to beta.")
		a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
			ID: "move", Kind: "run_move", Target: "tele/portable", MessageID: message, Arguments: json.RawMessage(`{"run":"tele/portable","destination":"beta"}`),
		}}
		var result conversation.ActionResult
		err := client.Call(t.Context(), "action", a, &result)
		if outcome == "rejected" {
			if err == nil || !strings.Contains(err.Error(), "test commit rejected by hook") {
				t.Fatalf("registered rejection: %+v %v", result, err)
			}
		} else if err != nil || result.State != "moved" || result.Reference != "beta/portable" {
			t.Fatalf("registered move: %+v %v", result, err)
		}
	}
	location, absent := destination, source
	want := strings.Replace(string(original), `"project": "tele"`, `"project": "beta"`, 1)
	if outcome == "ambiguous" {
		// Outcome unknown: HEAD moved past the commit, so the checkout and
		// index are preserved at the source until the operator reconciles.
		assertGitFile(t, root, "HEAD:"+filepath.Join(destination, "run.json"), want)
		assertGitFile(t, root, ":"+rel, string(original))
		if body, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(body) != string(original) {
			t.Fatalf("preserved metadata: %q %v", body, err)
		}
		return
	}
	if outcome == "rejected" {
		location, absent = source, destination
		want = string(original)
	}
	rel = filepath.Join(location, "run.json")
	if body, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(body) != want {
		t.Fatalf("working metadata: %q %v, want %q", body, err, want)
	}
	assertGitFile(t, root, "HEAD:"+rel, want)
	assertGitFile(t, root, ":"+rel, want)
	assertEditorModes(t, root, rel, mode, tracked)
	if _, err := os.Lstat(filepath.Join(root, absent)); !os.IsNotExist(err) {
		t.Fatalf("unexpected directory %s: %v", absent, err)
	}
	if staged := gittest.Output(t, root, "ls-files", "--", absent); staged != "" {
		t.Fatalf("unexpected index entries: %s", staged)
	}
	if tree := gittest.Output(t, root, "ls-tree", "-r", "HEAD", "--", absent); tree != "" {
		t.Fatalf("unexpected tree entries: %s", tree)
	}
}

func TestRunMovePreservesLocalDraftsAndRecoversSourceCleanup(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	trailerstest.SeedProject(t, root, "beta")
	catalog := mustCommandCatalog(root)
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "create"}
	open := conversation.Action{Kind: "open_run", Target: "tele/portable", Arguments: contextRequest(t, parkedRunRequest{Project: "tele", Slug: "portable", Brief: "# Portable\n\nKeep the brief.\n"})}
	if result, err := testTool(catalog, open.Kind).Apply(t.Context(), open, origin); err != nil || result.State != "created" {
		t.Fatalf("create run: %+v %v", result, err)
	}
	source, destination := filepath.Join(root, run.Dir("tele", "portable")), filepath.Join(root, run.Dir("beta", "portable"))
	exclude := gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	gittest.WriteFile(t, exclude, "draft.md\n")
	draft := filepath.Join(source, "documents", "design", "draft.md")
	gittest.WriteFile(t, draft, "Ignored local draft.\n")
	if status, err := git.Status(root); err != nil || len(status) != 0 {
		t.Fatalf("draft should be hidden from Git status: %+v %v", status, err)
	}
	a := conversation.Action{Kind: "run_move", Target: "tele/portable", Arguments: contextRequest(t, runMoveRequest{"tele", "portable", "beta"})}
	origin.Action = "move"
	tool := testTool(catalog, a.Kind)
	head := gittest.HeadSHA(t, root)
	var out, stderr bytes.Buffer
	if code := Run([]string{"run", "move", a.Target, "beta"}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "draft.md") {
		t.Fatalf("CLI move with local draft: %d %s %s", code, &out, &stderr)
	}
	result, err := tool.Apply(t.Context(), a, origin)
	if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "draft.md") {
		t.Fatalf("registered move with local draft: %+v %v", result, err)
	}
	got, err := os.ReadFile(draft)
	if err != nil || string(got) != "Ignored local draft.\n" || gittest.HeadSHA(t, root) != head {
		t.Fatalf("refusal altered draft or journal: %q %v", got, err)
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("refused move created a destination: %v", err)
	}
	if err := os.Rename(draft, filepath.Join(t.TempDir(), "draft.md")); err != nil {
		t.Fatal(err)
	}

	result, err = tool.Apply(t.Context(), a, origin)
	if err != nil || result.State != "moved" {
		t.Fatalf("registered move: %+v %v", result, err)
	}
	movedHead := gittest.HeadSHA(t, root)
	// Model exit after the commit, before source directory cleanup.
	if err := os.MkdirAll(filepath.Dir(draft), 0755); err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, draft, "Created after the move.\n")
	recovered, err := tool.Recover(t.Context(), a, origin)
	if err != nil || recovered != result {
		t.Fatalf("recover beside later draft: %+v %v", recovered, err)
	}
	if kept, err := os.ReadFile(draft); err != nil || string(kept) != "Created after the move.\n" {
		t.Fatalf("cleanup changed later draft: %q %v", kept, err)
	}
	if err := os.Rename(draft, filepath.Join(t.TempDir(), "later-draft.md")); err != nil {
		t.Fatal(err)
	}
	recovered, err = tool.Recover(t.Context(), a, origin)
	if err != nil || recovered != result || gittest.HeadSHA(t, root) != movedHead {
		t.Fatalf("recover committed move: %+v %v", recovered, err)
	}
	// The directories the later draft needed are the operator's; replay
	// does not prune them. Clear them so the reverse move has its address.
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := Run([]string{"run", "move", "beta/portable", "tele"}, &out, &stderr); code != 0 {
		t.Fatalf("CLI reverse move: %d %s %s", code, &out, &stderr)
	}
	if _, err := tool.Recover(t.Context(), a, origin); err != nil {
		t.Fatal(err)
	}
	if md, err := run.Load(root, "tele", "portable"); err != nil || md.Project != "tele" {
		t.Fatalf("old recovery changed the restored run: %+v %v", md, err)
	}
}

// A checkout Git converts (eol=crlf) is not the bytes HEAD records, so the
// byte-exact journal refuses the move (condition 5); literal paths with
// spaces and brackets move as tracked entries.
func TestRunMoveRefusesConvertedCheckoutAndKeepsLiteralPaths(t *testing.T) {
	for _, tc := range []struct {
		name, caller string
		converted    bool
	}{
		{"cli converted", "cli", true},
		{"registered converted", "registered", true},
		{"cli names", "cli", false},
		{"registered names", "registered", false},
		{"coordinator names", "coordinator", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			gittest.Run(t, root, "config", "core.autocrlf", "false")
			trailerstest.SeedProject(t, root, "beta")
			if _, err := runopen.Open(root, "tele", parkedRunOptions("portable", "# Portable\n")); err != nil {
				t.Fatal(err)
			}
			source, dest := run.Dir("tele", "portable"), run.Dir("beta", "portable")
			const researchBody = "# Research\n\nOriginal observations.\n"
			wantFiles := map[string]string{}
			if tc.converted {
				gittest.WriteAndCommit(t, root, filepath.Join(source, ".gitattributes"), "*.txt text eol=crlf\n", "Set run checkout attributes")
				gittest.WriteAndCommit(t, root, filepath.Join(source, "notes.txt"), "first line\r\nsecond line\r\n", "Add tracked CRLF working copy")
			} else {
				for _, file := range []string{"Research Notes.md", "Résumé [draft].md"} {
					gittest.WriteAndCommit(t, root, filepath.Join(source, file), researchBody, "Add tracked research file")
					wantFiles[file] = researchBody
				}
			}
			baseline := gittest.HeadSHA(t, root)

			request := runMoveRequest{"tele", "portable", "beta"}
			a := conversation.Action{Kind: "run_move", Target: "tele/portable", Arguments: contextRequest(t, request)}
			switch tc.caller {
			case "cli":
				var out, stderr bytes.Buffer
				code := Run([]string{"run", "move", a.Target, "beta"}, &out, &stderr)
				if tc.converted && (code != 1 || !strings.Contains(stderr.String(), "journal: "+filepath.Join(source, "notes.txt"))) || !tc.converted && code != 0 {
					t.Fatalf("CLI move: %d %s %s", code, &out, &stderr)
				}
			case "registered":
				origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "move"}
				result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(t.Context(), a, origin)
				want := "moved"
				if tc.converted {
					want = "refused"
				}
				if err != nil || result.State != want {
					t.Fatalf("registered move: %+v %v", result, err)
				}
			case "coordinator":
				applyRunMoveInConversation(t, root, a)
			}

			tip := gittest.HeadSHA(t, root)
			if tc.converted {
				if tip != baseline {
					t.Fatal("refused move committed")
				}
				if _, err := os.Lstat(filepath.Join(root, dest)); !os.IsNotExist(err) {
					t.Fatalf("refused move created a destination: %v", err)
				}
				return
			}
			if tip == baseline {
				t.Fatal("move did not commit")
			}
			for file, want := range wantFiles {
				body, err := git.Output(root, "show", tip+":"+filepath.Join(dest, file))
				if err != nil || body != want {
					t.Fatalf("committed %s: %q %v", file, body, err)
				}
			}
			if files, err := git.Output(root, "ls-tree", "-r", tip, "--", source); err != nil || files != "" {
				t.Fatalf("committed source remains: %q %v", files, err)
			}
			if entries, err := git.Status(root); err != nil || len(entries) != 0 {
				t.Fatalf("move left journal changes: %+v %v", entries, err)
			}
			if err := journal.Guard(root); err != nil {
				t.Fatalf("move left pending journal state: %v", err)
			}
			writeIndependentReference(t, root)
		})
	}
}

func applyRunMoveInConversation(t *testing.T, root string, a conversation.Action) {
	t.Helper()
	entered := make(chan conversation.Execution, 1)
	c, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{
		Catalog: mustCommandCatalog(root),
		Worker: func(ctx context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
			if err := emit(conversation.Status, conversation.TurnStatus{State: "replying"}); err != nil {
				return conversation.WorkerResult{}, err
			}
			entered <- x
			<-ctx.Done()
			return conversation.WorkerResult{}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	turn, err := c.Submit("move", "Move tele/portable to project beta.")
	if err != nil {
		t.Fatal(err)
	}
	var user conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	// The coordinator takes the public run address; Apply above takes
	// the operation fields it records.
	a.ID, a.MessageID, a.Arguments = "move", user.MessageID, json.RawMessage(`{"run":"tele/portable","destination":"beta"}`)
	select {
	case x := <-entered:
		result, err := c.Do(t.Context(), x.Generation, a)
		if err != nil || result.State != "moved" || result.Reference != "beta/portable" {
			t.Fatalf("coordinator move: %+v %v", result, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("conversation worker did not start")
	}
}

func TestRunMovePreservesTrackedExecutableIgnoredAndSymlink(t *testing.T) {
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
			if _, err := runopen.Open(root, "tele", parkedRunOptions("portable", "# Portable\n")); err != nil {
				t.Fatal(err)
			}
			src, dst := run.Dir("tele", "portable"), run.Dir("beta", "portable")
			for _, path := range tc.paths {
				abs := filepath.Join(root, src, path)
				switch path {
				case executable:
					gittest.WriteFile(t, abs, "#!/bin/sh\nexit 0\n")
					if err := os.Chmod(abs, 0755); err != nil {
						t.Fatal(err)
					}
				case ignored:
					gittest.WriteFile(t, abs, "tracked but ignored\n")
				case link:
					if err := os.Symlink(ignored, abs); err != nil {
						t.Fatal(err)
					}
				case rules:
					gittest.WriteFile(t, abs, ignored+"\nrun.json\n")
				}
			}
			if tc.caller == "lost acknowledgement" {
				if err := os.Chmod(filepath.Join(root, src, "run.json"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			gittest.Run(t, root, "add", "--force", "--", src)
			gittest.Run(t, root, "commit", "-m", "Add committed run attachments")
			before := gittest.HeadSHA(t, root)
			a := conversation.Action{Kind: "run_move", Target: "tele/portable", Arguments: contextRequest(t, runMoveRequest{"tele", "portable", "beta"})}
			switch tc.caller {
			case "cli":
				var out, stderr bytes.Buffer
				if code := Run([]string{"run", "move", a.Target, "beta"}, &out, &stderr); code != 0 {
					t.Fatalf("CLI move: %d %s %s", code, &out, &stderr)
				}
			case "coordinator":
				applyRunMoveInConversation(t, root, a)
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
				if tc.caller == "commit refused" {
					if err == nil || !strings.Contains(err.Error(), "intentional commit refusal") {
						t.Fatalf("expected the hook refusal: %+v %v", result, err)
					}
				} else if err != nil || result.State != "moved" {
					// A commit that landed is the outcome, whatever Git
					// reported (journal condition 2).
					t.Fatalf("lost acknowledgement: %+v %v", result, err)
				}
				if err := journal.Guard(root); err != nil {
					t.Fatalf("move left a pending record: %v", err)
				}
				if tc.caller == "lost acknowledgement" {
					tip := gittest.HeadSHA(t, root)
					recovered, err := tool.Recover(t.Context(), a, origin)
					if err != nil || recovered.State != "moved" || recovered.Reference != "beta/portable" || gittest.HeadSHA(t, root) != tip {
						t.Fatalf("move recovery: %+v %v", recovered, err)
					}
					if replay, err := tool.Apply(t.Context(), a, origin); err != nil || replay != recovered || gittest.HeadSHA(t, root) != tip {
						t.Fatalf("move replay: %+v %v", replay, err)
					}
					rel := filepath.Join(dst, "run.json")
					assertEditorModes(t, root, rel, 0700, "100755")
					body, err := os.ReadFile(filepath.Join(root, rel))
					if err != nil || !strings.Contains(string(body), "\n  \"project\": \"beta\"") {
						t.Fatalf("rewritten checkout: %q %v", body, err)
					}
					assertGitFile(t, root, "HEAD:"+rel, string(body))
					assertGitFile(t, root, ":"+rel, string(body))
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
				t.Fatalf("unexpected run directory %s: %v", absent, err)
			}
			if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("move left journal dirt: %s", status)
			}
		})
	}
}
