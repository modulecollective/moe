package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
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

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
	"github.com/modulecollective/moe/internal/ui"
)

func runMergeControl(t *testing.T, verb, target string, args ...string) (int, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	code := Run(append([]string{"control", verb, target}, args...), &out, &stderr)
	return code, out.String() + stderr.String()
}

func requireMergeControl(t *testing.T, verb, target string, args ...string) string {
	t.Helper()
	code, output := runMergeControl(t, verb, target, args...)
	if code != 0 {
		t.Fatalf("control %s %s exited %d: %s", verb, target, code, output)
	}
	return output
}

func TestMergeControlHoldsAfterNoteDeliveryAndNewHead(t *testing.T) {
	f := newMergeFixture(t)
	t.Setenv("MOE_HOME", f.root)
	defer withClockInvoked()()
	defer withRideMode(rideDynamic)()
	target := "moe/fix-ci"
	reason := "Awaiting release sign-off"
	requireMergeControl(t, "hold-merge", target, "--id", "hold-1", "--reason", reason)
	note, err := input.Add(f.root, "moe", "fix-ci", "Please review the release notes")
	if err != nil {
		t.Fatal(err)
	}
	p := gatherPRChecks(target, repairURL)
	sc := mustPulseScan(t, f.root)
	pick := planPick(sc, &pulseNext{Run: target, Why: "review release notes"}, nil, []ownedPRChecks{p})
	if pick.Hold != "" || !pick.Repair {
		t.Fatalf("merge hold blocked the note follow-up: %+v", pick)
	}
	if _, err := claimCIRepair(f.root, p); err != nil {
		t.Fatal(err)
	}
	if err := input.MarkDelivered(f.root, "moe", "fix-ci", "build", []int{note.ID}, "dynamic"); err != nil {
		t.Fatal(err)
	}
	notes, err := input.Load(f.root, "moe", "fix-ci")
	if err != nil || len(notes.Pending()) != 0 {
		t.Fatalf("note was not delivered: %+v, %v", notes, err)
	}
	show := requireMergeControl(t, "show", target)
	if !strings.Contains(show, "automatic merge held — "+reason) || !strings.Contains(show, "moe control release-merge "+target) {
		t.Fatalf("control show:\n%s", show)
	}
	for range 2 {
		f.tick(t)
	}
	f.advance(t)
	f.gate = newHeartbeatGate(f.root)
	f.gate.log = &f.log
	for range 3 {
		f.tick(t)
	}
	if len(f.gh.merges) != 0 || f.observed(t).MergeHold != "automatic merge held — "+reason {
		t.Fatalf("after restart and new head: merges=%v, PR=%+v", f.gh.merges, f.observed(t))
	}

	f.gh.draft = true
	requireMergeControl(t, "release-merge", target, "--id", "release-1")
	if len(f.gh.merges) != 0 {
		t.Fatal("release merged the PR")
	}
	f.tick(t)
	if len(f.gh.merges) != 0 || f.observed(t).MergeHold != "PR is a draft" {
		t.Fatalf("release bypassed draft gate: %v, %+v", f.gh.merges, f.observed(t))
	}
	f.gh.draft = false
	f.tick(t)
	want := []string{"pr", "merge", repairURL, "--rebase", "--match-head-commit", f.head}
	if len(f.gh.merges) != 1 || !slices.Equal(f.gh.merges[0], want) {
		t.Fatalf("first eligible merge after release: %v, want %v", f.gh.merges, want)
	}
	t.Logf("delivered note #%d, retained hold across restart and new head, then merged %v", note.ID, f.gh.merges[0])
}

func TestMergeControlIsScopedToRun(t *testing.T) {
	f := newMergeFixture(t)
	t.Setenv("MOE_HOME", f.root)
	requireMergeControl(t, "hold-merge", "moe/fix-ci")
	const otherURL = "https://github.com/owner/repo/pull/8"
	trailerstest.SeedRun(t, f.root, "moe", "other", sdlcWorkflow, run.StatusPushed)
	seedGitHubProject(t, f.root, "moe")
	clone := sandbox.Path(f.root, "moe", "other")
	gittest.Run(t, "", "clone", "-b", branchPrefix+"fix-ci", f.clone, clone)
	gittest.Run(t, clone, "branch", "-m", branchPrefix+"other")
	enrollTestClone(t, f.root, "moe", "other")
	gittest.Run(t, f.root, "commit", "--allow-empty", "-m", run.PushSubject("moe", "other", "")+"\n\n"+
		trailers.Block{Run: "other", Project: "moe", Workflow: sdlcWorkflow, Document: "push", PR: otherURL, PRHead: f.head}.String())

	// Both PRs go through the same project tick with distinct identities.
	gh := runGH
	other := *f.gh
	runGH = func(args ...string) ([]byte, error) {
		if len(args) >= 3 && args[0] == "pr" && args[2] == otherURL {
			return other.handle(otherURL, args...)
		}
		return gh(args...)
	}
	t.Cleanup(func() { runGH = gh })
	f.tick(t)
	f.tick(t)
	if len(f.gh.merges) != 0 || f.gh.state != "OPEN" || len(other.merges) != 1 || other.state != "MERGED" {
		t.Fatalf("held merges: %v (%s), other merges: %v (%s)", f.gh.merges, f.gh.state, other.merges, other.state)
	}
}

func TestMergeControlOrdersWithHeartbeat(t *testing.T) {
	t.Run("hold after optimistic check", func(t *testing.T) {
		f := newMergeFixture(t)
		t.Setenv("MOE_HOME", f.root)
		p := gatherPRChecks("moe/fix-ci", repairURL)
		if hold := mergeHold(mustPulseScan(t, f.root), p, nil); hold != "" {
			t.Fatal(hold)
		}
		requireMergeControl(t, "hold-merge", p.Run, "--reason", "late hold")
		f.gate.mergeOne(&p, f.now, &f.log)
		if len(f.gh.merges) != 0 || p.MergeHold != "automatic merge held — late hold" {
			t.Fatalf("guarded merge used stale permission: %v, %+v", f.gh.merges, p)
		}
	})
	t.Run("GitHub has already received merge", func(t *testing.T) {
		f := newMergeFixture(t)
		t.Setenv("MOE_HOME", f.root)
		gh := runGH
		attempted := false
		// Submit through the control command while the same process is
		// inside the actual merge call with the run guard held.
		runGH = func(args ...string) ([]byte, error) {
			if args[0] == "pr" && args[1] == "merge" {
				attempted = true
				code, output := runMergeControl(t, "hold-merge", "moe/fix-ci")
				if code != 1 || !strings.Contains(output, "is busy") || !strings.Contains(output, "Retry") {
					t.Fatalf("hold during merge exited %d: %s", code, output)
				}
			}
			return gh(args...)
		}
		t.Cleanup(func() { runGH = gh })
		f.tick(t)
		f.tick(t)
		if !attempted || len(f.gh.merges) != 1 || f.observed(t).State != "MERGED" {
			t.Fatalf("in-flight merge did not finish: %v, %+v", f.gh.merges, f.observed(t))
		}
		if control, err := runcontrol.Load(f.root, "moe", "fix-ci"); err != nil || len(control.Requests) != 0 {
			t.Fatalf("busy submission left a request: %+v, %v", control, err)
		}
	})
	t.Run("live follow-up owner accepts hold", func(t *testing.T) {
		f := newMergeFixture(t)
		t.Setenv("MOE_HOME", f.root)
		sockets := runsocktest.New()
		t.Cleanup(runsock.SetTransport(sockets.Listen, sockets.Dial))
		release, err := ownRun(f.root, "moe", "fix-ci", true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := release(); err != nil {
				t.Error(err)
			}
		}()
		md := mustPulseScan(t, f.root).byKey["moe/fix-ci"]
		publishPhase(f.root, md, runsock.PhaseRunning, "build", "")
		requireMergeControl(t, "hold-merge", "moe/fix-ci", "--id", "during-build")
		control, err := runcontrol.Load(f.root, "moe", "fix-ci")
		if err != nil || control.MergeHoldID != "during-build" || control.Held() {
			t.Fatalf("live hold not recorded independently: %+v, %v", control, err)
		}
		if code := checkControl(f.root, md, "stage review", io.Discard); code != 0 {
			t.Fatalf("running follow-up could not enter review: %d", code)
		}
		dials := 0
		restore := runsock.SetTransport(sockets.Listen, func(ctx context.Context, path string) (net.Conn, error) {
			c, err := sockets.Dial(ctx, path)
			dials++
			if err == nil && dials == 2 {
				return lostControlReply{c}, nil
			}
			return c, err
		})
		defer restore()
		code, out := runMergeControl(t, "release-merge", "moe/fix-ci", "--id", "lost-release")
		if code != 1 || !strings.Contains(out, "--id 'lost-release' --hold-id 'during-build'") {
			t.Fatalf("lost reply should name the original intent: %d %s", code, out)
		}
		head := gittest.HeadSHA(t, f.root)
		requireMergeControl(t, "release-merge", "moe/fix-ci", "--id", "lost-release", "--hold-id", "during-build")
		control, err = runcontrol.Load(f.root, "moe", "fix-ci")
		receipt, ok := control.Find("lost-release")
		if err != nil || !ok || receipt.MergeHoldID != "during-build" || control.MergeHoldID != "" ||
			gittest.HeadSHA(t, f.root) != head {
			t.Fatalf("lost acknowledgement replay: %+v, %v", control, err)
		}
	})
}

func TestMergeControlDoesNotBlockTerminalReconciliation(t *testing.T) {
	for _, tc := range []struct{ state, body, status string }{
		{"merged", `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`, run.StatusMerged},
		{"closed", `{"state":"CLOSED"}`, run.StatusClosed},
	} {
		t.Run(tc.state, func(t *testing.T) {
			f := pausedReconcileFixture(t)
			target := f.projectID + "/" + f.runID
			requireMergeControl(t, "hold-merge", target, "--id", "before-manual")
			fakeGh(t, map[string]string{f.prURL: tc.body})
			dueWithLog(t, newHeartbeatGate(f.root))
			if md := f.reload(); md.Status != tc.status {
				t.Fatalf("reconciled status = %s, want %s", md.Status, tc.status)
			}
			fc, err := runcontrol.Load(f.root, f.projectID, f.runID)
			if err != nil || fc.MergeHoldID != "before-manual" {
				t.Fatalf("reconciliation lost hold history: %+v, %v", fc, err)
			}
			if show := requireMergeControl(t, "show", target); strings.Contains(show, "moe control release-merge") {
				t.Fatalf("terminal status offered release:\n%s", show)
			}
		})
	}
}

func TestMergeControlReceiptsAndPauseIndependence(t *testing.T) {
	f := newMergeFixture(t)
	t.Setenv("MOE_HOME", f.root)
	target := "moe/fix-ci"
	requireMergeControl(t, "pause", target, "--id", "pause")
	fc, err := runcontrol.Load(f.root, "moe", "fix-ci")
	if err != nil || !fc.Held() || fc.MergeHoldID != "" {
		t.Fatalf("legacy control: %+v, %v", fc, err)
	}
	requireMergeControl(t, "hold-merge", target, "--id", "h1")
	head := gittest.HeadSHA(t, f.root)
	repeat := requireMergeControl(t, "hold-merge", target, "--id", "other", "--reason", "replacement reason")
	if !strings.Contains(repeat, "held by operator") || strings.Contains(repeat, "replacement reason") || gittest.HeadSHA(t, f.root) != head {
		t.Fatalf("second hold changed original: %s", repeat)
	}
	fc, err = runcontrol.Load(f.root, "moe", "fix-ci")
	if err != nil || !fc.Held() || fc.Revision != 1 || fc.MergeHoldID != "h1" {
		t.Fatalf("combined holds: %+v, %v", fc, err)
	}
	requireMergeControl(t, "resume", target)
	requireMergeControl(t, "release-merge", target, "--id", "r1", "--hold-id", "h1")
	head = gittest.HeadSHA(t, f.root)
	requireMergeControl(t, "release-merge", target)
	requireMergeControl(t, "hold-merge", target, "--id", "h1")
	requireMergeControl(t, "release-merge", target, "--id", "r1")
	if gittest.HeadSHA(t, f.root) != head {
		t.Fatal("clear release or recorded request replay added a commit")
	}
	requireMergeControl(t, "hold-merge", target, "--id", "h2", "--reason", "current hold")
	head = gittest.HeadSHA(t, f.root)
	for _, tc := range []struct {
		verb string
		args []string
		want string
	}{
		{"release-merge", []string{"--hold-id", "h1"}, "hold has changed"},
		{"release-merge", []string{"--id", "r1", "--hold-id", "h2"}, "different request"},
		{"hold-merge", []string{"--id", "r1"}, "different request"},
		{"hold-merge", []string{"--id", "h2", "--reason", "changed"}, "different request"},
		{"hold-merge", []string{"--reason", "line one\nline two"}, "single-line reason"},
	} {
		code, out := runMergeControl(t, tc.verb, target, tc.args...)
		if code != 1 || !strings.Contains(out, tc.want) || gittest.HeadSHA(t, f.root) != head {
			t.Fatalf("%s %v exited %d: %s", tc.verb, tc.args, code, out)
		}
	}
	if fc, err = runcontrol.Load(f.root, "moe", "fix-ci"); err != nil || fc.Held() || fc.Revision != 2 || fc.MergeHoldID != "h2" {
		t.Fatalf("stale operations disturbed the replacement: %+v, %v", fc, err)
	}
}

func TestMergeControlRefusesIneligibleAndRecoversFromCommitFailure(t *testing.T) {
	f := newMergeFixture(t)
	t.Setenv("MOE_HOME", f.root)
	for _, tc := range []struct{ id, workflow, status string }{
		{"still-building", sdlcWorkflow, run.StatusInProgress},
		{"no-pr", sdlcWorkflow, run.StatusPushed},
		{"closed", sdlcWorkflow, run.StatusClosed},
		{"idea", "idea", run.StatusPushed},
	} {
		trailerstest.SeedRun(t, f.root, "moe", tc.id, tc.workflow, tc.status)
		head := gittest.HeadSHA(t, f.root)
		for _, verb := range []string{"hold-merge", "release-merge"} {
			if code, out := runMergeControl(t, verb, "moe/"+tc.id); code != 1 || gittest.HeadSHA(t, f.root) != head {
				t.Fatalf("%s on %s exited %d: %s", verb, tc.id, code, out)
			}
		}
	}
	target := "moe/fix-ci"
	hooks := t.TempDir()
	hook := filepath.Join(hooks, "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho merge-control-rejected >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ verb, id, holdBefore string }{
		{"hold-merge", "retry-hold", ""},
		{"release-merge", "retry-release", "retry-hold"},
	} {
		head := gittest.HeadSHA(t, f.root)
		gittest.Run(t, f.root, "config", "core.hooksPath", hooks)
		code, output := runMergeControl(t, tc.verb, target, "--id", tc.id)
		if code != 1 || !strings.Contains(output, "merge-control-rejected") || gittest.HeadSHA(t, f.root) != head ||
			gittest.Output(t, f.root, "status", "--porcelain", "--", runcontrol.Path("moe", "fix-ci")) != "" {
			t.Fatalf("failed commit exited %d, output %s", code, output)
		}
		control, err := runcontrol.Load(f.root, "moe", "fix-ci")
		if err != nil || control.MergeHoldID != tc.holdBefore {
			t.Fatalf("failed %s changed checkout: %+v, %v", tc.verb, control, err)
		}
		gittest.Run(t, f.root, "config", "--unset", "core.hooksPath")
		requireMergeControl(t, tc.verb, target, "--id", tc.id)
	}
}

func TestMergeControlWebChatAndTerminal(t *testing.T) {
	f := newMergeFixture(t)
	t.Setenv("MOE_HOME", f.root)
	key, path := "moe/fix-ci", "/run/moe/fix-ci"
	reason := "Awaiting release sign-off"
	srv, err := serve.New(serveOptions(f.root, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	post := func(values url.Values, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path+"/control", strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("POST %v returned %d, want %d: %s", values, rec.Code, want, rec.Body.String())
		}
	}
	form := func(fragment, action string) url.Values {
		t.Helper()
		pat := regexp.MustCompile(`(?s)name="action" value="` + action + `".*?name="id" value="([^"]+)"(.*?)</form>`)
		m := pat.FindStringSubmatch(fragment)
		if m == nil {
			t.Fatalf("no %s form in %s", action, fragment)
		}
		values := url.Values{"action": {action}, "id": {m[1]}}
		if match := regexp.MustCompile(`name="merge_hold_id" value="([^"]+)"`).FindStringSubmatch(m[2]); match != nil {
			values.Set("merge_hold_id", match[1])
		}
		return values
	}
	holdForm := form(get(path), "hold-merge")
	holdForm.Set("reason", reason)
	post(holdForm, http.StatusSeeOther)
	head := gittest.HeadSHA(t, f.root)
	post(holdForm, http.StatusSeeOther)
	if gittest.HeadSHA(t, f.root) != head {
		t.Fatal("web retry added a commit")
	}
	f.gh.verdicts = []string{"PENDING"}
	f.tick(t)
	fragment := get(path)
	releaseForm := form(fragment, "release-merge")
	if releaseForm.Get("merge_hold_id") != holdForm.Get("id") {
		t.Fatalf("release form did not carry the displayed hold: %v", releaseForm)
	}
	if !strings.Contains(get("/run-status"), "automatic merge held — "+reason) {
		t.Fatal("run status lost hold with pending CI")
	}
	// The pages show it in the status display's words.
	for _, text := range []string{fragment, get("/")} {
		if !strings.Contains(text, `<span class="status-label">Merge held</span><span class="status-detail">`+reason+`</span>`) {
			t.Fatalf("page or board lost hold with pending CI: %s", text)
		}
	}
	var list, stderr bytes.Buffer
	if code := Run([]string{"run", "list", "--project", "moe"}, &list, &stderr); code != 0 ||
		!strings.Contains(list.String(), "automatic merge held — "+reason) {
		t.Fatalf("run list exited %d: %s %s", code, &list, &stderr)
	}
	post(releaseForm, http.StatusSeeOther)
	post(releaseForm, http.StatusSeeOther)

	catalog := mustCommandCatalog(f.root)
	apply := func(action, reference, holdID, reason string) (conversation.ActionResult, conversation.Action) {
		t.Helper()
		a := conversation.Action{Kind: action, Target: key, Arguments: contextRequest(t,
			controlRequest{Project: "moe", Run: "fix-ci", Reason: reason, MergeHoldID: holdID})}
		origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: reference}
		got, err := testTool(catalog, action).Apply(t.Context(), a, origin)
		if err != nil {
			t.Fatal(err)
		}
		return got, a
	}
	chatHold, action := apply("control_hold_merge", "chat-hold", "", reason)
	_, holdID, ok := strings.Cut(chatHold.Reference, "#")
	if !ok || chatHold.State != "completed" || !strings.Contains(chatHold.Detail, reason) {
		t.Fatalf("chat hold = %+v", chatHold)
	}
	post(releaseForm, http.StatusSeeOther) // already recorded release must read back only
	stale := url.Values{"action": {"release-merge"}, "id": {"stale-form"}, "merge_hold_id": {holdForm.Get("id")}}
	post(stale, http.StatusConflict)
	if got, _ := apply("control_release_merge", "stale-chat-release", holdForm.Get("id"), ""); got.State != "refused" {
		t.Fatalf("chat accepted stale hold ID: %+v", got)
	}
	if got, _ := apply("control_release_merge", "chat-release", holdID, ""); got.State != "completed" {
		t.Fatalf("chat release: %+v", got)
	}
	recovered, err := testTool(catalog, action.Kind).Recover(t.Context(), action,
		&actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: "chat-hold"})
	if err != nil || recovered != chatHold {
		t.Fatalf("chat hold readback after release = %+v, %v, want %+v", recovered, err, chatHold)
	}

	res := uiDo(t.Context(), f.root, ui.Action{Kind: ui.ActControl, Project: "moe", Run: "fix-ci",
		Control: "hold-merge", RequestID: "terminal-hold", Reason: reason})
	if !res.OK || !strings.Contains(strings.Join(res.Lines, " "), reason) {
		t.Fatalf("terminal hold = %+v", res)
	}
	current, err := runcontrol.Load(f.root, "moe", "fix-ci")
	if err != nil || current.MergeHoldID != "terminal-hold" || current.MergeHoldPhrase() != "automatic merge held — "+reason {
		t.Fatalf("web and chat receipts disturbed terminal hold: %+v, %v", current, err)
	}
	view := newUISource(f.root, DashFilter{}, nil)
	view.snap, err = GatherDashSnapshot(f.root, time.Now(), DashFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range view.snap.Rows {
		if row.Project+"/"+row.Run != key {
			continue
		}
		item := view.item(row, time.Now(), view.snap.Observations)
		if !item.PushedPR || item.MergeHoldID != "terminal-hold" ||
			!strings.Contains(strings.Join(item.Detail, "\n"), "moe control release-merge "+key) {
			t.Fatalf("terminal item: %+v", item)
		}
		res = uiDo(t.Context(), f.root, ui.Action{Kind: ui.ActControl, Project: item.Project, Run: item.Run,
			Control: "release-merge", MergeHoldID: item.MergeHoldID})
		if !res.OK {
			t.Fatalf("terminal release: %+v", res)
		}
		return
	}
	t.Fatal("pushed run missing from terminal board")
}

func TestMergeControlRequiresGuardAndReadableRecord(t *testing.T) {
	f := newMergeFixture(t)
	if _, err := runcontrol.SetMergeHold(nil, runcontrol.Request{}); !errors.Is(err, runcontrol.ErrNotOwner) {
		t.Fatalf("unguarded write: %v", err)
	}
	h, err := runowner.Acquire(f.root, "moe", "fix-ci")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := runcontrol.SetMergeHold(h, runcontrol.Request{}); !errors.Is(err, runcontrol.ErrNotOwner) {
		t.Fatalf("write with released guard: %v", err)
	}
	writeFile(t, filepath.Join(f.root, runcontrol.Path("moe", "fix-ci")), `{"merge_hold_id":"unknown"}`)
	f.tick(t)
	f.tick(t)
	if len(f.gh.merges) != 0 || !strings.Contains(f.observed(t).MergeHold, "could not read control record") {
		t.Fatalf("unreadable control record: %v, %+v", f.gh.merges, f.observed(t))
	}
}
