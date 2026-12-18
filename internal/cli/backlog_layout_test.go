package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/backlog"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
)

const groupedLayout = "# Release\n> Ship it.\n\n- beta/c\n\n# Search\n- moe/a\n- moe/b\n\n# Later\n"

func layoutBoard(t *testing.T) string {
	t.Helper()
	root := walkBoard(t)
	docketRuns(t, root, "moe/b")
	gittest.WriteAndCommit(t, root, backlog.FileName, groupedLayout, "layout")
	return root
}

// landing is the Location a committed Board post redirects to: the
// group (by serve's headingID) or row it changed, which docket.js focuses.
func landing(group string) string {
	return "/#blh-" + backlog.Digest([]string{group, ""})
}

func backlogKeys(rows []dash.Row) []string {
	var out []string
	for _, r := range rows {
		if r.Bucket == dash.BucketBacklog {
			out = append(out, r.Project+"/"+r.Run)
		}
	}
	return out
}

func readLayout(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, backlog.FileName))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// One projection: the Board's gather, the run list, chat's read_state and
// `moe backlog list` all read the Backlog in the layout's order, with a
// docketed slot hidden, and reading writes nothing.
func TestBacklogLayoutOrdersEveryReadSurface(t *testing.T) {
	root := layoutBoard(t)
	head := gittest.HeadSHA(t, root)
	docketBefore, _ := docket.Read(root)
	want := []string{"beta/d", "beta/c", "moe/a"}

	snap := gatherBoard(t, root, dashFilter{})
	if got := backlogKeys(snap.Rows); !slices.Equal(got, want) {
		t.Fatalf("board backlog %v, want %v", got, want)
	}
	for _, r := range snap.Rows {
		switch r.Project + "/" + r.Run {
		case "beta/c":
			if r.Group != "Release" {
				t.Errorf("beta/c group %q", r.Group)
			}
		case "moe/a":
			if r.Group != "Search" {
				t.Errorf("moe/a group %q", r.Group)
			}
		}
	}
	rel, _ := snap.Backlog.View.Heading(backlog.Place{Group: "Release"})
	if rel.Count != 1 || !slices.Equal(rel.Runs, []string{"beta/c"}) {
		t.Fatalf("Release counts %d %v", rel.Count, rel.Runs)
	}
	// Search's count is its own shown runs: the docketed moe/b slot is
	// hidden and counts nowhere.
	if search, _ := snap.Backlog.View.Heading(backlog.Place{Group: "Search"}); search.Count != 1 {
		t.Fatalf("Search counts %d %v", search.Count, search.Runs)
	}
	rows, err := listRuns(t.Context(), root, runListRequest{Backlog: true})
	if err != nil || !slices.Equal(backlogKeys(rows), want) {
		t.Fatalf("run list --backlog %v %v", backlogKeys(rows), err)
	}
	// A project filter keeps the order within the project.
	hub := gatherBoard(t, root, dashFilter{ProjectFilter: "beta"})
	if got := backlogKeys(hub.Rows); !slices.Equal(got, []string{"beta/d", "beta/c"}) {
		t.Fatalf("beta hub backlog %v", got)
	}
	// The hub page labels only its own runs' headings, as read-only context.
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	hubPage := getServeBody(t, srv.Handler(), "/projects/beta")
	hubBacklog := sectionOf(hubPage, "Backlog")
	if strings.Count(hubBacklog, `class="bl-ctx"`) != 1 || !strings.Contains(hubBacklog, `</li><li class="bl-ctx">Release</li><li class="run-card">`) || strings.Contains(hubPage, `action="/backlog"`) {
		t.Fatalf("hub heading context:\n%s", hubBacklog)
	}
	page, err := conversationReadState(t.Context(), root, stateRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var stateOrder []string
	for _, it := range page.Items {
		if it.Row.Bucket == dash.BucketBacklog {
			stateOrder = append(stateOrder, it.Row.Project+"/"+it.Row.Run)
		}
	}
	if !slices.Equal(stateOrder, want) {
		t.Fatalf("read_state backlog %v", stateOrder)
	}
	t.Chdir(root)
	var out, errb bytes.Buffer
	if code := runBacklogList(nil, &out, &errb); code != 0 {
		t.Fatalf("backlog list: %s", &errb)
	}
	if got := out.String(); got != "- beta/d\n\n# Release\n> Ship it.\n\n- beta/c\n\n# Search\n- moe/a\n\n# Later\n" {
		t.Fatalf("backlog list:\n%s", got)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("a read committed")
	}
	if d, _ := docket.Read(root); string(d.Body) != string(docketBefore.Body) {
		t.Fatal("a layout read changed the docket")
	}
	if w := walkDocket(mustBoardScan(t, root), docketBefore.Entries, nil); w.Picked() == nil || w.Picked().Entry.Key() != "moe/b" {
		t.Fatalf("the walk's pick moved: %+v", w.Picked())
	}

	// A legacy nested layout is malformed now: it falls back to recency
	// order and says so, naming the line, on every surface.
	legacy := "# Release\n> Ship it.\n\n- beta/c\n\n## Search\n- moe/a\n"
	gittest.WriteAndCommit(t, root, backlog.FileName, legacy, "a layout from before groups stopped nesting")
	snap = gatherBoard(t, root, dashFilter{})
	if snap.Backlog.Err == nil || len(backlogKeys(snap.Rows)) != 3 {
		t.Fatalf("malformed layout: %v %v", snap.Backlog.Err, backlogKeys(snap.Rows))
	}
	page, _ = conversationReadState(t.Context(), root, stateRequest{Limit: 100})
	if !slices.ContainsFunc(page.Warnings, func(w string) bool { return strings.Contains(w, "backlog layout unread") }) {
		t.Fatalf("read_state warnings %v", page.Warnings)
	}
	errb.Reset()
	out.Reset()
	if code := runBacklogList(nil, &out, &errb); code != 0 || !strings.Contains(errb.String(), "backlog line 6 (## Search): only # groups are allowed") || !strings.Contains(errb.String(), "moe backlog edit") {
		t.Fatalf("list with a malformed layout: %d %s", code, &errb)
	}
	// Layout-dependent writes refuse; single-run docket actions go on.
	if err := editServeBacklog(root, serve.BacklogOp{Action: "new-group", Name: "X", Layout: backlog.Read(root).Hash}); err == nil || !strings.Contains(err.Error(), "moe backlog edit") {
		t.Fatalf("new group over a malformed layout: %v", err)
	}
	d, _ := docket.Read(root)
	if err := editServeDocket(root, d.Hash, serve.DocketOp{Action: "add", Ref: "beta/c"}); err != nil {
		t.Fatalf("docket add with a malformed layout: %v", err)
	}
	// Nothing rewrote the legacy file.
	if got := readLayout(t, root); got != legacy {
		t.Fatalf("legacy layout rewritten: %q", got)
	}
}

// postBacklog posts one Board form through the real handler.
func postBacklog(t *testing.T, h http.Handler, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/backlog", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func onlyChanged(t *testing.T, root, rev string, want ...string) {
	t.Helper()
	got := strings.Fields(gittest.Output(t, root, "show", "--name-only", "--format=", rev))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s changed %v, want %v", rev, got, want)
	}
}

// Every Board layout gesture is one commit of backlog.md alone, checked
// against the revision the page rendered; a stale or refused post writes
// nothing and comes back with a notice.
func TestBoardLayoutGesturesWriteOneCommitEach(t *testing.T) {
	root := layoutBoard(t)
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	step := func(form url.Values, at, want string) {
		t.Helper()
		head := gittest.HeadSHA(t, root)
		form.Set("layout", backlog.Read(root).Hash)
		form.Set("ungrouped", backlog.Digest(gatherBoard(t, root, dashFilter{}).Backlog.View.Ungrouped()))
		rec := postBacklog(t, h, form)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != at {
			t.Fatalf("%v: %d %s", form, rec.Code, rec.Header().Get("Location"))
		}
		if got := readLayout(t, root); got != want {
			t.Fatalf("after %v:\n%s\nwant:\n%s", form, got, want)
		}
		if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
			t.Fatalf("%v made %s commits", form, n)
		}
		onlyChanged(t, root, "HEAD", backlog.FileName)
		if msg := lastCommitMessage(t, root); strings.Contains(msg, "MoE-") {
			t.Fatalf("layout commit carries trailers:\n%s", msg)
		}
	}
	renamed := strings.Replace(groupedLayout, "# Release\n> Ship it.", "# Release prep\n> Small fixes.", 1)
	step(url.Values{"action": {"new-group"}, "name": {"Soon"}, "note": {"<b>not markup</b>"}}, landing("Soon"),
		groupedLayout+"\n# Soon\n> <b>not markup</b>\n")
	step(url.Values{"action": {"new-group"}, "name": {"Web"}}, landing("Web"),
		groupedLayout+"\n# Soon\n> <b>not markup</b>\n\n# Web\n")
	step(url.Values{"action": {"edit-heading"}, "group": {"Release"}, "name": {"Release prep"}, "note": {"Small fixes."}}, landing("Release prep"),
		renamed+"\n# Soon\n> <b>not markup</b>\n\n# Web\n")
	step(url.Values{"action": {"move-run"}, "ref": {"beta/d"}, "dest": {"g=Web&b="}}, "/#blr-beta/d",
		renamed+"\n# Soon\n> <b>not markup</b>\n\n# Web\n- beta/d\n")
	step(url.Values{"action": {"move-heading"}, "group": {"Web"}, "before": {"Release prep"}}, landing("Web"),
		"# Web\n- beta/d\n\n"+renamed+"\n# Soon\n> <b>not markup</b>\n")
	// Removing a noted group needs its explicit form; its runs (none here)
	// join Ungrouped.
	head := gittest.HeadSHA(t, root)
	rec := postBacklog(t, h, url.Values{"action": {"remove-heading"}, "group": {"Soon"}, "layout": {backlog.Read(root).Hash}})
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "has+a+note") || gittest.HeadSHA(t, root) != head {
		t.Fatalf("removed a noted heading without its note: %s", loc)
	}
	step(url.Values{"action": {"remove-heading"}, "group": {"Soon"}, "drop_note": {"1"}}, "/#backlog",
		"# Web\n- beta/d\n\n"+renamed)
	// Every subgroup request an older page can still send is refused before
	// anything is written, never applied to the parent group.
	head = gittest.HeadSHA(t, root)
	before := readLayout(t, root)
	ungrouped := backlog.Digest(gatherBoard(t, root, dashFilter{}).Backlog.View.Ungrouped())
	for _, old := range []url.Values{
		{"action": {"new-subgroup"}, "group": {"Web"}, "name": {"Sub"}},
		{"action": {"edit-heading"}, "group": {"Release prep"}, "subgroup": {"Search"}, "name": {"Renamed"}},
		{"action": {"remove-heading"}, "group": {"Release prep"}, "subgroup": {"Search"}, "drop_note": {"1"}},
		{"action": {"move-heading"}, "group": {"Release prep"}, "subgroup": {"Search"}, "to_group": {"Later"}},
		{"action": {"move-heading"}, "group": {"Later"}, "to_group": {"Web"}},
		{"action": {"move-run"}, "ref": {"beta/d"}, "to_group": {"Later"}, "to_subgroup": {"Search"}},
		{"action": {"move-run"}, "ref": {"beta/d"}, "dest": {"g=Later&s=Search&b="}},
		{"action": {"docket-group"}, "group": {"Release prep"}, "subgroup": {"Search"}, "members": {"x"}},
	} {
		old.Set("layout", backlog.Read(root).Hash)
		old.Set("ungrouped", ungrouped)
		rec := postBacklog(t, h, old)
		loc := rec.Header().Get("Location")
		if rec.Code != http.StatusSeeOther || !strings.Contains(loc, "=nested") {
			t.Errorf("%v: %d %s", old, rec.Code, loc)
		}
	}
	if gittest.HeadSHA(t, root) != head || readLayout(t, root) != before {
		t.Fatal("a subgroup request wrote")
	}
	if body := getServeBody(t, h, "/?backlog=nested"); !strings.Contains(body, "Groups no longer nest") {
		t.Fatal("the nested notice does not render")
	}
	// The docketed moe/b keeps its hidden slot through the moves; a move
	// of it now is refused, since it is not in the Backlog.
	rec = postBacklog(t, h, url.Values{"action": {"move-run"}, "ref": {"moe/b"}, "to_group": {"Web"}, "layout": {backlog.Read(root).Hash},
		"ungrouped": {backlog.Digest(gatherBoard(t, root, dashFilter{}).Backlog.View.Ungrouped())}})
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "not+in+the+Backlog+now") {
		t.Fatalf("moved a docketed run: %s", loc)
	}
	// A stale revision writes nothing, and an edited heading's text comes
	// back with the notice.
	head = gittest.HeadSHA(t, root)
	rec = postBacklog(t, h, url.Values{"action": {"edit-heading"}, "group": {"Web"}, "name": {"Web 2"}, "note": {"typed"}, "layout": {"0000"}})
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "backlog=stale") || !strings.Contains(loc, "draft_note=typed") || !strings.Contains(loc, "edit_group=Web") {
		t.Fatalf("stale edit: %s", loc)
	}
	page, _, _ := strings.Cut(loc, "#")
	body := getServeBody(t, h, page)
	if !strings.Contains(body, "changed since this page loaded") || !strings.Contains(body, `value="typed"`) || !strings.Contains(body, `value="Web 2"`) {
		t.Fatalf("stale edit did not keep the draft (%s):\n%s", loc, sectionOf(body, `<section id="backlog"`))
	}
	if gittest.HeadSHA(t, root) != head || strings.Contains(readLayout(t, root), "Web 2") {
		t.Fatal("stale edit wrote")
	}
	// No revision is refused outright; a cross-origin post never reaches the writer.
	rec = postBacklog(t, h, url.Values{"action": {"new-group"}, "name": {"Nope"}})
	if !strings.Contains(rec.Header().Get("Location"), "no+layout+revision") {
		t.Fatalf("missing revision: %s", rec.Header().Get("Location"))
	}
	req := httptest.NewRequest(http.MethodPost, "/backlog", strings.NewReader(url.Values{"action": {"new-group"}, "name": {"Evil"}, "layout": {backlog.Read(root).Hash}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	cross := httptest.NewRecorder()
	h.ServeHTTP(cross, req)
	if cross.Code != http.StatusForbidden || strings.Contains(readLayout(t, root), "Evil") {
		t.Fatalf("cross-origin post: %d", cross.Code)
	}
	// A restarted server reads the same layout back.
	again, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	board := sectionOf(getServeBody(t, again.Handler(), "/"), `<section id="backlog"`)
	for _, want := range []string{`data-bl-group="Web"`, `<span class="bl-name">Release prep</span>`, `<p class="bl-note">Small fixes.</p>`, `data-bl-ref="beta/d"`} {
		if !strings.Contains(board, want) {
			t.Fatalf("restarted board lacks %q:\n%s", want, board)
		}
	}
}

// A drop between unlisted Ungrouped rows saves them first, in the order
// shown, checked against the order the page rendered.
func TestMoveBetweenUnlistedRowsMaterializesUngrouped(t *testing.T) {
	root := walkBoard(t)
	snap := gatherBoard(t, root, dashFilter{})
	shown := snap.Backlog.View.Unlisted
	if len(shown) != 4 {
		t.Fatalf("unlisted %v", shown)
	}
	op := serve.BacklogOp{Action: "move-run", Ref: shown[3], Before: shown[1], Layout: snap.Backlog.Hash, Ungrouped: "stale"}
	if err := editServeBacklog(root, op); err == nil {
		t.Fatal("moved against a stale Ungrouped order")
	}
	op.Ungrouped = backlog.Digest(snap.Backlog.View.Ungrouped())
	if err := editServeBacklog(root, op); err != nil {
		t.Fatal(err)
	}
	want := "- " + shown[0] + "\n- " + shown[3] + "\n- " + shown[1] + "\n- " + shown[2] + "\n"
	if got := readLayout(t, root); got != want {
		t.Fatalf("layout %q want %q", got, want)
	}
	if got := backlogKeys(gatherBoard(t, root, dashFilter{}).Rows); !slices.Equal(got, []string{shown[0], shown[3], shown[1], shown[2]}) {
		t.Fatalf("order after materializing: %v", got)
	}
}

// A heading's admission adds exactly the runs the page showed under it, in
// reading order, as one contiguous slice and one commit with a receipt per
// key, and refuses as a whole when membership changed in either direction.
func TestGroupAdmissionIsOneCheckedCommit(t *testing.T) {
	root := walkBoard(t)
	docketRuns(t, root, "beta/d")
	gittest.WriteAndCommit(t, root, backlog.FileName, "# Release\n> Ship it.\n- moe/b\n- beta/c\n- moe/a\n\n# Search\n- beta/e\n", "layout")
	members := func() (string, string, string) {
		snap := gatherBoard(t, root, dashFilter{})
		h, _ := snap.Backlog.View.Heading(backlog.Place{Group: "Release"})
		d, _ := docket.Read(root)
		return backlog.Digest(h.Runs), snap.Backlog.Hash, d.Hash
	}
	// moe/a is owned when the page renders: only moe/b and beta/c show.
	owner, err := runowner.Acquire(root, "moe", "a")
	if err != nil {
		t.Fatal(err)
	}
	digest, layoutHash, docketHash := members()
	op := serve.BacklogOp{Action: "docket-group", Group: "Release", Layout: layoutHash, Docket: docketHash, Members: digest, Before: "beta/d"}
	// Gaining a member between render and post refuses, hashes unchanged.
	_ = owner.Release()
	if err := editServeBacklog(root, op); err == nil || !strings.Contains(err.Error(), "changed since it was shown") {
		t.Fatalf("admitted a gained member: %v", err)
	}
	owner, _ = runowner.Acquire(root, "moe", "a")
	// Losing one refuses too: beta/c starts asking.
	if _, err := input.AskSpentReview(root, "beta", "c", "Which?", ""); err != nil {
		t.Fatal(err)
	}
	digest2, layout2, docket2 := members()
	if err := editServeBacklog(root, serve.BacklogOp{Action: "docket-group", Group: "Release", Layout: layout2, Docket: docket2, Members: digest}); err == nil {
		t.Fatal("admitted after losing a member")
	}
	headBefore := gittest.HeadSHA(t, root)
	for _, bad := range []serve.BacklogOp{
		{Action: "docket-group", Group: "Release", Layout: layout2, Docket: docket2},
		{Action: "docket-group", Group: "Release", Layout: layout2, Members: digest2},
		{Action: "docket-group", Group: "Release", Layout: "0000", Docket: docket2, Members: digest2},
		{Action: "docket-group", Group: "Release", Layout: layout2, Docket: "0000", Members: digest2},
		{Action: "docket-group", Group: "Release", Layout: layout2, Docket: docket2, Members: digest2, Before: "moe/nowhere"},
		{Action: "docket-group", Group: "Ungrouped", Layout: layout2, Docket: docket2, Members: digest2},
	} {
		if err := editServeBacklog(root, bad); err == nil {
			t.Errorf("admitted %+v", bad)
		}
	}
	if gittest.HeadSHA(t, root) != headBefore {
		t.Fatal("a refused admission committed")
	}
	// The current page admits moe/b alone (beta/c asks, moe/a is owned),
	// before beta/d.
	if err := editServeBacklog(root, serve.BacklogOp{Action: "docket-group", Group: "Release", Layout: layout2, Docket: docket2, Members: digest2, Before: "beta/d"}); err != nil {
		t.Fatal(err)
	}
	if d, _ := docket.Read(root); string(d.Body) != "- moe/b\n- beta/d\n" {
		t.Fatalf("docket %q", d.Body)
	}
	onlyChanged(t, root, "HEAD", docket.FileName)
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Added: moe/b")
	_ = owner.Release()
	// The group's one remaining visible run is admitted at the end; the
	// Search group's hidden slot is untouched.
	digest3, layout3, docket3 := members()
	snap := gatherBoard(t, root, dashFilter{})
	if rel, _ := snap.Backlog.View.Heading(backlog.Place{Group: "Release"}); !slices.Equal(rel.Runs, []string{"moe/a"}) || rel.Count != 1 {
		t.Fatalf("Release shows %v (%d)", rel.Runs, rel.Count)
	}
	if err := editServeBacklog(root, serve.BacklogOp{Action: "docket-group", Group: "Release", Layout: layout3, Docket: docket3, Members: digest3}); err != nil {
		t.Fatal(err)
	}
	if d, _ := docket.Read(root); string(d.Body) != "- moe/b\n- beta/d\n- moe/a\n" {
		t.Fatalf("docket %q", d.Body)
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Added: moe/a")
	// The layout keeps every slot; the docketed ones are hidden.
	if !strings.Contains(readLayout(t, root), "- moe/b\n") {
		t.Fatal("admission released a saved position")
	}
}

// Two runs admitted at once take one commit and two ordered receipts, on an
// empty docket; the CLI verb takes its snapshot at invocation.
func TestBacklogDocketVerbAdmitsAGroupInOrder(t *testing.T) {
	root := walkBoard(t)
	gittest.WriteAndCommit(t, root, backlog.FileName, "# Next\n- beta/c\n- moe/a\n", "layout")
	t.Chdir(root)
	head := gittest.HeadSHA(t, root)
	var out, errb bytes.Buffer
	if code := runBacklogDocket([]string{"Next"}, &out, &errb); code != 0 {
		t.Fatalf("backlog docket: %s", &errb)
	}
	if d, _ := docket.Read(root); string(d.Body) != "- beta/c\n- moe/a\n" {
		t.Fatalf("docket %q", d.Body)
	}
	if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
		t.Fatalf("%s commits", n)
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Added: beta/c", "MoE-Docket-Added: moe/a")
	errb.Reset()
	if code := runBacklogDocket([]string{"Next"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "no visible runs") {
		t.Fatalf("an empty heading admitted: %d %s", code, &errb)
	}
}

// A docket entry dropped into a Backlog position leaves the docket and
// takes the position in one commit with one removal receipt; a run that
// would not land in the Backlog is refused.
func TestDirectedReturnIsOneCommit(t *testing.T) {
	root := layoutBoard(t)
	snap := gatherBoard(t, root, dashFilter{})
	d, _ := docket.Read(root)
	op := serve.BacklogOp{Action: "return", Ref: "moe/b", ToGroup: "Later", Layout: snap.Backlog.Hash, Docket: d.Hash, Ungrouped: backlog.Digest(snap.Backlog.View.Ungrouped())}
	head := gittest.HeadSHA(t, root)
	// The Board's forms carry every revision; a hand-built post missing
	// one is refused at the web seam, though the CLI's defaults allow it.
	for _, drop := range []func(*serve.BacklogOp){
		func(o *serve.BacklogOp) { o.Layout = "" },
		func(o *serve.BacklogOp) { o.Docket = "" },
		func(o *serve.BacklogOp) { o.Ungrouped = "" },
	} {
		bad := op
		drop(&bad)
		if err := editServeBacklog(root, bad); err == nil || !strings.Contains(err.Error(), "carries no") {
			t.Fatalf("return without a revision %+v: %v", bad, err)
		}
	}
	moved := serve.BacklogOp{Action: "move-run", Ref: "beta/d", ToGroup: "Later", Layout: snap.Backlog.Hash}
	if err := editServeBacklog(root, moved); err == nil || !strings.Contains(err.Error(), "carries no Ungrouped order") {
		t.Fatalf("move without the Ungrouped order: %v", err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("a post missing a revision wrote")
	}
	if err := editServeBacklog(root, op); err != nil {
		t.Fatal(err)
	}
	if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
		t.Fatalf("%s commits", n)
	}
	onlyChanged(t, root, "HEAD", docket.FileName, backlog.FileName)
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: moe/b")
	if !strings.HasSuffix(readLayout(t, root), "# Later\n- moe/b\n") || strings.Count(readLayout(t, root), "moe/b") != 1 {
		t.Fatalf("layout:\n%s", readLayout(t, root))
	}
	// Returning to the slot it already has still takes one commit, with
	// the docket alone; the CLI verb does the same.
	docketRuns(t, root, "moe/b")
	t.Chdir(root)
	var out, errb bytes.Buffer
	if code := runDocketRm([]string{"moe/b", "--group", "Later"}, &out, &errb); code != 0 {
		t.Fatalf("docket rm --group: %s", &errb)
	}
	onlyChanged(t, root, "HEAD", docket.FileName)
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: moe/b")
	// A running run is refused: it would not land in the Backlog.
	docketRuns(t, root, "moe/b")
	h, err := runowner.Acquire(root, "moe", "b")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	head = gittest.HeadSHA(t, root)
	errb.Reset()
	if code := runDocketRm([]string{"moe/b", "--group", "Release", "--before", "beta/c"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "would not land in the Backlog") {
		t.Fatalf("returned an owned run: %d %s", code, &errb)
	}
	// The retired --subgroup flag is a usage error, with or without --group.
	for _, args := range [][]string{{"moe/b", "--subgroup", "Search"}, {"moe/b", "--group", "Release", "--subgroup", "Search"}} {
		if code := runDocketRm(args, &out, &errb); code != 2 {
			t.Fatalf("docket rm %v: %d", args, code)
		}
	}
	if code := runDocketRm([]string{"moe/b", "--before", "beta/c"}, &out, &errb); code != 2 {
		t.Fatalf("--before without --group: %d", code)
	}
	// Plain rm still works and keeps the saved position.
	if code := runDocketRm([]string{"moe/b"}, &out, &errb); code != 0 {
		t.Fatalf("plain rm: %s", &errb)
	}
	if gittest.Output(t, root, "rev-list", "--count", head+"..HEAD") != "1" || !strings.Contains(readLayout(t, root), "- moe/b\n") {
		t.Fatal("plain rm touched the layout")
	}
}

// Closing a run retires its saved position in the status commit, keeping
// its heading and note; a run off the docket is retired too.
func TestCloseRetiresTheBacklogPosition(t *testing.T) {
	root := seedCloseFixture(t, "tele", "last", "sdlc", run.StatusInProgress)
	gittest.WriteAndCommit(t, root, backlog.FileName, "# Group\n> Why these belong together.\n\n- tele/last\n", "layout")
	docketAround(t, root, "tele/last")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	head := gittest.HeadSHA(t, root)
	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/last"}, &out, &errb); code != 0 {
		t.Fatalf("close: %s", &errb)
	}
	if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
		t.Fatalf("%s commits", n)
	}
	onlyChanged(t, root, "HEAD", filepath.Join(run.Dir("tele", "last"), "run.json"), docket.FileName, backlog.FileName)
	if got := readLayout(t, root); got != "# Group\n> Why these belong together.\n" {
		t.Fatalf("layout after close %q", got)
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: tele/last")
	if st := gittest.Output(t, root, "status", "--porcelain"); st != "" {
		t.Fatalf("close left %q", st)
	}
}

// A malformed or locally edited layout never blocks a close and is never
// overwritten; the next layout write discards a residual terminal key and
// keeps an unknown one.
func TestCloseLeavesAnUnsettledLayoutAndTheNextWriteTidies(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string)
		want  string
	}{
		{"malformed", func(t *testing.T, root string) {
			gittest.WriteAndCommit(t, root, backlog.FileName, "- tele/gone\n### bad\n", "bad layout")
		}, "- tele/gone\n### bad\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := seedCloseFixture(t, "tele", "gone", "sdlc", run.StatusInProgress)
			tc.setup(t, root)
			t.Setenv("MOE_HOME", root)
			t.Setenv("NO_COLOR", "1")
			var out, errb bytes.Buffer
			if code := Run([]string{"sdlc", "close", "tele/gone"}, &out, &errb); code != 0 {
				t.Fatalf("close: %s", &errb)
			}
			if md, _ := run.Load(root, "tele", "gone"); md.Status != run.StatusClosed {
				t.Fatal("run not closed")
			}
			if got := readLayout(t, root); got != tc.want {
				t.Fatalf("layout %q", got)
			}
			if strings.Contains(gittest.Output(t, root, "show", "--name-only", "--format=", "HEAD"), backlog.FileName) {
				t.Fatal("close carried the layout")
			}
		})
	}
	// A locally edited layout is unsettled: the flip leaves it alone. (The
	// close verb refuses a dirty tree first; PR reconciliation does not.)
	{
		root := seedCloseFixture(t, "tele", "gone", "sdlc", run.StatusInProgress)
		gittest.WriteAndCommit(t, root, backlog.FileName, "- tele/gone\n", "layout")
		gittest.WriteFile(t, filepath.Join(root, backlog.FileName), "- tele/gone\n# Mine\n")
		md := mustLoad(t, root, "tele", "gone")
		err := repolock.With(root, repolock.Options{Purpose: "test"}, func() error {
			var tr trailers.Block
			paths, err := markTerminal(root, md, run.StatusClosed, &tr)
			if err != nil {
				return err
			}
			if slices.Contains(paths, backlog.FileName) {
				t.Errorf("flip wrote a locally edited layout: %v", paths)
			}
			return revertTerminal(root, md, run.StatusInProgress, paths)
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := readLayout(t, root); got != "- tele/gone\n# Mine\n" {
			t.Fatalf("locally edited layout became %q", got)
		}
	}
	// Residual cleanup: a terminal key goes, an unknown key stays.
	root := seedCloseFixture(t, "tele", "gone", "sdlc", run.StatusClosed)
	gittest.WriteAndCommit(t, root, backlog.FileName, "- tele/gone\n- tele/unknown\n", "stale layout")
	if err := editServeBacklog(root, serve.BacklogOp{Action: "new-group", Name: "G", Layout: backlog.Read(root).Hash}); err != nil {
		t.Fatal(err)
	}
	if got := readLayout(t, root); got != "- tele/unknown\n\n# G\n" {
		t.Fatalf("tidied layout %q", got)
	}
}

// A rejected close commit restores the layout with the docket, and an
// unknown outcome restores both from HEAD so they stay writable.
func TestRejectedAndUncertainClosesRestoreTheLayout(t *testing.T) {
	root := seedCloseFixture(t, "tele", "stay", "sdlc", run.StatusInProgress)
	gittest.WriteAndCommit(t, root, backlog.FileName, "- tele/stay\n", "layout")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\ngrep -q '^Close sdlc' \"$1\" && exit 1\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/stay"}, &out, &errb); code == 0 {
		t.Fatal("close passed a rejecting hook")
	}
	if got := readLayout(t, root); got != "- tele/stay\n" {
		t.Fatalf("layout after a rejected close %q", got)
	}
	if st := gittest.Output(t, root, "status", "--porcelain", "--", backlog.FileName); st != "" {
		t.Fatalf("layout unsettled: %s", st)
	}
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	moveHeadOnClose(t, root, "HEAD^{tree}")
	if code := Run([]string{"sdlc", "close", "tele/stay"}, &out, &errb); code == 0 {
		t.Fatal("close confirmed through a HEAD-moving hook")
	}
	if got := readLayout(t, root); got != "- tele/stay\n" {
		t.Fatalf("layout after an uncertain close %q", got)
	}
	if st := gittest.Output(t, root, "status", "--porcelain", "--", backlog.FileName); st != "" {
		t.Fatalf("layout unsettled after an uncertain close: %s", st)
	}
}

// `moe backlog edit` opens the unlisted rows and the saved layout; an
// untouched buffer commits nothing, a refused one keeps the edit.
func TestBacklogEditBuffer(t *testing.T) {
	root := walkBoard(t)
	gittest.WriteAndCommit(t, root, backlog.FileName, "# G\n- moe/a\n", "layout")
	t.Chdir(root)
	head := gittest.HeadSHA(t, root)
	t.Setenv("EDITOR", "true")
	var out, errb bytes.Buffer
	if code := runBacklogEdit(nil, &out, &errb); code != 0 || !strings.Contains(out.String(), "unchanged") || gittest.HeadSHA(t, root) != head {
		t.Fatalf("untouched edit: %d %s %s", code, &out, &errb)
	}
	rewriteEditor(t, "// a comment\n- beta/c\n# G\n> note\n- moe/a\n")
	out.Reset()
	if code := runBacklogEdit(nil, &out, &errb); code != 0 {
		t.Fatalf("edit: %s", &errb)
	}
	if got := readLayout(t, root); got != "- beta/c\n\n# G\n> note\n\n- moe/a\n" {
		t.Fatalf("layout %q", got)
	}
	for body, want := range map[string]string{
		"# G\n## S\n":          "backlog line 2 (## S): only # groups are allowed",
		"# G\n### T\n":         "backlog line 2 (### T): only # groups are allowed",
		"- moe/nothing-here\n": "names no run",
		"- moe/a\n- moe/a\n":   "duplicate of line 1",
	} {
		rewriteEditor(t, body)
		errb.Reset()
		if code := runBacklogEdit(nil, &out, &errb); code == 0 || !strings.Contains(errb.String(), want) || !strings.Contains(errb.String(), "your edit is kept at") {
			t.Errorf("edit %q: %d %s", body, code, &errb)
		}
	}
	// A malformed committed layout (here a legacy nested one) opens for
	// repair as it was committed, with no fallback rows prepended, so an
	// operator can turn ## headings into uniquely named # groups.
	legacy := "# G\n> kept note\n\n- moe/a\n\n## S\n> sub note\n\n- beta/c\n"
	gittest.WriteAndCommit(t, root, backlog.FileName, legacy, "legacy")
	opened := filepath.Join(t.TempDir(), "opened")
	peek := filepath.Join(t.TempDir(), "peek.sh")
	if err := os.WriteFile(peek, []byte("#!/bin/sh\ncp \"$1\" '"+opened+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", peek)
	errb.Reset()
	out.Reset()
	if code := runBacklogEdit(nil, &out, &errb); code != 0 || !strings.Contains(errb.String(), "opening it for repair") || !strings.Contains(out.String(), "unchanged") {
		t.Fatalf("open for repair: %d %s %s", code, &out, &errb)
	}
	got, err := os.ReadFile(opened)
	if err != nil {
		t.Fatal(err)
	}
	if body := string(got); !strings.HasSuffix(body, "\n"+legacy) || strings.Count(body, "- moe/a") != 1 || strings.Count(body, "- beta/c") != 1 || strings.Contains(body, "- beta/d") {
		t.Fatalf("repair buffer:\n%s", got)
	}
	if readLayout(t, root) != legacy {
		t.Fatal("opening for repair rewrote the layout")
	}
	rewriteEditor(t, "# G\n> kept note\n\n- moe/a\n\n# S\n> sub note\n\n- beta/c\n")
	errb.Reset()
	if code := runBacklogEdit(nil, &out, &errb); code != 0 || readLayout(t, root) != "# G\n> kept note\n\n- moe/a\n\n# S\n> sub note\n\n- beta/c\n" {
		t.Fatalf("repair: %d %s %q", code, &errb, readLayout(t, root))
	}
}

// Chat reaches the same writers, and a replayed action finds its receipt.
func TestBacklogOperationsInConversation(t *testing.T) {
	root := walkBoard(t)
	catalog := mustCommandCatalog(root)
	for _, want := range []string{"backlog_list", "backlog_edit", "backlog_docket"} {
		if !slices.Contains(catalog.Names(), want) {
			t.Fatalf("catalog lacks %s", want)
		}
	}
	v, _, err := readBacklogView(root)
	if err != nil {
		t.Fatal(err)
	}
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "edit"}
	action := conversation.Action{Kind: "backlog_edit", Target: "backlog", Arguments: contextRequest(t, backlogEditRequest{Markdown: "# Next\n- moe/a\n- beta/c\n", Expect: v.Hash})}
	res, err := testTool(catalog, "backlog_edit").Apply(t.Context(), action, origin)
	if err != nil || res.State != "recorded" {
		t.Fatalf("backlog_edit: %+v %v", res, err)
	}
	head := gittest.HeadSHA(t, root)
	if res, err := testTool(catalog, "backlog_edit").Apply(t.Context(), action, origin); err != nil || res.State != "recorded" || gittest.HeadSHA(t, root) != head {
		t.Fatalf("replay: %+v %v", res, err)
	}
	if got := gittest.Output(t, root, "show", "-s", "--format=%(trailers:key=MoE-Conversation-Action,valueonly)", "HEAD"); got != "t/edit" {
		t.Fatalf("origin %q", got)
	}
	// An older caller's subgroup field is refused before anything is written.
	head = gittest.HeadSHA(t, root)
	for kind, raw := range map[string]string{
		"backlog_docket": `{"group":"Next","subgroup":"Soon"}`,
		"docket_rm":      `{"project":"beta","run":"c","group":"Next","subgroup":"Soon"}`,
	} {
		old := conversation.Action{Kind: kind, Target: "x", Arguments: json.RawMessage(raw)}
		res, err := testTool(catalog, kind).Apply(t.Context(), old, &actionorigin.Origin{Conversation: "c", Turn: "t-old", Message: "m", Action: kind})
		if err != nil || res.State != "refused" || !strings.Contains(res.Detail, `unknown field "subgroup"`) {
			t.Fatalf("%s with a subgroup: %+v %v", kind, res, err)
		}
		if gittest.HeadSHA(t, root) != head {
			t.Fatalf("%s with a subgroup wrote", kind)
		}
	}
	origin = &actionorigin.Origin{Conversation: "c", Turn: "t2", Message: "m", Action: "dock"}
	action = conversation.Action{Kind: "backlog_docket", Target: "backlog-group/Next", Arguments: contextRequest(t, backlogDocketRequest{Group: "Next"})}
	if res, err := testTool(catalog, "backlog_docket").Apply(t.Context(), action, origin); err != nil || res.State != "recorded" {
		t.Fatalf("backlog_docket: %+v %v", res, err)
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Added: moe/a", "MoE-Docket-Added: beta/c")
	origin = &actionorigin.Origin{Conversation: "c", Turn: "t3", Message: "m", Action: "back"}
	action = conversation.Action{Kind: "docket_rm", Target: "beta/c", Arguments: contextRequest(t, docketRmRequest{Project: "beta", Run: "c", Group: backlog.Ungrouped})}
	if res, err := testTool(catalog, "docket_rm").Apply(t.Context(), action, origin); err != nil || res.State != "recorded" {
		t.Fatalf("docket_rm --group: %+v %v", res, err)
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: beta/c")
	if got := readLayout(t, root); got != "- beta/c\n\n# Next\n- moe/a\n" {
		t.Fatalf("layout %q", got)
	}
}

func getServeBody(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", path, rec.Code)
	}
	return rec.Body.String()
}

func sectionOf(body, start string) string {
	i := strings.Index(body, start)
	if i < 0 {
		return ""
	}
	j := strings.Index(body[i:], "</section>")
	return body[i : i+j]
}

// A cross-site POST changes nothing, and a layout commit the journal
// refuses leaves no partial effect: HEAD, index and checkout keep the
// saved layout, and the same gesture then succeeds.
func TestBacklogWriteRefusalsLeaveNoTrace(t *testing.T) {
	root := layoutBoard(t)
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	head := gittest.HeadSHA(t, root)
	form := url.Values{"action": {"new-group"}, "name": {"Soon"}, "layout": {backlog.Read(root).Hash}}
	req := httptest.NewRequest(http.MethodPost, "/backlog", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || gittest.HeadSHA(t, root) != head {
		t.Fatalf("cross-site post: %d, head moved %v", rec.Code, gittest.HeadSHA(t, root) != head)
	}

	hooks := t.TempDir()
	gittest.WriteFile(t, filepath.Join(hooks, "commit-msg"), "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(hooks, "commit-msg"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	rec = postBacklog(t, h, form)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "backlog=") {
		t.Fatalf("refused commit: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if gittest.HeadSHA(t, root) != head || readLayout(t, root) != groupedLayout {
		t.Fatalf("a refused commit left effects:\n%s", readLayout(t, root))
	}
	if st := gittest.Output(t, root, "status", "--porcelain"); st != "" {
		t.Fatalf("a refused commit left the tree dirty:\n%s", st)
	}
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	if rec := postBacklog(t, h, form); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != landing("Soon") {
		t.Fatalf("retry: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if readLayout(t, root) != groupedLayout+"\n# Soon\n" {
		t.Fatalf("retry layout:\n%s", readLayout(t, root))
	}
}

// Saving a heading's note checks only the Backlog revision: a Docket
// reorder made after the page rendered does not refuse it, and both edits
// survive. A Backlog change in between refuses it with the typed text
// carried back to the page.
func TestNoteSaveSurvivesADocketReorder(t *testing.T) {
	root := layoutBoard(t)
	docketRuns(t, root, "moe/b", "beta/d")
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	shown := backlog.Read(root).Hash
	t.Chdir(root)
	var out, errb bytes.Buffer
	if code := runDocketAdd([]string{"beta/d", "--before", "moe/b"}, &out, &errb); code != 0 {
		t.Fatalf("reorder: %s", &errb)
	}
	rec := postBacklog(t, h, url.Values{"action": {"edit-heading"}, "group": {"Release"}, "name": {"Release"}, "note": {"Only the note."}, "layout": {shown}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != landing("Release") {
		t.Fatalf("note save after a docket reorder: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if d, _ := docket.Read(root); string(d.Body) != "- beta/d\n- moe/b\n" {
		t.Fatalf("docket %q", d.Body)
	}
	if got := readLayout(t, root); got != strings.Replace(groupedLayout, "> Ship it.", "> Only the note.", 1) || strings.Count(got, ">") != 1 {
		t.Fatalf("layout:\n%s", got)
	}
	rec = postBacklog(t, h, url.Values{"action": {"edit-heading"}, "group": {"Release"}, "name": {"Release"}, "note": {"Typed again."}, "layout": {shown}})
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.Contains(loc, "backlog=stale") || !strings.Contains(loc, "draft_note=Typed+again.") {
		t.Fatalf("stale note save: %d %s", rec.Code, loc)
	}
}

// The layout joins rows by the full key: beta/a, captured after the
// layout was saved and sharing moe/a's slug, is unlisted and leads the
// Backlog, while moe/a keeps its saved heading.
func TestLayoutJoinsRowsByFullKey(t *testing.T) {
	root := walkBoard(t)
	gittest.WriteAndCommit(t, root, backlog.FileName, "# G\n- moe/a\n", "layout")
	if _, err := run.New(root, "beta", run.Options{ID: "a", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# later\n"}}); err != nil {
		t.Fatal(err)
	}
	snap := gatherBoard(t, root, dashFilter{})
	keys := backlogKeys(snap.Rows)
	if len(keys) != 5 || keys[0] != "beta/a" || keys[4] != "moe/a" {
		t.Fatalf("backlog %v", keys)
	}
	for _, r := range snap.Rows {
		if r.Run == "a" && (r.Group == "G") != (r.Project == "moe") {
			t.Fatalf("%s/%s under %q", r.Project, r.Run, r.Group)
		}
	}
	if g, _ := snap.Backlog.View.Heading(backlog.Place{Group: "G"}); g.Count != 1 {
		t.Fatalf("G counts %d", g.Count)
	}
}

// A run off the docket retires its saved position on close too, in the
// status commit, with no docket change or receipt.
func TestCloseOffTheDocketRetiresThePosition(t *testing.T) {
	root := seedCloseFixture(t, "tele", "solo", "sdlc", run.StatusInProgress)
	gittest.WriteAndCommit(t, root, backlog.FileName, "# Group\n> Kept.\n\n- tele/solo\n- tele/other\n", "layout")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/solo"}, &out, &errb); code != 0 {
		t.Fatalf("close: %s", &errb)
	}
	onlyChanged(t, root, "HEAD", filepath.Join(run.Dir("tele", "solo"), "run.json"), backlog.FileName)
	if msg := lastCommitMessage(t, root); strings.Contains(msg, "MoE-Docket") {
		t.Fatalf("close off the docket carries a docket receipt:\n%s", msg)
	}
	if got := readLayout(t, root); got != "# Group\n> Kept.\n\n- tele/other\n" {
		t.Fatalf("layout after close %q", got)
	}
}

// Every Backlog control renders at its default state, in the full page and
// the live refresh alike: live.js skips a region holding a field off its
// default, so a select with no option marked selected would keep the
// section from ever refreshing. The one select is the Move form's, one
// destination per list however many runs there are, and no group menu
// carries a Move form. Groups, menus and cards carry stable ids for
// live.js's reopened menus and docket.js's landing focus; each list's
// header is one fold button, visible without script, beside a separate
// grip and menu.
func TestBoardBacklogControlsRestAtTheirDefaults(t *testing.T) {
	root := layoutBoard(t)
	for i := range 6 {
		id := fmt.Sprintf("e%d", i)
		if _, err := run.New(root, "beta", run.Options{ID: id, Workflow: "sdlc", SeedDocs: map[string]string{"design": "# " + id + "\n"}}); err != nil {
			t.Fatal(err)
		}
	}
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	wantLabels := []string{"Ungrouped", "Release", "Search", "Later"}
	wantDests := []string{"b=&g=", "b=&g=Release", "b=&g=Search", "b=&g=Later"}
	for _, path := range []string{"/", "/?live=1"} {
		sec := sectionOf(getServeBody(t, h, path), `<section id="backlog"`)
		if sec == "" {
			t.Fatalf("%s: no Backlog section", path)
		}
		if n := strings.Count(sec, "<select"); n != 1 {
			t.Fatalf("%s: %d selects, want the Move form's alone:\n%s", path, n, sec)
		}
		labels, dests := pickerChoices(t, sec)
		if !slices.Equal(labels, wantLabels) || !slices.Equal(dests, wantDests) {
			t.Fatalf("%s: picker offers %q -> %q, want %q -> %q", path, labels, dests, wantLabels, wantDests)
		}
		for _, m := range regexp.MustCompile(`(?s)<details class="bl-menu".*?</details>`).FindAllString(sec, -1) {
			if strings.Contains(m, "<select") || strings.Contains(m, `value="move-heading"`) || strings.Contains(m, ">Move") || strings.Contains(m, "subgroup") {
				t.Fatalf("%s: a group menu carries a Move or subgroup form: %s", path, m)
			}
			for _, want := range []string{`<summary class="icon-btn" aria-label="Actions for group `, ">Edit group<", ">Remove group"} {
				if !strings.Contains(m, want) {
					t.Fatalf("%s: a group menu lacks %q: %s", path, want, m)
				}
			}
		}
		if !strings.Contains(sec, ">Remove group and note</button>") || strings.Contains(sec, "heading<") || strings.Contains(sec, "New subgroup") {
			t.Fatalf("%s: group wording:\n%s", path, sec)
		}
		ids := map[string]bool{}
		for _, m := range regexp.MustCompile(`<details[^>]*>`).FindAllString(sec, -1) {
			id := regexp.MustCompile(` id="([^"]+)"`).FindStringSubmatch(m)
			if id == nil || ids[id[1]] {
				t.Fatalf("%s: a menu without a unique id: %s", path, m)
			}
			ids[id[1]] = true
		}
		folds := regexp.MustCompile(`<button class="bl-fold"[^>]*>`).FindAllString(sec, -1)
		if len(folds) != 4 || strings.Contains(sec, `class="bl-tog"`) || strings.Contains(sec, "▾") {
			t.Fatalf("%s: %d fold buttons, want Ungrouped, Release, Search and Later and no triangles:\n%s", path, len(folds), sec)
		}
		for _, f := range folds {
			body := regexp.MustCompile(`aria-controls="([^"]+)"`).FindStringSubmatch(f)
			if body == nil || strings.Contains(f, "hidden") || !strings.Contains(f, `aria-expanded="true"`) || !strings.Contains(f, `type="button"`) {
				t.Fatalf("%s: a fold button hidden or controlling nothing: %s", path, f)
			}
			if !strings.Contains(sec, `<div class="bl-body" id="`+body[1]+`">`) {
				t.Fatalf("%s: %s controls no shown body", path, f)
			}
		}
		// The grip is the group's only drag source, beside the fold button.
		for _, g := range regexp.MustCompile(`<span class="bl-grip"[^>]*>[^<]*</span>`).FindAllString(sec, -1) {
			if !strings.Contains(g, `draggable="true"`) {
				t.Fatalf("%s: a grip that does not drag: %s", path, g)
			}
		}
		if strings.Contains(sec, `class="bl-head" draggable`) || strings.Contains(sec, "bl-drag") {
			t.Fatalf("%s: more than the grip drags", path)
		}
		// Every editable card offers ⋯, and the section one run menu.
		cards := regexp.MustCompile(`<li class="run-card bl-row"[^>]*>`).FindAllString(sec, -1)
		if len(cards) == 0 || strings.Count(sec, `data-run-menu aria-haspopup`) != len(cards) || strings.Count(sec, "data-run-menu-panel") != 1 {
			t.Fatalf("%s: %d cards, menus:\n%s", path, len(cards), sec)
		}
		if !strings.Contains(sec, `aria-label="Actions for beta/c">⋯</button>`) {
			t.Fatalf("%s: a run menu without its target's name:\n%s", path, sec)
		}
		// The empty-Ungrouped drop target waits, hidden, in the header.
		if !strings.Contains(sec, `<span class="bl-ung-drop" data-bl-drop hidden>Ungrouped</span>`) {
			t.Fatalf("%s: no header Ungrouped target:\n%s", path, sec)
		}
		for _, want := range []string{
			`id="` + strings.TrimPrefix(landing("Release"), "/#") + `"`,
			`id="` + strings.TrimPrefix(landing("Search"), "/#") + `"`,
			`id="blr-beta/c"`,
			`id="bl-ung"`,
		} {
			if !strings.Contains(sec, want) {
				t.Fatalf("%s: Backlog lacks %s:\n%s", path, want, sec)
			}
		}
	}

	// Each rendered choice, posted through the handler as the picker posts
	// it, appends the run to that list's end in one commit, and leaves the
	// docket alone.
	docketBefore, _ := docket.Read(root)
	unlisted := gatherBoard(t, root, dashFilter{}).Backlog.View.Unlisted
	pick := func(ref, label, wantLayout string) {
		t.Helper()
		sec := sectionOf(getServeBody(t, h, "/"), `<section id="backlog"`)
		form := regexp.MustCompile(`(?s)<form id="bl-pick".*?</form>`).FindString(sec)
		labels, dests := pickerChoices(t, form)
		i := slices.Index(labels, label)
		if i < 0 {
			t.Fatalf("no %q among %q", label, labels)
		}
		hidden := func(name string) string {
			m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(form)
			if m == nil {
				t.Fatalf("picker lacks %s: %s", name, form)
			}
			return html.UnescapeString(m[1])
		}
		head := gittest.HeadSHA(t, root)
		rec := postBacklog(t, h, url.Values{"action": {hidden("action")}, "ref": {ref}, "dest": {dests[i]}, "layout": {hidden("layout")}, "ungrouped": {hidden("ungrouped")}})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/#blr-"+ref {
			t.Fatalf("%s to %s: %d %s", ref, label, rec.Code, rec.Header().Get("Location"))
		}
		if got := readLayout(t, root); got != wantLayout {
			t.Fatalf("%s to %s:\n%s\nwant:\n%s", ref, label, got, wantLayout)
		}
		if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
			t.Fatalf("%s to %s made %s commits", ref, label, n)
		}
		onlyChanged(t, root, "HEAD", backlog.FileName)
	}
	pick("beta/e2", "Release", "# Release\n> Ship it.\n\n- beta/c\n- beta/e2\n\n# Search\n- moe/a\n- moe/b\n\n# Later\n")
	pick("beta/e4", "Search", "# Release\n> Ship it.\n\n- beta/c\n- beta/e2\n\n# Search\n- moe/a\n- moe/b\n- beta/e4\n\n# Later\n")
	pick("beta/c", "Later", "# Release\n> Ship it.\n\n- beta/e2\n\n# Search\n- moe/a\n- moe/b\n- beta/e4\n\n# Later\n- beta/c\n")
	pick("moe/a", "Ungrouped", "- moe/a\n\n# Release\n> Ship it.\n\n- beta/e2\n\n# Search\n- moe/b\n- beta/e4\n\n# Later\n- beta/c\n")
	// Ungrouping appended a saved root bullet after the unlisted runs,
	// which keep their recency order.
	var rest []string
	for _, k := range unlisted {
		if k != "beta/e2" && k != "beta/e4" {
			rest = append(rest, k)
		}
	}
	if got := gatherBoard(t, root, dashFilter{}).Backlog.View.Ungrouped(); !slices.Equal(got, append(rest, "moe/a")) {
		t.Fatalf("Ungrouped %v, want %v then moe/a", got, rest)
	}
	if d, _ := docket.Read(root); d.Hash != docketBefore.Hash {
		t.Fatalf("a picker move changed the docket: %q", d.Body)
	}

	// A flat Backlog offers Ungrouped alone and no fold.
	flat := walkBoard(t)
	fs, err := serve.New(serveOptions(flat, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	sec := sectionOf(getServeBody(t, fs.Handler(), "/"), `<section id="backlog"`)
	if labels, dests := pickerChoices(t, sec); !slices.Equal(labels, []string{"Ungrouped"}) || !slices.Equal(dests, []string{"b=&g="}) {
		t.Fatalf("flat picker %q %q", labels, dests)
	}
	if strings.Contains(sec, "bl-fold") || strings.Contains(sec, "bl-body") || strings.Contains(sec, "bl-ung-drop") {
		t.Fatalf("a flat Backlog folds:\n%s", sec)
	}

	// A grouped Backlog with nothing in Ungrouped hides it (no list, no
	// tab stop) but still offers it in the picker and as the drag target.
	empty := walkBoard(t)
	gittest.WriteAndCommit(t, empty, backlog.FileName, "# G\n- moe/a\n- moe/b\n- beta/c\n- beta/d\n\n# Empty\n", "layout")
	es, err := serve.New(serveOptions(empty, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	sec = sectionOf(getServeBody(t, es.Handler(), "/"), `<section id="backlog"`)
	if labels, _ := pickerChoices(t, sec); !slices.Equal(labels, []string{"Ungrouped", "G", "Empty"}) {
		t.Fatalf("picker with an empty Ungrouped %q", labels)
	}
	if strings.Contains(sec, `id="bl-ung"`) || strings.Count(sec, `class="bl-fold"`) != 2 || !strings.Contains(sec, `data-bl-drop hidden>Ungrouped<`) {
		t.Fatalf("an empty Ungrouped shows:\n%s", sec)
	}
	// An empty named group stays, editable, with a zero count.
	if !strings.Contains(sec, `<span class="bl-name">Empty</span><span class="n">0</span>`) || !strings.Contains(sec, `aria-label="Actions for group Empty"`) {
		t.Fatalf("an empty named group hides:\n%s", sec)
	}
}

// pickerChoices are the run picker's option labels and dest values, in
// order, from rendered HTML; the first must be the only one marked
// selected.
func pickerChoices(t *testing.T, sec string) (labels, dests []string) {
	t.Helper()
	sel := regexp.MustCompile(`(?s)<form id="bl-pick".*?<select name="dest">(.*?)</select>`).FindStringSubmatch(sec)
	if sel == nil {
		t.Fatalf("no run picker:\n%s", sec)
	}
	opts := regexp.MustCompile(`<option value="([^"]*)"( selected)?>([^<]*)</option>`).FindAllStringSubmatch(sel[1], -1)
	if len(opts) == 0 || strings.Count(sel[1], "<option") != len(opts) {
		t.Fatalf("picker options unparsed: %s", sel[1])
	}
	for i, o := range opts {
		if (o[2] != "") != (i == 0) {
			t.Fatalf("picker does not mark exactly its first option selected: %s", sel[1])
		}
		labels = append(labels, html.UnescapeString(o[3]))
		dests = append(dests, html.UnescapeString(o[1]))
	}
	return labels, dests
}
