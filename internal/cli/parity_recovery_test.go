package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestRegisteredKnowledgeNormalizationRecovers(t *testing.T) {
	for _, caller := range []string{"acknowledged", "lost acknowledgement"} {
		t.Run(caller, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			gittest.Run(t, root, "config", "core.autocrlf", "true")
			head := gittest.HeadSHA(t, root)
			tool := testTool(mustCommandCatalog(root), "knowledge_add")
			origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "knowledge"}
			q := referenceWriteRequest{
				Project: "tele", Slug: "wire", Body: "# Wire\r\n\r\nFirst fact.\r\n",
				IndexRevision: "missing", Index: "# Topics\r\n\r\n- [Wire](topics/wire.md)\r\n",
			}
			a := conversation.Action{Kind: "knowledge_add", Target: "knowledge/tele/wire", Arguments: contextRequest(t, q)}
			if caller == "lost acknowledgement" {
				gittest.LoseCommitAcknowledgment(t)
			}
			result, err := tool.Apply(t.Context(), a, origin)
			if caller == "acknowledged" {
				if err != nil || result.State != "added" {
					t.Fatalf("normalized knowledge add: %+v %v", result, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "lost acknowledgment after ref update") || strings.Contains(err.Error(), "effect index changed") {
				t.Fatalf("expected only the lost acknowledgement: %+v %v", result, err)
			}
			tip := gittest.HeadSHA(t, root)
			if tip == head {
				t.Fatal("knowledge commit is missing")
			}
			for rel, want := range map[string]string{
				"index.md": q.Index, "topics/wire.md": q.Body,
			} {
				path := "projects/tele/knowledge/" + rel
				got, err := git.Output(root, "show", tip+":"+path)
				if err != nil || got != strings.ReplaceAll(want, "\r\n", "\n") {
					t.Fatalf("committed %s: %q %v", path, got, err)
				}
			}
			recovered, err := tool.Recover(t.Context(), a, origin)
			if err != nil || recovered.State != "added" || recovered.Detail != tip || gittest.HeadSHA(t, root) != tip {
				t.Fatalf("knowledge recovery: %+v %v", recovered, err)
			}
			if err := actionorigin.Guard(root); err != nil {
				t.Fatalf("completed write retained a pending record: %v", err)
			}
			writeIndependentReference(t, root)
		})
	}
}

func TestReferenceFIFORefusesBothSurfaces(t *testing.T) {
	for _, path := range []string{"lore/wire.md", "projects/tele/knowledge/topics/wire.md", "projects/tele/knowledge/index.md"} {
		t.Run(path, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			fifo := filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(fifo), 0755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(fifo, 0600); err != nil {
				t.Fatal(err)
			}
			q := referenceWriteRequest{Slug: "wire", Body: "# Wire\n\nAn ordinary fact.\n", Title: "Wire", AppliesWhen: "reading wire"}
			kind, verb, target := "lore", "read", "wire"
			read := referenceRequest{Slug: "wire"}
			writeArgs := []string{"--title", "Wire", "--applies-when", "reading wire"}
			if strings.HasPrefix(path, "projects/") {
				kind, target = "knowledge", "tele/wire"
				q.Project, read.Project, q.IndexRevision = "tele", "tele", "missing"
				q.Index = "# Topics\n\n- [Wire](topics/wire.md)\n"
				indexFile := filepath.Join(t.TempDir(), "index.md")
				writeFile(t, indexFile, q.Index)
				writeArgs = []string{"--index", indexFile, "--index-revision", "missing"}
				if strings.HasSuffix(path, "index.md") {
					verb, read.Slug = "list", ""
				}
			}
			readArgs := []string{kind, verb, target}
			if verb == "list" {
				readArgs = []string{kind, verb, q.Project}
			}
			const diagnostic = "not a regular file"
			head := gittest.HeadSHA(t, root)
			var out, stderr bytes.Buffer
			if code := Run(readArgs, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), diagnostic) {
				t.Fatalf("CLI %v: %d %s %s", readArgs, code, &out, &stderr)
			}
			if _, err := testCatalogRead(root, kind+"_"+verb)(t.Context(), contextRequest(t, read)); err == nil || !strings.Contains(err.Error(), diagnostic) {
				t.Fatalf("registered %s %s: %v", kind, verb, err)
			}

			stderr.Reset()
			if code := runCLIWithReferenceBody(t, append([]string{kind, "add", target}, writeArgs...), q.Body, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), diagnostic) {
				t.Fatalf("CLI add: %d %s %s", code, &out, &stderr)
			}
			name := kind + "_add"
			origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "fifo"}
			a := conversation.Action{Kind: name, Target: kind + "/" + target, Arguments: contextRequest(t, q)}
			result, err := testTool(mustCommandCatalog(root), name).Apply(t.Context(), a, origin)
			if err != nil || result.State != "refused" || !strings.Contains(result.Detail, diagnostic) {
				t.Fatalf("registered add: %+v %v", result, err)
			}
			info, err := os.Lstat(fifo)
			if err != nil || info.Mode()&os.ModeNamedPipe == 0 || gittest.HeadSHA(t, root) != head {
				t.Fatalf("refusal changed the FIFO or journal: %v %v", info, err)
			}
			writeIndependentReference(t, root)
		})
	}
}

func runCLIWithReferenceBody(t *testing.T, args []string, body string, stdout, stderr *bytes.Buffer) int {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin.md")
	writeFile(t, path, body)
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	stdin := os.Stdin
	os.Stdin = file
	defer func() { os.Stdin = stdin }()
	return Run(args, stdout, stderr)
}

func writeIndependentReference(t *testing.T, root string) {
	t.Helper()
	var out, stderr bytes.Buffer
	args := []string{"lore", "add", "independent", "--title", "Independent", "--applies-when", "checking the journal"}
	if code := runCLIWithReferenceBody(t, args, "# Independent\n\nThe journal can accept another write.\n", &out, &stderr); code != 0 {
		t.Fatalf("independent journal write: %d %s %s", code, &out, &stderr)
	}
	if text := gittest.Output(t, root, "show", "HEAD:lore/independent.md"); !strings.Contains(text, "accept another write") {
		t.Fatalf("independent write is absent from HEAD: %s", text)
	}
}

func TestIdeaMovePreservesLocalDraftsAndRecoversSourceCleanup(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	trailerstest.SeedProject(t, root, "beta")
	catalog := mustCommandCatalog(root)
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "create"}
	open := conversation.Action{Kind: "open_idea", Target: "tele/portable", Arguments: contextRequest(t, openIdeaRequest{Project: "tele", Slug: "portable", Body: "# Portable\n\nKeep the idea.\n"})}
	if result, err := testTool(catalog, open.Kind).Apply(t.Context(), open, origin); err != nil || result.State != "created" {
		t.Fatalf("create idea: %+v %v", result, err)
	}
	source, destination := filepath.Join(root, run.Dir("tele", "portable")), filepath.Join(root, run.Dir("beta", "portable"))
	exclude := gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	writeFile(t, exclude, "draft.md\n")
	draft := filepath.Join(source, "documents", "idea", "draft.md")
	writeFile(t, draft, "Ignored local idea draft.\n")
	if status, err := git.Status(root); err != nil || len(status) != 0 {
		t.Fatalf("draft should be hidden from Git status: %+v %v", status, err)
	}
	a := conversation.Action{Kind: "idea_move", Target: "tele/portable", Arguments: contextRequest(t, ideaMoveRequest{"tele", "portable", "beta"})}
	origin.Action = "move"
	tool := testTool(catalog, a.Kind)
	head := gittest.HeadSHA(t, root)
	var out, stderr bytes.Buffer
	if code := Run([]string{"idea", "move", a.Target, "beta"}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "draft.md") {
		t.Fatalf("CLI move with local draft: %d %s %s", code, &out, &stderr)
	}
	result, err := tool.Apply(t.Context(), a, origin)
	if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "draft.md") {
		t.Fatalf("registered move with local draft: %+v %v", result, err)
	}
	got, err := os.ReadFile(draft)
	if err != nil || string(got) != "Ignored local idea draft.\n" || gittest.HeadSHA(t, root) != head {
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
	writeFile(t, draft, "Created after the move.\n")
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
	if _, err := os.Lstat(source); !os.IsNotExist(err) {
		t.Fatalf("recovery left the source directory: %v", err)
	}
	stderr.Reset()
	if code := Run([]string{"idea", "move", "beta/portable", "tele"}, &out, &stderr); code != 0 {
		t.Fatalf("CLI reverse move: %d %s %s", code, &out, &stderr)
	}
	if _, err := tool.Recover(t.Context(), a, origin); err != nil {
		t.Fatal(err)
	}
	if md, err := run.Load(root, "tele", "portable"); err != nil || md.Project != "tele" {
		t.Fatalf("old recovery changed the restored idea: %+v %v", md, err)
	}
}
