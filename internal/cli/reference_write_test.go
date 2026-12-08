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
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/journal"
)

// Journal paths are byte-exact: a body core.autocrlf would convert is
// refused with nothing recorded (condition 7), where it used to be
// normalized and committed.
func TestRegisteredKnowledgeConversionRefused(t *testing.T) {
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
	result, err := tool.Apply(t.Context(), a, origin)
	if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "Git would convert") {
		t.Fatalf("converted knowledge add: %+v %v", result, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("refused knowledge add committed")
	}
	if _, err := os.Stat(filepath.Join(root, "projects/tele/knowledge/topics/wire.md")); !os.IsNotExist(err) {
		t.Fatalf("refused knowledge add wrote the checkout: %v", err)
	}
	if err := journal.Guard(root); err != nil {
		t.Fatalf("refusal retained an intent: %v", err)
	}
	writeIndependentReference(t, root)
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
				gittest.WriteFile(t, indexFile, q.Index)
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
	gittest.WriteFile(t, path, body)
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
