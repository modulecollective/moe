package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
)

func assertDocketTrailers(t *testing.T, root, rev string, want ...string) {
	t.Helper()
	lines := strings.Split(gittest.Output(t, root, "show", "-s", "--format=%(trailers:only)", rev), "\n")
	got := slices.DeleteFunc(lines, func(line string) bool { return !strings.HasPrefix(line, "MoE-Docket-") })
	if !slices.Equal(got, want) {
		t.Fatalf("%s docket trailers = %q, want %q", rev, got, want)
	}
	t.Logf("%s docket trailers = %q", rev, got)
}

// The docket accepts only what the machine can ride, and every refusal
// names the entry and why.
func TestDocketAddRefusals(t *testing.T) {
	root := spawnFixture(t)
	groomFixture(t, root, "work")
	if _, err := run.New(root, "moe", parkedRunOptions("spark", "# Spark\n")); err != nil {
		t.Fatal(err)
	}
	seedIdea(t, root, "moe", "old-idea")
	seedIdea(t, root, "moe", "done-idea")
	setRunStatus(t, root, "moe", "done-idea", run.StatusClosed)
	seedIntentRun(t, root, "moe", "bet", run.StatusInProgress, "# Bet\n")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "intent")
	t.Chdir(root)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"moe/nope"}, "moe/nope: names no run"},
		{[]string{"moe/old-idea"}, "moe/old-idea: is a run of the idea workflow, which the machine does not ride"},
		{[]string{"moe/done-idea"}, "moe/done-idea: is a run of the idea workflow, which the machine does not ride"},
		{[]string{"moe/bet"}, "moe/bet: is a run of the intent workflow, which the machine does not ride"},
		{[]string{"--to", "design", "moe/work"}, "flag provided but not defined: -to"},
		{[]string{"--blocks", "moe/work"}, "flag provided but not defined: -blocks"},
		{[]string{"_cabinet/anything"}, "docket add:"},
		{[]string{"nosuch/work"}, "nosuch"},
	} {
		var stderr bytes.Buffer
		if code := runDocketAdd(tc.args, &bytes.Buffer{}, &stderr); code == 0 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("add %v: exit %d, stderr %q, want %q", tc.args, code, stderr.String(), tc.want)
		}
	}
	if doc, _ := docket.Read(root); len(doc.Entries) != 0 {
		t.Fatalf("a refused add wrote: %q", doc.Body)
	}

	var stdout bytes.Buffer
	for _, tc := range []struct {
		args     []string
		trailers []string
	}{
		{[]string{"moe/work"}, []string{"MoE-Docket-Added: moe/work"}},
		{[]string{"moe/spark"}, []string{"MoE-Docket-Added: moe/spark"}},
		{[]string{"--before", "moe/work", "moe/spark"}, nil},
	} {
		stdout.Reset()
		if code := runDocketAdd(tc.args, &stdout, os.Stderr); code != 0 {
			t.Fatalf("add %v: exit %d", tc.args, code)
		}
		assertDocketTrailers(t, root, "HEAD", tc.trailers...)
	}
	if doc, _ := docket.Read(root); string(doc.Body) != "- moe/spark\n- moe/work\n" {
		t.Fatalf("docket = %q", doc.Body)
	}
	if stdout.String() != "docket: moe/spark at 1 of 2\n" {
		t.Fatalf("add output %q", stdout.String())
	}
	if code := runDocketRm([]string{"moe/spark"}, &bytes.Buffer{}, os.Stderr); code != 0 {
		t.Fatal("rm")
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: moe/spark")
	var stderr bytes.Buffer
	if code := runDocketRm([]string{"moe/spark"}, &bytes.Buffer{}, &stderr); code == 0 || !strings.Contains(stderr.String(), "not on the docket") {
		t.Fatalf("rm of an absent entry: %d %q", code, stderr.String())
	}
	stdout.Reset()
	if code := runDocketList(nil, &stdout, os.Stderr); code != 0 || !strings.Contains(stdout.String(), "DOCKET (1)\n  1  moe/work\t") {
		t.Fatalf("list:\n%s", stdout.String())
	}
}

// The conversation agent can list, add and remove docket entries; editing
// the whole file and riding are the operator's and the clock's.
func TestConversationCatalogCarriesTheDocketVerbs(t *testing.T) {
	names := mustCommandCatalog(spawnFixture(t)).Names()
	for _, want := range []string{"docket_list", "docket_add", "docket_rm"} {
		if !slices.Contains(names, want) {
			t.Errorf("catalog lacks %s: %v", want, names)
		}
	}
	for _, name := range names {
		if name == "docket_edit" || name == "docket_ride" || strings.HasPrefix(name, "pulse") || strings.Contains(name, "tag") || strings.Contains(name, "mode") {
			t.Errorf("catalog carries %s", name)
		}
	}
}

func TestDocketMembershipViaWebAndChat(t *testing.T) {
	root := walkBoard(t)
	const ref = "moe/a"
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	post := func(verb string) {
		t.Helper()
		doc, err := docket.Read(root)
		if err != nil {
			t.Fatal(err)
		}
		form := url.Values{"action": {verb}, "ref": {ref}, "hash": {doc.Hash}}
		req := httptest.NewRequest(http.MethodPost, "/docket", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("POST /docket %s: %d %s", verb, rec.Code, rec.Body.String())
		}
	}
	post("add")
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Added: "+ref)
	post("rm")
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: "+ref)

	catalog := mustCommandCatalog(root)
	for _, tc := range []struct{ verb, trailer string }{{"add", "MoE-Docket-Added"}, {"rm", "MoE-Docket-Removed"}} {
		kind := "docket_" + tc.verb
		action := conversation.Action{Kind: kind, Target: ref, Arguments: contextRequest(t, docketEntryRequest{Project: "moe", Run: "a"})}
		origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: tc.verb}
		result, err := testTool(catalog, kind).Apply(t.Context(), action, origin)
		if err != nil || result.State != "recorded" {
			t.Fatalf("%s: %+v %v", kind, result, err)
		}
		assertDocketTrailers(t, root, "HEAD", tc.trailer+": "+ref)
		if got := gittest.Output(t, root, "show", "-s", "--format=%(trailers:key=MoE-Conversation-Action,valueonly)", "HEAD"); got != "t/"+tc.verb {
			t.Fatalf("%s conversation origin = %q", kind, got)
		}
	}
}

// A web post changes the real docket.md in one commit; a stale hash or an
// entry that is not on the docket writes nothing.
func TestEditServeDocketWritesTheFile(t *testing.T) {
	root := walkBoard(t)
	docketRuns(t, root, "moe/a", "moe/b")
	v, err := readServeDocket(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := editServeDocket(root, v.Hash, serve.DocketOp{Action: "move", Ref: "moe/a"}); err != nil {
		t.Fatal(err)
	}
	doc, _ := docket.Read(root)
	if string(doc.Body) != "- moe/b\n- moe/a\n" {
		t.Fatalf("after move to the end: %q", doc.Body)
	}
	if subj := gittest.Output(t, root, "log", "-1", "--format=%s"); subj != "Docket: move moe/a" {
		t.Fatalf("subject %q", subj)
	}
	assertDocketTrailers(t, root, "HEAD")
	head := gittest.HeadSHA(t, root)
	// Up and Down left with their buttons: move is the one reorder. Set
	// left with the modifiers.
	for _, action := range []string{"up", "down", "set", "bogus"} {
		if err := editServeDocket(root, doc.Hash, serve.DocketOp{Action: action, Ref: "moe/a"}); err == nil || !refusal.Is(err) || !strings.Contains(err.Error(), "unknown action") {
			t.Fatalf("%s: %v", action, err)
		}
	}
	if err := editServeDocket(root, v.Hash, serve.DocketOp{Action: "rm", Ref: "moe/a"}); !errors.Is(err, docket.ErrStale) {
		t.Fatalf("stale hash: %v", err)
	}
	if err := editServeDocket(root, doc.Hash, serve.DocketOp{Action: "move", Ref: "beta/c"}); err == nil || !refusal.Is(err) || !strings.Contains(err.Error(), "beta/c is not on the docket") {
		t.Fatalf("move of an absent entry: %v", err)
	}
	if err := editServeDocket(root, doc.Hash, serve.DocketOp{Action: "add", Ref: "beta/nope"}); err == nil || !strings.Contains(err.Error(), "names no run") {
		t.Fatalf("add of nothing: %v", err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("a refused post committed")
	}
	// A row dragged onto the Board's docket is added where it was dropped.
	if err := editServeDocket(root, doc.Hash, serve.DocketOp{Action: "add", Ref: "beta/c", Before: "moe/a"}); err != nil {
		t.Fatal(err)
	}
	if doc, _ := docket.Read(root); string(doc.Body) != "- moe/b\n- beta/c\n- moe/a\n" {
		t.Fatalf("after add: %q", doc.Body)
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Added: beta/c")
	doc, _ = docket.Read(root)
	if err := editServeDocket(root, doc.Hash, serve.DocketOp{Action: "rm", Ref: "beta/c"}); err != nil {
		t.Fatal(err)
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: beta/c")
}

// `moe docket edit` opens the docket with every run not on it as
// commented-out lines, grouped (an open idea is not offered); uncommenting one docket it,
// commenting an entry out takes it off, and the result is one write.
func TestDocketEditOffersWhatIsNotOnTheDocket(t *testing.T) {
	root := walkBoard(t)
	if _, err := run.New(root, "beta", parkedRunOptions("spark", "# Spark\n")); err != nil {
		t.Fatal(err)
	}
	seedIdea(t, root, "beta", "open-idea")
	seedIdea(t, root, "beta", "old")
	setRunStatus(t, root, "beta", "old", run.StatusClosed)
	setRunStatus(t, root, "beta", "d", run.StatusPushed)
	seedIntentRun(t, root, "moe", "bet", run.StatusInProgress, "# Bet\n")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "intent")
	docketRuns(t, root, "moe/a", "moe/b")
	doc, _ := docket.Read(root)
	buf := docketEditBuffer(root, doc)
	want := docketEditStub + "\n- moe/a\n- moe/b\n" +
		"\n// --- runs in progress, not on the docket ---\n// - beta/c\n// - beta/spark\n" +
		"\n// --- pushed runs, not on the docket ---\n// - beta/d\n"
	if buf != want {
		t.Fatalf("edit buffer:\n%s\nwant:\n%s", buf, want)
	}

	edited := strings.NewReplacer("- moe/a\n", "// - moe/a\n", "// - beta/spark\n", "- beta/spark\n", "// - beta/c\n", "- beta/c\n").Replace(buf)
	seen := fakeChoreEditor(t, edited)
	t.Chdir(root)
	head := gittest.HeadSHA(t, root)
	var stdout, stderr bytes.Buffer
	if code := runDocketEdit(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("edit exit %d: %s", code, &stderr)
	}
	if got, _ := os.ReadFile(seen); string(got) != buf {
		t.Fatalf("the editor was handed:\n%s", got)
	}
	after, _ := docket.Read(root)
	if string(after.Body) != "- moe/b\n- beta/c\n- beta/spark\n" {
		t.Fatalf("after edit: %q", after.Body)
	}
	if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
		t.Fatalf("edit made %s commits", n)
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Added: beta/c", "MoE-Docket-Added: beta/spark", "MoE-Docket-Removed: moe/a")

	// A refused line writes nothing and keeps the edit.
	fakeChoreEditor(t, "- moe/b\n- moe/bet\n")
	stderr.Reset()
	if code := runDocketEdit(nil, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "(moe/bet): is a run of the intent workflow") || !strings.Contains(stderr.String(), "your edit is kept at") {
		t.Fatalf("refused edit: %d %s", code, &stderr)
	}
	for body, want := range map[string]string{
		"- moe/b\n- _cabinet/old\n":      "docket line 2 (- _cabinet/old)",
		"- moe/b to:design\n":            `docket line 1 (- moe/b to:design): unexpected "to:design" after the reference`,
		"moe/b\n":                        "docket line 1 (moe/b): is a bare reference; write it as a bullet",
		"- moe/b\n# Release prep\n":      "docket line 2 (# Release prep): the docket is a flat list",
		"- moe/b\n> a note\n":            "docket line 2 (> a note): the docket is a flat list",
		"- moe/b\n- moe/b\n":             "docket line 2 (moe/b): duplicate of line 1",
		"- moe/b soon\n":                 `unexpected "soon"`,
		"- moe/b\n- beta/nothing-here\n": "docket line 2 (beta/nothing-here): names no run",
	} {
		fakeChoreEditor(t, body)
		stderr.Reset()
		if code := runDocketEdit(nil, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), want) {
			t.Errorf("edit %q: %d %s, want %q", body, code, &stderr, want)
		}
	}
	if d, _ := docket.Read(root); string(d.Body) != string(after.Body) {
		t.Fatalf("a refused edit wrote: %q", d.Body)
	}
}
