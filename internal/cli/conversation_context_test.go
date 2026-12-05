package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

func contextRequest(t *testing.T, value any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func conversationContextFixture(t *testing.T) string {
	t.Helper()
	root := seedCloseFixture(t, "tele", "work", "sdlc", run.StatusInProgress)
	body := contextRequest(t, project.Metadata{ID: "tele", Remote: "fixture.invalid/tele", Submodule: project.SubmoduleDir("tele"), DefaultBranch: "main"})
	gittest.WriteAndCommit(t, root, filepath.Join(project.Dir("tele"), "project.json"), string(body), "Register context fixture project")
	return root
}

func TestConversationStateCallbackReadsCurrentQuestionAndDelivery(t *testing.T) {
	root := conversationContextFixture(t)
	// The note goes first: a note on a run with an open question answers it.
	if _, err := input.Add(root, "tele", "work", "an ordinary pending note"); err != nil {
		t.Fatal(err)
	}
	question, err := input.Ask(root, "tele", "work", "tele/work", strings.Repeat("λ", 400), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := overrides.SetRidesPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	raw := contextRequest(t, map[string]any{"project": "tele", "offset": 0, "limit": 100})
	callback := func(ctx context.Context, raw json.RawMessage) (any, error) {
		var q stateRequest
		if err := decodeConversationAction(raw, &q); err != nil {
			return nil, err
		}
		return conversationReadState(ctx, root, q)
	}
	head := gittest.HeadSHA(t, root)
	value, err := callback(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	page := value.(conversationStatePage)
	var found *conversationStateItem
	for i := range page.Items {
		if page.Items[i].Row.Run == "work" {
			found = &page.Items[i]
			break
		}
	}
	if found == nil || found.Metadata == nil || found.Question == nil || found.Question.ID != "2" || found.PendingInputs != 1 || !found.Question.Excerpted || !utf8.ValidString(found.Question.Text) || found.Question.Path != "runs/work/inputs.json" {
		t.Fatalf("current run/question: %+v", page)
	}
	if len(page.Projects) != 1 || page.Projects[0].ID != "tele" || len(page.Guidance["tele"]) == 0 || gittest.HeadSHA(t, root) != head {
		t.Fatalf("current project/read-only result: %+v", page)
	}
	if !strings.Contains(page.Automation, "paused") || page.Projects[0].Ship != "pr" {
		t.Fatalf("current automation/shipment policy missing: %+v", page)
	}
	if _, err := input.Answer(root, "tele", "work", question.ID, "operator's exact answer"); err != nil {
		t.Fatal(err)
	}
	value, err = callback(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	page = value.(conversationStatePage)
	for _, item := range page.Items {
		if item.Row.Run == "work" && (item.Question != nil || item.PendingInputs != 2) {
			t.Fatalf("state reused stale question: %+v", item)
		}
	}
	if _, err := callback(context.Background(), contextRequest(t, map[string]any{"project": "missing", "offset": 0, "limit": 1})); err == nil {
		t.Fatal("unknown project looked like an empty board")
	}
}

// A merge paused in the root refuses every moe commit, so chat's state page
// carries it: the item in Automation, beside the board's other status, and
// the way out in Warnings, so the agent can relay more than three words.
// Aborting clears both.
func TestConversationStateCarriesAPausedOperation(t *testing.T) {
	root := conversationContextFixture(t)
	gittest.Run(t, root, "branch", "-M", "main")
	gittest.Pause(t, root, "merge", "side")
	read := func() conversationStatePage {
		t.Helper()
		page, err := conversationReadState(context.Background(), root, stateRequest{Offset: 0, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	want := "git: merge paused in the bureaucracy; moe commits refuse until git merge --continue or --abort"
	page := read()
	if !strings.Contains(page.Automation, "merge paused") || !slices.Contains(page.Warnings, want) {
		t.Fatalf("automation = %q, warnings = %q; want the paused item and %q", page.Automation, page.Warnings, want)
	}
	gittest.Run(t, root, "merge", "--abort")
	page = read()
	if strings.Contains(page.Automation, "paused") || slices.Contains(page.Warnings, want) {
		t.Fatalf("after --abort: automation = %q, warnings = %q", page.Automation, page.Warnings)
	}
}

func TestConversationContextReadsWholeUTF8FilesAndPagedDirectory(t *testing.T) {
	root := conversationContextFixture(t)
	source := filepath.Join(root, project.SubmoduleDir("tele"))
	for _, dir := range []string{source, filepath.Join(source, "nested"), filepath.Join(source, ".git"), filepath.Join(source, ".moe")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	original := "original λ body\n" + strings.Repeat("λ", 100)
	for path, text := range map[string]string{"AGENTS.md": "project guidance", "README.md": original, "nested/original.txt": "relative original"} {
		if err := os.WriteFile(filepath.Join(source, path), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("nested/original.txt", filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	callback := testCatalogRead(root, "read_context")
	read := func(path string, offset int64, limit int) conversationContextChunk {
		t.Helper()
		value, err := callback(context.Background(), contextRequest(t, map[string]any{"project": "tele", "area": "source", "path": path, "offset": offset, "limit": limit}))
		if err != nil {
			t.Fatal(err)
		}
		return value.(conversationContextChunk)
	}
	before := gittest.Output(t, root, "status", "--porcelain")
	head := gittest.HeadSHA(t, root)
	var recovered strings.Builder
	var offset int64
	for {
		chunk := read("README.md", offset, 7)
		if !utf8.ValidString(chunk.Data) || chunk.Kind != "file" {
			t.Fatalf("bad UTF-8 chunk: %+v", chunk)
		}
		recovered.WriteString(chunk.Data)
		if chunk.Done {
			break
		}
		if chunk.Next <= offset {
			t.Fatal("chunk cursor did not advance")
		}
		offset = chunk.Next
	}
	if recovered.String() != original {
		t.Fatal("context silently clipped or summarized the original")
	}
	first := read(".", 0, 2)
	second := read(".", first.Next, 2)
	if strings.Join(first.Entries, ",") != "AGENTS.md,README.md" || first.Done || strings.Join(second.Entries, ",") != "link,nested/" || !second.Done {
		t.Fatalf("directory page/exclusions: %+v %+v", first, second)
	}
	if got := read("link", 0, 100).Data; got != "relative original" {
		t.Fatalf("local source link: %q", got)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("context read committed source changes")
	}
	after := gittest.Output(t, root, "status", "--porcelain")
	if before != after {
		t.Fatalf("context callback dirtied the tree: before %s after %s", before, after)
	}
	if err := os.Symlink(filepath.Join(source, "nested", "original.txt"), filepath.Join(source, "absolute-link")); err != nil {
		t.Fatal(err)
	}
	if got := read("absolute-link", 0, 100).Data; got != "relative original" {
		t.Fatalf("absolute link within source: %q", got)
	}
}

func TestConversationContextRefusesEscapesBinaryAndSpecialFiles(t *testing.T) {
	root := conversationContextFixture(t)
	source := filepath.Join(root, project.SubmoduleDir("tele"))
	if err := os.MkdirAll(filepath.Join(source, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "outside.txt"), []byte("must not be read through source"), 0600); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string][]byte{"binary": {0xff, 0x00}, "utf8": []byte("λλ"), ".git/private": []byte("private Git state")} {
		if err := os.WriteFile(filepath.Join(source, path), text, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "outside.txt"), filepath.Join(source, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git/private", filepath.Join(source, "private-link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(source, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		offset int64
		limit  int
	}{{"../outside.txt", 0, 100}, {"/etc/passwd", 0, 100}, {"escape", 0, 100}, {".git/private", 0, 100}, {"private-link", 0, 100}, {".moe/secret", 0, 100}, {"binary", 0, 100}, {"fifo", 0, 100}, {"utf8", 1, 10}, {"utf8", 0, 1}, {"utf8", 100, 10}} {
		_, err := testCatalogRead(root, "read_context")(context.Background(), contextRequest(t, map[string]any{"project": "tele", "area": "source", "path": tc.path, "offset": tc.offset, "limit": tc.limit}))
		if err == nil {
			t.Errorf("invalid context read accepted: %+v", tc)
		}
	}
}

func TestConversationJournalReadsOriginalBodiesWithStableRunFilterCursor(t *testing.T) {
	root := conversationContextFixture(t)
	for _, text := range []string{"one original", "two original"} {
		if _, err := input.Add(root, "tele", "work", text); err != nil {
			t.Fatal(err)
		}
	}
	callback := testCatalogRead(root, "read_journal")
	read := func(before string) conversationJournalPage {
		t.Helper()
		value, err := callback(context.Background(), contextRequest(t, map[string]any{"project": "tele", "run": "work", "before": before, "limit": 1}))
		if err != nil {
			t.Fatal(err)
		}
		return value.(conversationJournalPage)
	}
	head := gittest.HeadSHA(t, root)
	first := read("")
	if len(first.Entries) != 1 || first.Before == "" || !strings.Contains(first.Entries[0].Body, "MoE-Input-Added: tele/work#2") {
		t.Fatalf("newest journal result: %+v", first)
	}
	second := read(first.Before)
	if len(second.Entries) != 1 || first.Entries[0].Commit == second.Entries[0].Commit || !strings.Contains(second.Entries[0].Body, "MoE-Input-Added: tele/work#1") {
		t.Fatalf("older journal cursor: %+v", second)
	}
	for _, entry := range []conversationJournalEntry{first.Entries[0], second.Entries[0]} {
		raw, err := git.Output(root, "cat-file", "commit", entry.Commit)
		if err != nil {
			t.Fatal(err)
		}
		_, body, found := strings.Cut(raw, "\n\n")
		if !found || body != entry.Body {
			t.Fatalf("journal body changed: original %q got %q", body, entry.Body)
		}
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("journal read changed history")
	}
	for _, cursor := range []string{"--all", "HEAD~2", "../../other"} {
		if _, err := callback(context.Background(), contextRequest(t, map[string]any{"before": cursor, "limit": 1})); err == nil {
			t.Errorf("non-reference cursor accepted: %q", cursor)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := callback(ctx, contextRequest(t, map[string]any{"limit": 1})); err == nil {
		t.Fatal("cancelled journal read continued")
	}
}

func testCatalogRead(root, name string) func(context.Context, json.RawMessage) (any, error) {
	tool := testTool(mustCommandCatalog(root), name)
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		return tool.Read(ctx, conversation.ReadScope{}, raw)
	}
}
