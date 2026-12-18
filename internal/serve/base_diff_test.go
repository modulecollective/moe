package serve

import (
	"encoding/json"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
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

	u := baseFileHref(diffPage, url.Values{"view": {"split"}, "full": {"wide.txt"}}, literalBasePath)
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
		requireBaseText(t, getOK(t, s, baseFileHref(diffPage, nil, tc.path)), tc.note)
	}
	first := getOK(t, s, baseFileHref(diffPage, nil, "wide.txt"))
	requireBaseText(t, first, "line=5001")
	later := getOK(t, s, diffPage+"?file=wide.txt&line=5001")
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
	moved := getOK(t, s, baseCommentHref(diffPage, nil, literalBasePath, 1))
	requireBaseText(t, moved, `data-row="base:o:3"`)
	if strings.Contains(railItem(t, moved, 1), "is-changed") {
		t.Fatal("comment lost its quote after insertion at the base")
	}
}

func TestBaseReviewSavesAndRelocatesClippedQuote(t *testing.T) {
	dir := gittest.Init(t)
	src := rundiff.Source{Dir: dir, Branch: "moe/r", Default: "main"}
	const path = "passage.txt"
	first := "first selected line"
	second := strings.Repeat("x", 1998-len(first)-1-len(" ")) + " "
	passage := first + "\n" + second + "— more text\n/ third selected line"
	original := "preceding context\n" + passage + "\ntrailing context\n"
	base := gittest.WriteAndCommit(t, dir, path, original, "base passage")
	gittest.Run(t, dir, "update-ref", "refs/remotes/origin/main", base)
	gittest.Run(t, dir, "checkout", "-qb", src.Branch)
	blob := gittest.Output(t, dir, "rev-parse", base+":"+path)
	s, root := diffServerFor(t, src)

	form := url.Values{"path": {path}, "side": {"base"}, "start": {"2"}, "end": {"4"},
		"quote": {""}, "text": {"Review these lines"}, "expect_base": {base}, "expect_blob": {blob}}
	if code, saved := postComment(t, s, "/run/alpha/fix-it/comments", form); code != http.StatusOK || saved.ID != 1 || saved.Held != 1 {
		t.Fatalf("range save = %d %+v", code, saved)
	}
	entries, err := input.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	a := entries.Notes[0].Anchor
	if a.Path != path || a.Start != 2 || a.End != 4 || a.Base != base || a.Head != base || a.Blob != blob {
		t.Fatalf("saved range = %+v", a)
	}
	want := first + "\n" + second
	if a.Quote != want {
		t.Errorf("last bytes of saved quote = %q, want %q (length %d, want %d)",
			a.Quote[max(0, len(a.Quote)-12):], want[len(want)-12:], len(a.Quote), len(want))
	}

	journal := gittest.HeadSHA(t, root)
	form.Set("end", "6")
	if code, rejected := postComment(t, s, "/run/alpha/fix-it/comments", form); code != http.StatusBadRequest || !strings.Contains(rejected.Error, "outside") {
		t.Errorf("out-of-range save after clipping = %d %+v", code, rejected)
	}
	if gittest.HeadSHA(t, root) != journal {
		t.Fatal("rejected save changed the journal")
	}

	link := renderedDiffLink(t, railItem(t, getOK(t, s, diffPage), 1), "Open base file")
	moved := strings.Repeat("inserted above the passage\n", 10) + original
	next := gittest.WriteAndCommit(t, dir, path, moved, "move the passage")
	gittest.Run(t, dir, "update-ref", "refs/remotes/origin/main", next)
	gittest.WriteAndCommit(t, dir, path, moved+"run edit at EOF\n", "change the reviewed file")

	// The collapsed quote needs the first two selected lines. The closest
	// intact three-line range starts one row before the moved passage.
	reader := getOK(t, s, link.RequestURI())
	card := railItem(t, reader, 1)
	requireBaseText(t, card, `data-row="base:o:11"`)
	if strings.Contains(card, "is-changed") {
		t.Error("base reader marked the moved passage changed")
	}

	expanded := getOK(t, s, diffHref(diffPage, url.Values{"full": {path}}))
	card = railItem(t, expanded, 1)
	requireBaseText(t, card, `data-row="0:o:11"`)
	if strings.Contains(card, "is-changed") {
		t.Error("expanded patch marked the moved passage changed")
	}
}

func TestBaseReviewFindLiteralDot(t *testing.T) {
	for _, count := range []int{0, 19, 20, 21} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			src := rundiff.Source{Dir: gittest.Init(t), Canonical: gittest.Init(t), Branch: "moe/r", Default: "main"}
			gittest.WriteFile(t, filepath.Join(src.Dir, "README"), "no dot\n")
			var names []string
			if count > 0 {
				names = append(names, ".hidden")
				for i := range count - 2 {
					names = append(names, fmt.Sprintf("file%02d.txt", i))
				}
				names = append(names, "dotted.dir/plain")
			}
			for _, name := range names {
				gittest.WriteFile(t, filepath.Join(src.Dir, name), name+"\n")
			}
			base := gittest.Commit(t, src.Dir, "base names")
			gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", base)
			gittest.Run(t, src.Dir, "checkout", "-qb", src.Branch)
			head := gittest.WriteAndCommit(t, src.Dir, "README", "run content\n", "run change")
			s, root := diffServerFor(t, src)
			at := codeAtFor(t, src, "base:README")
			if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "Base feedback", nil, at); err != nil || at.PinErr != nil {
				t.Fatalf("save base feedback: %v, pin %v", err, at.PinErr)
			}

			check := func(query string) {
				t.Helper()
				var reply diffSearchReply
				if err := json.Unmarshal([]byte(getOK(t, s, diffPage+query)), &reply); err != nil {
					t.Fatal(err)
				}
				if want := names[:min(count, 20)]; reply.Base != base || reply.Error != "" ||
					reply.Paths == nil || !slices.Equal(reply.Paths, want) || reply.More != (count > 20) {
					t.Errorf("%s = %+v, want base %s, paths %q, more %t", query, reply, base, want, count > 20)
				}
			}
			historical := "?at=" + head + "&comment=1&find=."
			check("?find=.")
			check(historical)
			if ok, err := rundiff.PinFinal(src, "fix-it"); !ok || err != nil {
				t.Fatalf("pin final: %t, %v", ok, err)
			}
			if err := os.Rename(src.Dir, src.Dir+"-removed"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Rename(src.Dir+"-removed", src.Dir) })
			check("?find=.")
			check(historical)
		})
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
		page := getOK(t, s, baseCommentHref(diffPage, q, literalBasePath, i+1))
		requireBaseText(t, page, want)
		if strings.Contains(page, "Send to agent") || strings.Contains(page, "data-worktree") {
			t.Fatal("historical view was writable")
		}
	}
	requireBaseText(t, getOK(t, s, diffPage), "Show the diff as reviewed")
	gittest.Run(t, canonical, "update-ref", "-d", "refs/moe/review/fix-it/"+second)
	gittest.Run(t, canonical, "reflog", "expire", "--expire=now", "--all")
	gittest.Run(t, canonical, "prune", "--expire=now")
	page := getOK(t, s, baseCommentHref(diffPage, url.Values{"at": {second}, "comment": {"2"}}, literalBasePath, 2))
	requireBaseText(t, page, "was not pinned")
	requireBaseText(t, page, "second base")
}

func TestBaseReviewIndexOpensFirstWindow(t *testing.T) {
	src := baseReviewSource(t)
	s, root := diffServerFor(t, src)
	if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "End of file", nil,
		codeAtFor(t, src, "base:wide.txt:5002")); err != nil {
		t.Fatal(err)
	}
	newBase := gittest.WriteAndCommit(t, src.Dir, "wide.txt", "last line\n", "move the quote to line one")
	gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", newBase)

	checkIndex := func(label string) {
		t.Helper()
		page := getOK(t, s, diffPage)
		index := strings.SplitN(strings.SplitN(page, `id="diff-index-rows"`, 2)[1], `id="diff-body"`, 2)[0]
		if !strings.Contains(index, `href="`+diffPage+`?file=wide.txt"`) || strings.Contains(index, "line=5002") {
			t.Fatalf("%s index does not link to the first window: %s", label, index)
		}
		requireBaseText(t, getOK(t, s, diffPage+"?file=wide.txt"), `data-o="1"`)
	}
	checkIndex("comment-only")
	writeCanvas(t, root, "alpha", "fix-it", "design", "# Review wide.txt")
	s.opts.CanvasGate = func(stage, file, body string) CanvasGate {
		return CanvasGate{ReviewFiles: []rundiff.ReviewFile{{Path: "wide.txt", Reason: "Inspect the base."}}}
	}
	checkIndex("nomination")
	gittest.WriteAndCommit(t, src.Dir, "wide.txt", "last line\nadded\n", "change the file on the run")
	checkIndex("changed Base link")
	requireBaseText(t, getOK(t, s, baseCommentHref(diffPage, nil, "wide.txt", 1)), `data-row="base:o:1"`)
}

func TestBaseReviewHistoricalPictureLinks(t *testing.T) {
	src := baseReviewSource(t)
	first := gittest.WriteAndCommit(t, src.Dir, "logo.png", "\x00first picture", "first picture")
	second := gittest.WriteAndCommit(t, src.Dir, "logo.png", "\x00second picture", "second picture")
	head := gittest.WriteAndCommit(t, src.Dir, "logo.png", "\x00new picture", "new picture")
	s, root := diffServerFor(t, src)
	for _, base := range []string{first, second} {
		gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", base)
		if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "Picture feedback", nil,
			codeAtFor(t, src, "base:logo.png")); err != nil {
			t.Fatal(err)
		}
	}

	q := url.Values{"at": {head}, "comment": {"2"}, "view": {"split"}, "full": {"wide.txt", "logo.png"}}
	reader := getOK(t, s, baseFileHref(diffPage, q, "logo.png"))
	back := diffHref(diffPage, q)
	requireBaseText(t, reader, `href="`+html.EscapeString(back)+`"`)
	page := getOK(t, s, back)
	requireBaseText(t, page, `data-identity="`+second+".."+head+`"`)
	pair := url.Values{"at": {head}, "comment": {"2"}}
	for _, side := range []struct{ commit, content, caption, alt string }{
		{second, "\x00second picture", "Before", "logo.png before"},
		{head, "\x00new picture", "After", "logo.png"},
	} {
		blob := gittest.Output(t, src.Dir, "rev-parse", side.commit+":logo.png")
		link := diffHref(diffPage+"/blob/"+blob, pair)
		escaped := html.EscapeString(link)
		requireBaseText(t, page, `<figcaption>`+side.caption+`</figcaption><a href="`+escaped+
			`"><img src="`+escaped+`" alt="`+side.alt+`"`)
		if got := getOK(t, s, link); got != side.content {
			t.Errorf("%s body = %q", side.caption, got)
		}
	}
	for _, target := range []string{
		diffHref(diffPage+"/blob/"+gittest.Output(t, src.Dir, "rev-parse", first+":logo.png"), pair),
		diffHref(diffPage+"/blob/"+gittest.Output(t, src.Dir, "rev-parse", head+":logo.png"), url.Values{"at": {head}, "comment": {"999"}}),
		diffHref(diffPage+"/blob/"+gittest.Output(t, src.Dir, "rev-parse", head+":wide.txt"), pair),
	} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", target, nil))
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", target, rr.Code)
		}
	}
}

func requireBaseText(t *testing.T, body, want string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Errorf("response missing %q", want)
	}
}

func renderedDiffLink(t *testing.T, page, label string) *url.URL {
	t.Helper()
	before, _, found := strings.Cut(page, ">"+label+"</a>")
	if !found {
		t.Fatalf("missing link %q", label)
	}
	_, link, _ := strings.Cut(before[strings.LastIndex(before, "<a "):], `href="`)
	href, _, _ := strings.Cut(link, `"`)
	got, err := url.Parse(html.UnescapeString(href))
	if err != nil || href == "" {
		t.Fatalf("link %q = %q: %v", label, href, err)
	}
	return got
}

func TestBaseReviewLocatesCommentInSelectedPair(t *testing.T) {
	src := baseReviewSource(t)
	s, root := diffServerFor(t, src)
	first := gittest.HeadSHA(t, src.Dir)
	second := gittest.WriteAndCommit(t, src.Dir, "wide.txt", "last line\n"+strings.Repeat("tail\n", rundiff.MaxRows+1), "move the quote")
	head := gittest.WriteAndCommit(t, src.Dir, "empty", "run content\n", "run changes")
	for i, save := range []struct{ base, address string }{{first, "base:wide.txt:5002"}, {second, "base:empty"}} {
		gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", save.base)
		if entry, err := input.AddWithOrigin(root, "alpha", "fix-it", save.address, nil, codeAtFor(t, src, save.address)); err != nil || entry.ID != i+1 {
			t.Fatalf("save %s = %d: %v", save.address, entry.ID, err)
		}
	}
	pair := url.Values{"at": {head}, "comment": {"2"}, "view": {"split"}, "full": {"wide.txt", "empty"}}
	assertLink := func(link *url.URL, params url.Values, fragment string) {
		t.Helper()
		if link.Path != diffPage || link.Query().Encode() != params.Encode() || link.Fragment != fragment {
			t.Fatalf("link %s, want %s#%s", link, diffHref(diffPage, params), fragment)
		}
	}
	checkRows := func(link *url.URL, base string, line int) string {
		t.Helper()
		page := getOK(t, s, link.RequestURI())
		requireBaseText(t, page, `data-identity="`+base+".."+head+`"`)
		requireBaseText(t, railItem(t, page, 1), fmt.Sprintf(`data-row="base:o:%d"`, line))
		requireBaseText(t, page, fmt.Sprintf(`class="drow ctx base-row" data-o="%d"`, line))
		return page
	}
	for _, file := range []string{"", "empty"} {
		q := url.Values{}
		for k, v := range pair {
			q[k] = v
		}
		if file != "" {
			q.Set("file", file)
		}
		item := railItem(t, getOK(t, s, diffHref(diffPage, q)), 1)
		open := renderedDiffLink(t, item, "Open base file")
		q.Set("file", "wide.txt")
		q.Set("locate", "1")
		assertLink(open, q, "comment-1")
		moved := checkRows(open, second, 1)
		fromMoved := renderedDiffLink(t, railItem(t, moved, 1), "Show the diff as reviewed")
		if fromMoved.Query().Get("comment") != "1" || fromMoved.Query().Get("locate") != "1" {
			t.Fatalf("moved comment lost its original comparison: %s", fromMoved)
		}
		requireBaseText(t, getOK(t, s, open.RequestURI()+"&live=1"), `data-row="base:o:1"`)
		next := renderedDiffLink(t, moved, "Next lines")
		q.Del("locate")
		q.Set("line", "5001")
		q.Set("window", "1")
		assertLink(next, q, "")
		for range 2 {
			later := getOK(t, s, next.RequestURI())
			requireBaseText(t, later, `data-identity="`+second+".."+head+`"`)
			requireBaseText(t, later, `class="drow ctx base-row" data-o="5001"`)
			if strings.Contains(later, `class="drow ctx base-row" data-o="1"`) {
				t.Fatal("Next lines returned to the comment")
			}
		}
		requireBaseText(t, getOK(t, s, next.RequestURI()+"&locate=1"), `class="drow ctx base-row" data-o="5001"`)

		reviewed := renderedDiffLink(t, item, "Show the diff as reviewed")
		q.Set("comment", "1")
		q.Set("locate", "1")
		q.Del("line")
		q.Del("window")
		assertLink(reviewed, q, "comment-1")
		checkRows(reviewed, first, 5002)
	}
	runPage := getOK(t, s, "/run/alpha/fix-it")
	fromRun := renderedDiffLink(t, runPage, "base:wide.txt:5002")
	assertLink(fromRun, url.Values{"file": {"wide.txt"}, "locate": {"1"}}, "comment-1")
	checkRows(fromRun, second, 1)
	legacy, err := url.Parse(diffPage + "?comment=1&file=wide.txt&line=5002#comment-1")
	if err != nil {
		t.Fatal(err)
	}
	checkRows(legacy, second, 1)
	requireBaseText(t, getOK(t, s, diffPage+"?file=wide.txt&locate=1&line=5002"), `class="drow ctx base-row" data-o="1"`)
	requireBaseText(t, getOK(t, s, diffPage+"?file=wide.txt&line=5002"), `class="drow ctx base-row" data-o="5002"`)

	original := diffPage + "?at=" + head + "&comment=1&file=wide.txt"
	requireBaseText(t, getOK(t, s, original), `class="drow ctx base-row" data-o="1"`)
	for _, target := range []string{"2", "999", "0", "", "1&locate=2"} {
		page := getOK(t, s, original+"&line=5002&locate="+target)
		requireBaseText(t, page, `data-identity="`+first+".."+head+`"`)
		requireBaseText(t, page, `class="drow ctx base-row" data-o="1"`)
		requireBaseText(t, page, "This comment cannot be located in this file.")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", diffPage+"?at="+head+"&comment=999&file=wide.txt&locate=1", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("invalid pair = %d", rec.Code)
	}
}

func TestBaseReviewIndexGroupsCommentsByOldThenNewPath(t *testing.T) {
	for _, rename := range []bool{false, true} {
		t.Run(fmt.Sprintf("rename=%t", rename), func(t *testing.T) {
			src := baseReviewSource(t)
			s, root := diffServerFor(t, src)
			a := gittest.HeadSHA(t, src.Dir)
			const original = "old.txt"
			const added = "zz-added.txt"
			const text = "one\ntwo\nthree\nfour\nfive\nsix\n"
			if rename {
				a = gittest.WriteAndCommit(t, src.Dir, original, text, "old path")
				gittest.Run(t, src.Dir, "mv", original, added)
				gittest.Run(t, src.Dir, "commit", "-m", "rename the file")
			} else {
				gittest.WriteAndCommit(t, src.Dir, added, text, "add the file")
			}
			b := gittest.HeadSHA(t, src.Dir)
			for i := range rundiff.MaxFiles {
				gittest.WriteFile(t, filepath.Join(src.Dir, fmt.Sprintf("%04d.txt", i)), "patch entry\n")
			}
			gittest.WriteFile(t, filepath.Join(src.Dir, added), text+"seven\n")
			head := gittest.Commit(t, src.Dir, "run changes")
			for i, save := range []struct{ base, address string }{{a, "code:" + added}, {b, "base:" + added}, {b, "base:" + added + ":1"}} {
				gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", save.base)
				if entry, err := input.AddWithOrigin(root, "alpha", "fix-it", save.address, nil, codeAtFor(t, src, save.address)); err != nil || entry.ID != i+1 {
					t.Fatalf("save %s = %d: %v", save.address, entry.ID, err)
				}
			}
			if code, result := postComment(t, s, "/run/alpha/fix-it/comments/3/withdraw", nil); code != http.StatusOK {
				t.Fatalf("withdraw = %d %+v", code, result)
			}
			writeCanvas(t, root, "alpha", "fix-it", "design", "# Review")
			s.opts.CanvasGate = func(stage, file, body string) CanvasGate {
				return CanvasGate{ReviewFiles: []rundiff.ReviewFile{{Path: added, Reason: "Review this path."}}}
			}
			for i, base := range []string{a, b} {
				query := diffPage + "?at=" + head + "&comment=" + fmt.Sprint(i+1)
				for _, extra := range []string{"", "&live=1", "&file=" + added} {
					page := getOK(t, s, query+extra)
					requireBaseText(t, page, `data-identity="`+base+".."+head+`"`)
					requireBaseText(t, page, "1 with comments")
					_, index, _ := strings.Cut(page, `id="diff-index-rows"`)
					index, _, _ = strings.Cut(index, "</ol>")
					if strings.Count(index, added+"</span>") != 1 {
						t.Fatalf("expected one index row for %s, at %s%s", added, query, extra)
					}
					for row := range strings.SplitSeq(index, "</li>") {
						if !strings.Contains(row, added+"</span>") {
							continue
						}
						requireBaseText(t, row, `title="2 comments"`)
						requireBaseText(t, row, "Review this path.")
						requireBaseText(t, row, "Patch omitted")
						basePath := added
						if i == 0 {
							basePath = original
						}
						if i == 0 && !rename {
							if strings.Contains(row, "diff-index-base") {
								t.Fatal("an addition has a Base link")
							}
						} else if link := renderedDiffLink(t, row, "Base"); link.Query().Get("file") != basePath {
							t.Fatalf("Base opens %s, want %s", link, basePath)
						}
					}
					if i == 0 {
						historical := renderedDiffLink(t, railItem(t, page, 2), "Show the diff as reviewed")
						requireBaseText(t, getOK(t, s, historical.RequestURI()), `data-row="base:file"`)
						if historical.Query().Get("comment") != "2" || historical.Query().Get("file") != added {
							t.Fatalf("grouping retargeted comment: %s", historical)
						}
					}
				}
			}
		})
	}
}

// readMarkRE is one eye as every row and card renders it: its revision id
// and its box's label, the path.
var readMarkRE = regexp.MustCompile(`<label class="diff-read" hidden><input class="sr-only" type="checkbox" autocomplete="off" data-read="([0-9a-f]{32})" aria-label="Read ([^"]*)"><span class="eye eye-unread" title="Mark as read" aria-hidden="true"><svg [^>]*>.*?</svg></span><span class="eye eye-read" title="Mark as unread" aria-hidden="true"><svg [^>]*>.*?</svg></span></label>`)

// readMarks maps each Files row's read mark (its box's label, the path)
// to its revision id, from a page or live response: the visually hidden
// box, then the slashed eye titled Mark as read and the open eye titled
// Mark as unread, with no visible Read text.
func readMarks(t *testing.T, page string) map[string]string {
	t.Helper()
	_, index, ok := strings.Cut(page, `id="diff-index-rows"`)
	if !ok {
		t.Fatalf("no Files rows\n%s", page)
	}
	index, _, _ = strings.Cut(index, "</ol>")
	out := map[string]string{}
	rows := strings.Count(index, "<li")
	for _, m := range readMarkRE.FindAllStringSubmatch(index, -1) {
		out[html.UnescapeString(m[2])] = m[1]
	}
	if len(out) != rows || strings.Contains(index, "checked") {
		t.Fatalf("%d rows, %d Read boxes, or a box rendered checked\n%s", rows, len(out), index)
	}
	return out
}

// TestDiffFilesReadMarkIdentity: every Files row carries one hidden Read
// box, named for its path and keyed by the row's revision. Head commits
// that leave a file alone keep its key; a changed object, a rename or a
// new merge base starts a new one. The list says whose run the keys are
// scoped to, and the boxes ride the live response unchanged.
func TestDiffFilesReadMarkIdentity(t *testing.T) {
	src := baseReviewSource(t)
	s, root := diffServerFor(t, src)
	writeCanvas(t, root, "alpha", "fix-it", "design", "# Review")
	s.opts.CanvasGate = func(stage, file, body string) CanvasGate {
		return CanvasGate{ReviewFiles: []rundiff.ReviewFile{
			{Path: "wide.txt", Reason: "Inspect the base."},
			{Path: "wide.txt", Reason: "Twice, for another reason."},
			{Path: "empty", Reason: "Check it stays empty."},
		}}
	}
	page := getOK(t, s, diffPage)
	requireBaseText(t, page, `data-diff-index data-read-run="alpha/fix-it"`)
	requireBaseText(t, page, `id="diff-read-note" role="status" hidden>`)
	empty := readMarks(t, page)
	if len(empty) != 2 || empty["wide.txt"] == "" || empty["empty"] == "" || empty["wide.txt"] == empty["empty"] {
		t.Fatalf("nominated rows on an empty branch: %v", empty)
	}
	if live := readMarks(t, getOK(t, s, diffPage+"?live=1")); !maps.Equal(live, empty) {
		t.Fatalf("live rows %v, page rows %v", live, empty)
	}

	// The branch changes one nominated file, adds an unrelated one and
	// renames another; the untouched nomination keeps its key.
	gittest.WriteAndCommit(t, src.Dir, "empty", "now full\n", "fill empty")
	gittest.WriteAndCommit(t, src.Dir, "added.txt", "new\n", "add a file")
	gittest.Run(t, src.Dir, "mv", "binary", "renamed")
	gittest.Commit(t, src.Dir, "rename")
	changed := readMarks(t, getOK(t, s, diffPage))
	if changed["wide.txt"] != empty["wide.txt"] || changed["empty"] == empty["empty"] || changed["binary → renamed"] == "" || changed["added.txt"] == "" {
		t.Fatalf("after changes: %v (before %v)", changed, empty)
	}
	// An unrelated head commit keeps every key; a new version of a changed
	// file changes only that one.
	gittest.WriteAndCommit(t, src.Dir, "other.txt", "x\n", "unrelated")
	later := readMarks(t, getOK(t, s, diffPage+"?live=1"))
	for _, p := range []string{"wide.txt", "empty", "binary → renamed", "added.txt"} {
		if later[p] != changed[p] {
			t.Errorf("%s key moved with an unrelated commit", p)
		}
	}
	gittest.WriteAndCommit(t, src.Dir, "added.txt", "newer\n", "edit the added file")
	if again := readMarks(t, getOK(t, s, diffPage)); again["added.txt"] == later["added.txt"] || again["empty"] != later["empty"] {
		t.Errorf("a changed object kept its key, or an unchanged one moved: %v", again)
	}

	// A new merge base starts base-only rows fresh, even with the same blob.
	newBase := gittest.WriteAndCommit(t, src.Dir, "elsewhere.txt", "base moves\n", "base moves")
	gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", newBase)
	if moved := readMarks(t, getOK(t, s, diffPage)); moved["wide.txt"] == "" || moved["wide.txt"] == empty["wide.txt"] {
		t.Errorf("a new base kept the base-only key: %v", moved)
	}
}

// cardMark is the one eye in the header of the card whose section is
// given, "" for a header without one.
func cardMark(t *testing.T, section string) (label, id string) {
	t.Helper()
	head, _, ok := strings.Cut(section, "</summary>")
	if !ok || strings.Count(section, "data-read=") != strings.Count(head, "data-read=") {
		t.Fatalf("no header, or an eye outside it\n%s", section)
	}
	marks := readMarkRE.FindAllStringSubmatch(head, -1)
	if len(marks) != strings.Count(head, "data-read=") || len(marks) > 1 {
		t.Fatalf("%d eyes in a header\n%s", len(marks), head)
	}
	if len(marks) == 0 {
		return "", ""
	}
	return html.UnescapeString(marks[0][2]), marks[0][1]
}

// wantPatchMarks checks every patch card on the page against its row: the
// same label and revision, patch cards with no lines included.
func wantPatchMarks(t *testing.T, page string) {
	t.Helper()
	rows := readMarks(t, page)
	sections := strings.Split(page, `<details class="diff-file"`)[1:]
	if len(sections) == 0 {
		t.Fatal("no cards")
	}
	for _, sec := range sections {
		if label, id := cardMark(t, sec); id == "" || rows[label] != id {
			t.Errorf("card %q has mark %q, its row %q", label, id, rows[label])
		}
	}
}

// TestDiffCardsCarryTheirRowsReadMark: each Build patch card has the eye
// of its Files row, whatever the file's kind, the view or the comparison;
// a live response carries the rows alone; and Push has no eyes.
func TestDiffCardsCarryTheirRowsReadMark(t *testing.T) {
	s, src := diffServer(t)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	page := getOK(t, s, diffPage)
	rows := readMarks(t, page)
	if n := strings.Count(page, "data-read="); len(rows) != len(d.Files) || n != 2*len(d.Files) {
		t.Fatalf("%d rows and %d eyes for %d files", len(rows), n, len(d.Files))
	}
	for _, u := range []string{diffPage, diffPage + "?view=split", diffPage + "?full=" + rundifftest.Modified} {
		wantPatchMarks(t, getOK(t, s, u))
	}
	for _, p := range []string{rundifftest.Binary, rundifftest.Image, rundifftest.Submodule, rundifftest.MovedTo, rundifftest.ModeOnly, rundifftest.Turned, rundifftest.Deleted} {
		if _, id := cardMark(t, fileSection(t, page, p)); id == "" {
			t.Errorf("%s: no eye on its card", p)
		}
	}
	live := getOK(t, s, diffPage+"?live=1")
	if got := readMarks(t, live); !maps.Equal(got, rows) || strings.Count(live, "data-read=") != len(rows) {
		t.Errorf("live rows %v, page rows %v", got, rows)
	}

	// The kept and as-reviewed comparisons take no comments, but still
	// take marks. What shipped is a plain diff.
	f := newReviewFixture(t)
	for _, u := range []string{diffPage, diffPage + "?at=" + f.reviewed} {
		kept := getOK(t, f.s, u)
		requireBaseText(t, kept, `data-comments="closed"`)
		wantPatchMarks(t, kept)
	}
	f.merge(t, f.squash(t))
	if push := getOK(t, f.s, pushDiffPage); !strings.Contains(push, `class="diff-file-head"`) || strings.Contains(push, "data-read") || strings.Contains(push, "diff-read") {
		t.Error("the shipped diff has read marks, or no cards")
	}
}

// TestBaseCardReadMark: a base file card carries the mark of the change
// to that original path, a rename or deletion included, else the base
// file's own, which is the one its row has if it is later listed. A file
// that does not open has none.
func TestBaseCardReadMark(t *testing.T) {
	open := func(s *server, p string) (page, label, id string) {
		t.Helper()
		page = getOK(t, s, diffPage+"?file="+url.QueryEscape(p))
		_, sec, _ := strings.Cut(page, `id="file-base"`)
		label, id = cardMark(t, sec)
		return page, label, id
	}
	s, _ := diffServer(t)
	rows := readMarks(t, getOK(t, s, diffPage))
	for p, want := range map[string]string{
		rundifftest.RenamedFrom: rundifftest.RenamedFrom + " → " + rundifftest.RenamedTo,
		rundifftest.MovedFrom:   rundifftest.MovedFrom + " → " + rundifftest.MovedTo,
		rundifftest.Deleted:     rundifftest.Deleted,
		rundifftest.Modified:    rundifftest.Modified,
		rundifftest.Binary:      rundifftest.Binary,
	} {
		if _, label, id := open(s, p); label != want || id == "" || id != rows[want] {
			t.Errorf("%s at the base: mark %q %q, its row %q", p, label, id, rows[want])
		}
	}
	for _, p := range []string{rundifftest.Added, rundifftest.RenamedTo, "no/such/file"} {
		if page, _, id := open(s, p); id != "" || !strings.Contains(page, "Cannot open this file at the base.") {
			t.Errorf("%s did not open but has mark %q", p, id)
		}
	}

	// On an empty branch: a search result is not listed, and its mark is
	// the row's once a gate nominates it.
	s, root := diffServerFor(t, baseReviewSource(t))
	page, label, searched := open(s, "wide.txt")
	if label != "wide.txt" || searched == "" || strings.Count(page, "data-read=") != 1 {
		t.Fatalf("unlisted file: mark %q %q on\n%s", label, searched, page)
	}
	writeCanvas(t, root, "alpha", "fix-it", "design", "# Review")
	s.opts.CanvasGate = func(stage, file, body string) CanvasGate {
		return CanvasGate{ReviewFiles: []rundiff.ReviewFile{{Path: "wide.txt", Reason: "Inspect the base."}}}
	}
	page, _, id := open(s, "wide.txt")
	if row := readMarks(t, page)["wide.txt"]; id != searched || row != searched {
		t.Errorf("nominated file: card %q, row %q, as a search result %q", id, row, searched)
	}
	if _, _, id := open(s, "missing.txt"); id != "" {
		t.Errorf("a failed lookup has mark %q", id)
	}
}

// The read mark's state is the hidden box's: diff.css shows the slashed
// eye until it is checked and the open eye after, and rings the whole
// eye when the box has keyboard focus.
func TestDiffReadEyeFollowsTheBox(t *testing.T) {
	rules := cssScopes(t, "diff.css")[""]
	for sel, want := range map[string]string{
		".diff-read input:checked ~ .eye-read":   "display: block",
		".diff-read input:checked ~ .eye-unread": "display: none",
		".diff-read .eye-read":                   "display: none",
		".diff-read:has(input:focus-visible)":    "outline: 2px solid",
		".diff-read":                             "width: var(--read-size)",
		".diff-main":                             "--read-size: 2.25rem",
	} {
		if r, ok := hasSelector(rules, sel); !ok || !strings.Contains(r.Body, want) {
			t.Errorf("diff.css %s lacks %q: %+v", sel, want, r)
		}
	}
}
