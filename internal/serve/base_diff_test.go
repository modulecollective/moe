package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/rundiff"
)

const literalBasePath = "one/:(glob) [unit] & ü.go"

func baseReviewSource(t *testing.T) rundiff.Source {
	t.Helper()
	dir := gittest.Init(t)
	gittest.WriteFile(t, filepath.Join(dir, literalBasePath), "package unit\nlast without newline")
	gittest.WriteFile(t, filepath.Join(dir, "two", filepath.Base(literalBasePath)), "other basename\n")
	gittest.WriteFile(t, filepath.Join(dir, "wide.txt"), strings.Repeat("a\n", rundiff.MaxRows)+strings.Repeat("ü", 9000)+"\nlast line")
	gittest.WriteFile(t, filepath.Join(dir, "binary"), "header\x00tail\n")
	gittest.WriteFile(t, filepath.Join(dir, "empty"), "")
	if err := os.Symlink("untracked-target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	parent := gittest.Commit(t, dir, "base entries")
	gittest.Run(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+parent+",gitlink")
	gittest.Run(t, dir, "commit", "-m", "base gitlink")
	gittest.Run(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, dir, "checkout", "-qb", "moe/r")
	return rundiff.Source{Dir: dir, Branch: "moe/r", Default: "main"}
}

func TestBaseReviewFindOpenAndSave(t *testing.T) {
	src := baseReviewSource(t)
	s, root := diffServerFor(t, src)
	journal := gittest.HeadSHA(t, root)
	base, head, err := rundiff.Ends(src)
	if err != nil || base != head {
		t.Fatalf("empty comparison = %q..%q %v", base, head, err)
	}
	var gitCalls []string
	prior := git.Hook
	git.Hook = func(dir string, args []string, _ time.Duration, _ error) {
		if dir == src.Dir {
			gitCalls = append(gitCalls, strings.Join(args, " "))
		}
	}
	t.Cleanup(func() { git.Hook = prior })
	page := getOK(t, s, diffPage)
	for _, want := range []string{"Commits only", "No changes yet", "Find file", "Send to agent"} {
		requireBaseText(t, page, want)
	}
	live := getOK(t, s, diffPage+"?live=1")
	requireBaseText(t, live, `id="diff-index-rows"`)
	for _, cmd := range gitCalls {
		if strings.Contains(cmd, "ls-tree") || strings.Contains(cmd, "status") || strings.Contains(cmd, "cat-file") {
			t.Errorf("initial or live list read: %s", cmd)
		}
	}

	u := baseFileHref(diffPage, url.Values{"view": {"split"}, "full": {"wide.txt"}}, literalBasePath, 0, 0)
	gitCalls = nil
	open := getOK(t, s, u)
	for _, want := range []string{"Back to files", "last without newline", `data-base-file`, `data-o="2"`, `data-view="split"`, "full=wide.txt"} {
		requireBaseText(t, open, want)
	}
	if strings.Contains(open, `class="dpair"`) || strings.Contains(getOK(t, s, diffPage), "last without newline") || gittest.HeadSHA(t, root) != journal {
		t.Fatal("opening an unlisted file expanded the patch or journal")
	}
	for _, cmd := range gitCalls {
		if strings.Contains(cmd, "ls-tree -r") {
			t.Fatalf("exact lookup inventoried the tree: %s", cmd)
		}
	}
	gitCalls = nil
	reply := func(q string) diffSearchReply {
		t.Helper()
		var result diffSearchReply
		if err := json.Unmarshal([]byte(getOK(t, s, diffHref(diffPage, url.Values{"find": {q}}))), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if result := reply("UNIT] & Ü"); len(result.Paths) != 2 || result.Paths[0] != literalBasePath || result.Base != base {
		t.Fatalf("basename matches = %+v", result)
	}
	if result := reply(strings.ToUpper(literalBasePath)); len(result.Paths) != 1 || result.Paths[0] != literalBasePath {
		t.Fatalf("full path match = %+v", result)
	}
	if n := strings.Count(strings.Join(gitCalls, "\n"), "ls-tree -r"); n != 1 {
		t.Fatalf("two queries ran %d inventories: %v", n, gitCalls)
	}

	f, err := rundiff.ResolveBase(t.Context(), src.Dir, base, literalBasePath)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, filepath.Join(src.Dir, literalBasePath), "dirty checkout\n")
	post := func(path, side, start, end string, expectations bool) (int, commentReply) {
		t.Helper()
		values := url.Values{"path": {path}, "side": {side}, "start": {start}, "end": {end}, "text": {"Review this"}}
		if expectations {
			values.Set("expect_base", base)
			values.Set("expect_blob", f.Blob)
		}
		return postComment(t, s, "/run/alpha/fix-it/comments", values)
	}
	if code, saved := post(literalBasePath, "base", "2", "2", true); code != http.StatusOK || saved.ID != 1 || saved.Held != 1 {
		t.Fatalf("range save = %d %+v", code, saved)
	}
	entries, err := input.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	a := entries.Notes[0].Anchor
	if a.Base != base || a.Head != head || a.Blob != f.Blob || a.Quote != "last without newline" || a.Hunk == nil || a.Hunk.Rows[1].Old != 2 || a.Hunk.Rows[1].New != 0 {
		t.Fatalf("stored base anchor = %+v", a)
	}
	patch := getOK(t, s, diffPage)
	for _, want := range []string{"1 with comments", "Open base file", "Show the diff as reviewed", "last without newline"} {
		requireBaseText(t, patch, want)
	}
	requireBaseText(t, getOK(t, s, u), `data-row="base:o:2"`)
	requireBaseText(t, getOK(t, s, "/run/alpha/fix-it"), `#comment-1`)
	for _, tc := range []struct{ path, side, start, end string }{
		{literalBasePath, "", "2", "2"}, {literalBasePath, "base", "3", "3"},
		{"../outside", "base", "0", "0"}, {"one", "base", "0", "0"},
		{"untracked-target", "base", "0", "0"}, {"binary", "base", "1", "1"},
	} {
		if code, result := post(tc.path, tc.side, tc.start, tc.end, false); code != http.StatusBadRequest {
			t.Errorf("invalid %v = %d %+v", tc, code, result)
		}
	}
	for _, tc := range []struct{ path, note string }{
		{"binary", "Binary file."}, {"gitlink", "Submodule pointer."}, {"empty", "Empty file."},
		{"link", "untracked-target"}, {"../broken", "repository-relative filename"}, {"missing", "no such file at the base"},
	} {
		requireBaseText(t, getOK(t, s, baseFileHref(diffPage, nil, tc.path, 0, 0)), tc.note)
	}
	first := getOK(t, s, baseFileHref(diffPage, nil, "wide.txt", 1, 0))
	requireBaseText(t, first, "line=5001")
	later := getOK(t, s, baseFileHref(diffPage, nil, "wide.txt", 5001, 0))
	for _, want := range []string{`data-o="5001" data-clipped`, `data-o="5002"`, "last line"} {
		requireBaseText(t, later, want)
	}

	gittest.Run(t, src.Dir, "commit", "--allow-empty", "-m", "run-only movement")
	if code, result := post(literalBasePath, "base", "0", "0", true); code != http.StatusOK || result.ID != 2 {
		t.Fatalf("head-only move = %d %+v", code, result)
	}
	if code, result := postComment(t, s, "/run/alpha/fix-it/comments/2/edit", url.Values{"text": {"Updated feedback"}}); code != http.StatusOK {
		t.Fatalf("edit held whole-file comment = %d %+v", code, result)
	}
	if code, result := postComment(t, s, "/run/alpha/fix-it/comments/2/withdraw", nil); code != http.StatusOK {
		t.Fatalf("withdraw held whole-file comment = %d %+v", code, result)
	}
	gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	if code, result := post(literalBasePath, "base", "2", "2", true); code != http.StatusConflict || !result.Refresh {
		t.Fatalf("stale save = %d %+v", code, result)
	}
	gitCalls = nil
	if result := reply("unit"); result.Base == base || len(result.Paths) != 2 || !strings.Contains(strings.Join(gitCalls, "\n"), "ls-tree -r") {
		t.Fatalf("moved base inventory = %+v; %v", result, gitCalls)
	}
	newBase := gittest.WriteAndCommit(t, src.Dir, literalBasePath, "// inserted\npackage unit\nlast without newline", "shift the base comment")
	gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", newBase)
	moved := getOK(t, s, baseCommentHref(diffPage, nil, literalBasePath, 2, 1))
	requireBaseText(t, moved, `data-row="base:o:3"`)
	if strings.Contains(railItem(t, moved, 1), "is-changed") {
		t.Fatal("comment lost its quote after insertion at the base")
	}
}

func TestBaseReviewHistoricalPair(t *testing.T) {
	src := baseReviewSource(t)
	canonical := gittest.Init(t)
	src.Canonical = canonical
	s, root := diffServerFor(t, src)
	first, _, err := rundiff.Ends(src)
	if err != nil {
		t.Fatal(err)
	}
	second := gittest.WriteAndCommit(t, src.Dir, literalBasePath, "second base\n", "second version")
	for _, base := range []string{first, second} {
		gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", base)
		at := codeAtFor(t, src, "base:"+literalBasePath+":1")
		if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "As reviewed", nil, at); err != nil || at.PinErr != nil {
			t.Fatalf("save at %s: %v, pin %v", base, err, at.PinErr)
		}
	}
	if err := os.Rename(src.Dir, src.Dir+"-removed"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(src.Dir+"-removed", src.Dir) })
	for i, want := range []string{"package unit", "second base"} {
		q := url.Values{"at": {second}, "comment": {fmt.Sprint(i + 1)}}
		page := getOK(t, s, baseFileHref(diffPage, q, literalBasePath, 1, i+1))
		requireBaseText(t, page, want)
		if strings.Contains(page, "Send to agent") || strings.Contains(page, "data-worktree") {
			t.Fatal("historical view was writable")
		}
	}
	requireBaseText(t, getOK(t, s, diffPage), "Show the diff as reviewed")
	gittest.Run(t, canonical, "update-ref", "-d", "refs/moe/review/fix-it/"+second)
	gittest.Run(t, canonical, "reflog", "expire", "--expire=now", "--all")
	gittest.Run(t, canonical, "prune", "--expire=now")
	page := getOK(t, s, baseFileHref(diffPage, url.Values{"at": {second}, "comment": {"2"}}, literalBasePath, 1, 2))
	requireBaseText(t, page, "was not pinned")
	requireBaseText(t, page, "second base")
}

func requireBaseText(t *testing.T, body, want string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Errorf("response missing %q", want)
	}
}
