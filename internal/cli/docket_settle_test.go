package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
)

// docketAround puts key between two neighbours, so a test can see the
// rest of the docket keep its order.
func docketAround(t *testing.T, root, key string) {
	t.Helper()
	docketRuns(t, root, "tele/before", key, "tele/after")
}

// assertSettledIn checks that commit changed run.json and docket.txt
// together, carries wantTrailers, and left the docket reading want.
func assertSettledIn(t *testing.T, root, commit, runJSON, want string, wantTrailers ...string) {
	t.Helper()
	files := strings.Fields(gittest.Output(t, root, "show", "--name-only", "--format=", commit))
	if !slices.Contains(files, runJSON) || !slices.Contains(files, docket.FileName) {
		t.Fatalf("commit %s changes %v, want %s and %s together", commit, files, runJSON, docket.FileName)
	}
	body := gittest.Output(t, root, "log", "-1", "--format=%B", commit) + "\n"
	for _, tr := range wantTrailers {
		if !strings.Contains(body, tr+"\n") {
			t.Errorf("commit lacks %q:\n%s", tr, body)
		}
	}
	if got := gittest.Output(t, root, "show", "HEAD:"+docket.FileName); got != strings.TrimSuffix(want, "\n") {
		t.Errorf("docket at HEAD = %q, want %q", got, want)
	}
	if d, err := docket.Read(root); err != nil || string(d.Body) != want {
		t.Errorf("docket on disk = %q (%v), want %q", d.Body, err, want)
	}
}

// docketCommitFor is the newest commit that touched path.
func docketCommitFor(t *testing.T, root, path string) string {
	t.Helper()
	return gittest.Output(t, root, "log", "-1", "--format=%H", "--", path)
}

// A docketed workflow close takes the entry with it, in the close commit.
func TestCloseDropsDocketEntryInTheCloseCommit(t *testing.T) {
	root := seedCloseFixture(t, "tele", "drop-me", "sdlc", run.StatusInProgress)
	docketAround(t, root, "tele/drop-me")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	head := gittest.HeadSHA(t, root)

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/drop-me"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
		t.Fatalf("close made %s commits, want 1", n)
	}
	runJSON := filepath.Join(run.Dir("tele", "drop-me"), "run.json")
	assertSettledIn(t, root, "HEAD", runJSON, "tele/before\ntele/after\n",
		"MoE-Run: drop-me", "MoE-Docket-Removed: tele/drop-me")
	if strings.Contains(gittest.Output(t, root, "log", "-1", "--format=%B"), "MoE-Docket-Added") {
		t.Fatal("a close added a docket entry")
	}
}

// An undocketed close touches no docket and stamps no docket trailer.
func TestCloseOffTheDocketLeavesItAlone(t *testing.T) {
	root := seedCloseFixture(t, "tele", "free", "sdlc", run.StatusInProgress)
	docketRuns(t, root, "tele/other")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	before := docketCommitFor(t, root, docket.FileName)

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/free"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if after := docketCommitFor(t, root, docket.FileName); after != before {
		t.Fatalf("an undocketed close rewrote the docket in %s", after)
	}
	if body := lastCommitMessage(t, root); strings.Contains(body, "MoE-Docket") {
		t.Fatalf("an undocketed close stamped a docket trailer:\n%s", body)
	}
	if files := gittest.Output(t, root, "show", "--name-only", "--format=", "HEAD"); strings.Contains(files, docket.FileName) {
		t.Fatalf("close commit carries the docket: %s", files)
	}
}

// A rejected close commit restores the docket with the run, on disk and in
// the index.
func TestRejectedCloseCommitKeepsTheDocketEntry(t *testing.T) {
	root := seedCloseFixture(t, "tele", "stay", "sdlc", run.StatusInProgress)
	docketAround(t, root, "tele/stay")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"),
		[]byte("#!/bin/sh\ngrep -q '^Close sdlc' \"$1\" && exit 1\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	head := gittest.HeadSHA(t, root)

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/stay"}, &out, &errb); code == 0 {
		t.Fatalf("close succeeded through a rejecting hook: %s", out.String())
	}
	if got := gittest.HeadSHA(t, root); got != head {
		t.Fatalf("HEAD moved to %s", got)
	}
	if md, err := run.Load(root, "tele", "stay"); err != nil || md.Status != run.StatusInProgress {
		t.Fatalf("run after a rejected close: %+v %v", md, err)
	}
	if d, err := docket.Read(root); err != nil || string(d.Body) != "tele/before\ntele/stay\ntele/after\n" {
		t.Fatalf("docket on disk after a rejected close = %q (%v)", d.Body, err)
	}
	if st := gittest.Output(t, root, "status", "--porcelain", "--", docket.FileName, run.Dir("tele", "stay")); st != "" {
		t.Fatalf("a rejected close left the tree dirty:\n%s", st)
	}
}

// The merge route records the merge and drops the entry in one commit.
func TestMergeRecordDropsDocketEntry(t *testing.T) {
	f := newPushFixture(t)
	key := f.projectID + "/" + f.runID
	docketAround(t, f.root, key)

	if stdout, stderr, code := f.runInRoot("sdlc", "push", key); code != 0 {
		t.Fatalf("push exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	record := gittest.Output(t, f.root, "log", "-1", "--format=%H", "--grep=^Push "+key+" — merged$")
	if record == "" {
		t.Fatal("no merge record commit")
	}
	assertSettledIn(t, f.root, record, filepath.Join(run.Dir(f.projectID, f.runID), "run.json"),
		"tele/before\ntele/after\n", "MoE-Merged: "+f.tipSHA, "MoE-Docket-Removed: "+key)
}

// A record commit that fails after the ff-push carries the docket drop in
// its pending record, and the resume commits it.
func TestPendingMergeRecordCarriesDocketDrop(t *testing.T) {
	f := newPushFixture(t)
	key := f.projectID + "/" + f.runID
	docketAround(t, f.root, key)
	lift := failMergeRecordCommits(t, f.root)

	if _, stderr, code := f.runInRoot("sdlc", "push", key); code == 0 {
		t.Fatalf("expected the record commit to fail; stderr=%s", stderr)
	}
	p := readPendingRecord(t, f)
	if !slices.Contains(p.Paths, docket.FileName) || !strings.Contains(p.Msg, "MoE-Docket-Removed: "+key+"\n") {
		t.Fatalf("pending record lacks the docket drop: paths=%v\n%s", p.Paths, p.Msg)
	}
	lift()

	if stdout, stderr, code := f.runInRoot("sdlc", "push", key); code != 0 {
		t.Fatalf("resume exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	record := gittest.Output(t, f.root, "log", "-1", "--format=%H", "--grep=^Push "+key+" — merged$")
	assertSettledIn(t, f.root, record, filepath.Join(run.Dir(f.projectID, f.runID), "run.json"),
		"tele/before\ntele/after\n", "MoE-Docket-Removed: "+key)
}

// Reconciling a docketed pushed run drops its entry in the sync commit,
// whether its PR merged or closed.
func TestReconcileDropsDocketEntry(t *testing.T) {
	for state, payload := range map[string]string{
		run.StatusMerged: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`,
		run.StatusClosed: `{"state":"CLOSED","mergeCommit":null}`,
	} {
		t.Run(state, func(t *testing.T) {
			f := newReconcileFixture(t, run.StatusPushed)
			key := f.projectID + "/" + f.runID
			docketAround(t, f.root, key)
			fakeGh(t, map[string]string{f.prURL: payload})
			var stdout, stderr bytes.Buffer
			if _, err := reconcilePushedRuns(f.root, "", reconcileVia{}, &stdout, &stderr); err != nil {
				t.Fatalf("reconcile: %v\n%s", err, &stderr)
			}
			if md := f.reload(); md.Status != state {
				t.Fatalf("status %s, want %s: %s", md.Status, state, &stderr)
			}
			if !strings.HasPrefix(lastCommitMessage(t, f.root), "Sync "+key+" — "+state+"\n") {
				t.Fatalf("HEAD is not the sync commit:\n%s", lastCommitMessage(t, f.root))
			}
			assertSettledIn(t, f.root, "HEAD", filepath.Join(run.Dir(f.projectID, f.runID), "run.json"),
				"tele/before\ntele/after\n", "MoE-Docket-Removed: "+key)
		})
	}
}

// A close posted through the web takes the entry off the Docket section.
func TestServeCloseDropsDocketEntry(t *testing.T) {
	root := seedCloseFixture(t, "tele", "web-close", "sdlc", run.StatusInProgress)
	docketAround(t, root, "tele/web-close")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	srv, err := serve.New(serveOptions(root, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/run/tele/web-close/close", strings.NewReader("")))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("close: %d %s", rr.Code, rr.Body.String())
	}
	assertSettledIn(t, root, "HEAD", filepath.Join(run.Dir("tele", "web-close"), "run.json"),
		"tele/before\ntele/after\n", "MoE-Docket-Removed: tele/web-close")

	board := httptest.NewRecorder()
	srv.Handler().ServeHTTP(board, httptest.NewRequest(http.MethodGet, "/", nil))
	section := board.Body.String()
	_, section, _ = strings.Cut(section, `<section id="docket"`)
	section, _, _ = strings.Cut(section, "</section>")
	if strings.Contains(section, "tele/web-close") {
		t.Fatalf("the Docket section still lists the closed run:\n%s", section)
	}
	if !strings.Contains(section, "tele/before") {
		t.Fatalf("the Docket section is not the one rendered:\n%s", board.Body.String())
	}
}

// A hand promote of a docketed idea leaves the new run in the idea's place,
// in the promote mark commit; an undocketed idea's promote leaves the docket
// alone.
func TestHandPromoteHandsTheDocketEntryOn(t *testing.T) {
	root := seedCloseFixture(t, "tele", "unused", "sdlc", run.StatusInProgress)
	seedIdea(t, root, "tele", "spark")
	seedIdea(t, root, "tele", "loose")
	docketAround(t, root, "tele/spark")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	t.Chdir(root)

	if code := runNew("sdlc", []string{"--from-idea", "tele/spark", "--park"}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("promote spark: %d", code)
	}
	mark := gittest.Output(t, root, "log", "-1", "--format=%H", "--grep=^Promote idea tele/spark")
	dest := strings.TrimPrefix(gittest.Output(t, root, "log", "-1", "--format=%(trailers:key=MoE-Promoted-To,valueonly)", mark), "tele/")
	if dest == "" {
		t.Fatal("no promote mark commit")
	}
	assertSettledIn(t, root, mark, filepath.Join(run.Dir("tele", "spark"), "run.json"),
		"tele/before\ntele/"+dest+"\ntele/after\n",
		"MoE-Docket-Added: tele/"+dest, "MoE-Docket-Removed: tele/spark")

	before := docketCommitFor(t, root, docket.FileName)
	if code := runNew("sdlc", []string{"--from-idea", "tele/loose", "--park"}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("promote loose: %d", code)
	}
	if after := docketCommitFor(t, root, docket.FileName); after != before {
		t.Fatalf("an undocketed promote rewrote the docket in %s", after)
	}
	if body := gittest.Output(t, root, "log", "-1", "--format=%B", "--grep=^Promote idea tele/loose"); strings.Contains(body, "MoE-Docket") {
		t.Fatalf("an undocketed promote stamped a docket trailer:\n%s", body)
	}
}
