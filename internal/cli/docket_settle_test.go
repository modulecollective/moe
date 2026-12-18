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

	"github.com/modulecollective/moe/internal/backlog"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// docketAround puts key between two neighbours, so a test can see the
// rest of the docket keep its order.
func docketAround(t *testing.T, root, key string) {
	t.Helper()
	docketRuns(t, root, "tele/before", key, "tele/after")
}

// layoutAround files key last under a noted heading, beside a neighbour
// that must survive the key's retirement.
func layoutAround(t *testing.T, root, key string) {
	t.Helper()
	gittest.WriteAndCommit(t, root, backlog.FileName, "# Next\n> Keep this note.\n\n- tele/side\n- "+key+"\n", "layout")
}

// layoutRetiredAt checks that commit edited backlog.md and that the
// layout at HEAD and on disk kept the heading, its note and the neighbour
// but not key.
func layoutRetiredAt(t *testing.T, root, commit string) {
	t.Helper()
	files := strings.Fields(gittest.Output(t, root, "show", "--name-only", "--format=", commit))
	if !slices.Contains(files, backlog.FileName) {
		t.Fatalf("commit %s changes %v, want %s too", commit, files, backlog.FileName)
	}
	want := "# Next\n> Keep this note.\n\n- tele/side\n"
	if got := gittest.Output(t, root, "show", "HEAD:"+backlog.FileName); got != strings.TrimSuffix(want, "\n") {
		t.Errorf("layout at HEAD = %q, want %q", got, want)
	}
	if st := gittest.Output(t, root, "status", "--porcelain", "--", backlog.FileName); st != "" {
		t.Errorf("backlog.md is not settled:\n%s", st)
	}
}

// assertSettledIn checks that commit changed run.json and docket.md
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
	assertSettledIn(t, root, "HEAD", runJSON, "- tele/before\n- tele/after\n",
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
	if d, err := docket.Read(root); err != nil || string(d.Body) != "- tele/before\n- tele/stay\n- tele/after\n" {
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
	layoutAround(t, f.root, key)

	if stdout, stderr, code := f.runInRoot("sdlc", "push", key); code != 0 {
		t.Fatalf("push exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	record := gittest.Output(t, f.root, "log", "-1", "--format=%H", "--grep=^Push "+key+" — merged$")
	if record == "" {
		t.Fatal("no merge record commit")
	}
	assertSettledIn(t, f.root, record, filepath.Join(run.Dir(f.projectID, f.runID), "run.json"),
		"- tele/before\n- tele/after\n", "MoE-Merged: "+f.tipSHA, "MoE-Docket-Removed: "+key)
	layoutRetiredAt(t, f.root, record)
}

// pendingDocketFixture is a docketed push fixture whose run sits between
// two live runs of another project, so a walk keeps the neighbours and
// leaves only the merged run's entry to drop. The push is stranded: the
// ff-push lands and the record commit is refused. It returns the lift for
// the refusing hook.
func pendingDocketFixture(t *testing.T) (*pushFixture, string, func()) {
	t.Helper()
	f := newPushFixture(t)
	key := f.projectID + "/" + f.runID
	trailerstest.SeedRun(t, f.root, "beta", "before", "sdlc", run.StatusInProgress)
	trailerstest.SeedRun(t, f.root, "beta", "after", "sdlc", run.StatusInProgress)
	docketRuns(t, f.root, "beta/before", key, "beta/after")
	gittest.WriteAndCommit(t, f.root, backlog.FileName, "# Next\n> Keep this note.\n\n- "+key+"\n", "layout")
	lift := failMergeRecordCommits(t, f.root)
	if _, stderr, code := f.runInRoot("sdlc", "push", key); code == 0 {
		t.Fatalf("expected the record commit to fail; stderr=%s", stderr)
	}
	if !pendingRecordExists(f) || f.originHead() != f.tipSHA {
		t.Fatal("the push should land remotely and leave the merge record pending")
	}
	return f, key, lift
}

// assertDocketSettledAt checks docket.md matches HEAD in index and
// checkout, and reads want.
func assertDocketSettledAt(t *testing.T, root, want string) {
	t.Helper()
	if st := gittest.Output(t, root, "status", "--porcelain", "--", docket.FileName); st != "" {
		t.Fatalf("docket.md is not settled:\n%s", st)
	}
	if d, err := docket.Read(root); err != nil || string(d.Body) != want {
		t.Fatalf("docket = %q (%v), want %q", d.Body, err, want)
	}
}

// walkDropsLeftEntries runs one heartbeat tick, the armed serve's walk,
// and returns the commit its drop of leaving entries made.
func walkDropsLeftEntries(t *testing.T, root string) string {
	t.Helper()
	(&fakeBranchCI{}).install(t)
	head := gittest.HeadSHA(t, root)
	dueDecisions(t, newHeartbeatGate(root), 0)
	drop := gittest.Output(t, root, "log", "-1", "--format=%H", "--grep=^Docket: drop ", head+"..HEAD")
	if drop == "" {
		t.Fatalf("the tick made no drop commit:\n%s", gittest.Output(t, root, "log", "--oneline", head+"..HEAD"))
	}
	return drop
}

// A record commit that fails after the ff-push leaves docket.md at HEAD:
// the pending record owes no docket edit and no docket trailer, the
// operator's docket writes go on, the walk drops the merged run's entry
// with the one MoE-Docket-Removed receipt, and the resume then commits a
// record that does not touch the docket.
func TestPendingMergeRecordLeavesTheDocketWritable(t *testing.T) {
	f, key, lift := pendingDocketFixture(t)

	assertDocketSettledAt(t, f.root, "- beta/before\n- "+key+"\n- beta/after\n")
	p := readPendingRecord(t, f)
	if slices.Contains(p.Paths, docket.FileName) || slices.Contains(p.Paths, backlog.FileName) || strings.Contains(p.Msg, "MoE-Docket") {
		t.Fatalf("pending record still carries the docket drop: paths=%v\n%s", p.Paths, p.Msg)
	}
	if !strings.Contains(p.Msg, "MoE-Merged: "+f.tipSHA+"\n") || !strings.HasPrefix(p.Msg, "Push "+key+" — merged\n\n") {
		t.Fatalf("pending record lost its subject or merge trailer:\n%s", p.Msg)
	}
	runJSON := filepath.Join(run.Dir(f.projectID, f.runID), "run.json")
	if !slices.Contains(p.Paths, runJSON) {
		t.Fatalf("pending paths missing %s: %v", runJSON, p.Paths)
	}

	// The layout is back at HEAD, and a layout write commits with the
	// record still pending.
	if st := gittest.Output(t, f.root, "status", "--porcelain", "--", backlog.FileName); st != "" {
		t.Fatalf("backlog.md is not settled:\n%s", st)
	}
	if _, err := backlogWrite(f.root, backlog.Read(f.root).Hash, "Backlog: add Later", trailers.Block{},
		func(cur *backlog.Layout, _ error, _ map[string]bool) (*backlog.Layout, error) {
			return cur, cur.AddGroup("Later", "")
		}); err != nil {
		t.Fatalf("layout write while the record is pending: %v", err)
	}
	onlyChanged(t, f.root, "HEAD", backlog.FileName)

	// The operator's docket write commits with the record still pending.
	if stdout, stderr, code := f.runInRoot("docket", "rm", "beta/after"); code != 0 {
		t.Fatalf("docket rm while the record is pending: exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	assertDocketTrailers(t, f.root, "HEAD", "MoE-Docket-Removed: beta/after")
	assertDocketSettledAt(t, f.root, "- beta/before\n- "+key+"\n")

	// So does the heartbeat's drop of the merged run's entry.
	drop := walkDropsLeftEntries(t, f.root)
	assertDocketTrailers(t, f.root, drop, "MoE-Docket-Removed: "+key)
	assertDocketSettledAt(t, f.root, "- beta/before\n")
	if !pendingRecordExists(f) {
		t.Fatal("the walk cleared the pending marker")
	}

	lift()
	if stdout, stderr, code := f.runInRoot("sdlc", "push", key); code != 0 {
		t.Fatalf("resume exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if pendingRecordExists(f) {
		t.Fatalf("%s should be gone after the resume", mergeRecordPendingName)
	}
	record := gittest.Output(t, f.root, "log", "-1", "--format=%H", "--grep=^Push "+key+" — merged$")
	if record == "" {
		t.Fatal("no merge record commit after the resume")
	}
	files := strings.Fields(gittest.Output(t, f.root, "show", "--name-only", "--format=", record))
	if slices.Contains(files, docket.FileName) || slices.Contains(files, backlog.FileName) || !slices.Contains(files, runJSON) {
		t.Fatalf("resumed record changes %v, want run.json and neither list", files)
	}
	assertDocketTrailers(t, f.root, record)
	if sha := push.MergedSHA(f.root, f.projectID, f.runID); sha != f.tipSHA {
		t.Fatalf("MoE-Merged after resume: want %s, got %q", f.tipSHA, sha)
	}
	assertDocketSettledAt(t, f.root, "- beta/before\n")
}

// A resume before any walk records the merge without the docket, and the
// next walk drops the entry.
func TestPendingMergeRecordResumeBeforeTheWalk(t *testing.T) {
	f, key, lift := pendingDocketFixture(t)
	lift()
	if stdout, stderr, code := f.runInRoot("sdlc", "push", key); code != 0 {
		t.Fatalf("resume exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	record := gittest.Output(t, f.root, "log", "-1", "--format=%H", "--grep=^Push "+key+" — merged$")
	if files := gittest.Output(t, f.root, "show", "--name-only", "--format=", record); record == "" || strings.Contains(files, docket.FileName) {
		t.Fatalf("resumed record %q changes %s", record, files)
	}
	assertDocketTrailers(t, f.root, record)
	assertDocketSettledAt(t, f.root, "- beta/before\n- "+key+"\n- beta/after\n")

	drop := walkDropsLeftEntries(t, f.root)
	assertDocketTrailers(t, f.root, drop, "MoE-Docket-Removed: "+key)
	assertDocketSettledAt(t, f.root, "- beta/before\n- beta/after\n")
}

// moveHeadOnClose installs a commit-msg hook that, for the close commit
// only, moves HEAD to a commit built from tree and exits 1. HEAD then
// names a commit that is not the close, so commitTerminal cannot confirm
// the outcome. tree is a shell expression evaluated inside the hook.
func moveHeadOnClose(t *testing.T, root, tree string) {
	t.Helper()
	hooks := t.TempDir()
	script := "#!/bin/sh\ngrep -q '^Close sdlc' \"$1\" || exit 0\n" +
		"c=$(git commit-tree " + tree + " -p HEAD -m 'not the close') || exit 2\n" +
		"git update-ref HEAD \"$c\" || exit 2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
}

// A close whose commit outcome is unknown keeps run.json flipped for
// reconciliation but restores docket.md from HEAD, so the docket stays
// writable. When the close did not land, HEAD still lists the entry.
func TestUnknownCloseOutcomeRestoresTheDocket(t *testing.T) {
	root := seedCloseFixture(t, "tele", "lost", "sdlc", run.StatusInProgress)
	docketAround(t, root, "tele/lost")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	moveHeadOnClose(t, root, "HEAD^{tree}")

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/lost"}, &out, &errb); code == 0 {
		t.Fatalf("close succeeded through a HEAD-moving hook: %s", out.String())
	}
	if !strings.Contains(errb.String(), git.ErrCommitOutcomeUnknown.Error()) {
		t.Fatalf("close did not report an unknown outcome:\n%s", errb.String())
	}
	if md, err := run.Load(root, "tele", "lost"); err != nil || md.Status != run.StatusClosed {
		t.Fatalf("run.json after an unknown outcome: %+v %v", md, err)
	}
	assertDocketSettledAt(t, root, "- tele/before\n- tele/lost\n- tele/after\n")
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	if code := Run([]string{"docket", "rm", "tele/before"}, &out, &errb); code != 0 {
		t.Fatalf("docket rm after an unknown close outcome: %s", errb.String())
	}
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: tele/before")
}

// When the unconfirmed commit did carry the drop to HEAD, the restore is a
// no-op: the entry stays gone.
func TestUnknownCloseOutcomeKeepsALandedDrop(t *testing.T) {
	root := seedCloseFixture(t, "tele", "landed", "sdlc", run.StatusInProgress)
	docketAround(t, root, "tele/landed")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	moveHeadOnClose(t, root, "$(git write-tree)")

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "close", "tele/landed"}, &out, &errb); code == 0 {
		t.Fatalf("close succeeded through a HEAD-moving hook: %s", out.String())
	}
	if !strings.Contains(errb.String(), git.ErrCommitOutcomeUnknown.Error()) {
		t.Fatalf("close did not report an unknown outcome:\n%s", errb.String())
	}
	if got := gittest.Output(t, root, "show", "HEAD:"+docket.FileName); got != "- tele/before\n- tele/after" {
		t.Fatalf("HEAD docket = %q, want the drop landed", got)
	}
	assertDocketSettledAt(t, root, "- tele/before\n- tele/after\n")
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
			layoutAround(t, f.root, key)
			fakeGh(t, map[string]string{f.prURL: payload})
			var stdout, stderr bytes.Buffer
			if err := reconcilePushedRuns(f.root, "", reconcileVia{}, &stdout, &stderr); err != nil {
				t.Fatalf("reconcile: %v\n%s", err, &stderr)
			}
			if md := f.reload(); md.Status != state {
				t.Fatalf("status %s, want %s: %s", md.Status, state, &stderr)
			}
			if !strings.HasPrefix(lastCommitMessage(t, f.root), "Sync "+key+" — "+state+"\n") {
				t.Fatalf("HEAD is not the sync commit:\n%s", lastCommitMessage(t, f.root))
			}
			assertSettledIn(t, f.root, "HEAD", filepath.Join(run.Dir(f.projectID, f.runID), "run.json"),
				"- tele/before\n- tele/after\n", "MoE-Docket-Removed: "+key)
			layoutRetiredAt(t, f.root, "HEAD")
		})
	}
}

// A close posted through the web takes the entry off the Docket section.
func TestServeCloseDropsDocketEntry(t *testing.T) {
	root := seedCloseFixture(t, "tele", "web-close", "sdlc", run.StatusInProgress)
	docketAround(t, root, "tele/web-close")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/run/tele/web-close/close", strings.NewReader("")))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("close: %d %s", rr.Code, rr.Body.String())
	}
	assertSettledIn(t, root, "HEAD", filepath.Join(run.Dir("tele", "web-close"), "run.json"),
		"- tele/before\n- tele/after\n", "MoE-Docket-Removed: tele/web-close")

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

// A record that fails before its commit, after the flip wrote the docket
// drop, restores docket.md the same way.
func TestPendingMergeRecordBeforeCommitRestoresTheDocket(t *testing.T) {
	f := newPushFixture(t)
	key := f.projectID + "/" + f.runID
	docketAround(t, f.root, key)
	// An empty directory where the push note goes: invisible to Git, so
	// the push's tree gates pass, and the note's write fails after the flip.
	if err := os.MkdirAll(filepath.Join(f.root, run.ContentPath(f.projectID, f.runID, "push")), 0o755); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := f.runInRoot("sdlc", "push", key)
	if code == 0 || f.originHead() != f.tipSHA || !pendingRecordExists(f) {
		t.Fatalf("expected the ff-push to land and the record to fail before its commit: exit=%d\n%s", code, stderr)
	}
	t.Logf("push stderr:\n%s", stderr)
	assertDocketSettledAt(t, f.root, "- tele/before\n- "+key+"\n- tele/after\n")
	if p := readPendingRecord(t, f); slices.Contains(p.Paths, docket.FileName) || strings.Contains(p.Msg, "MoE-Docket") {
		t.Fatalf("pending record still carries the docket drop: paths=%v\n%s", p.Paths, p.Msg)
	}
}
