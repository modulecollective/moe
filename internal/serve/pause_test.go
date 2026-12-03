package serve

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
)

func TestPauseHTTPControlsAndRemoteRefresh(t *testing.T) {
	s := armedServer(t, true)
	root := s.opts.Root
	// The Board offers no pause control and leaves serve's state to the
	// nav; /serve's status line reports the pause.
	assertBoard := func(pause string) {
		t.Helper()
		body := getBody(t, s, "/")
		if strings.Contains(body, `id="serve-pause"`) || strings.Contains(body, `action="/serve/`) {
			t.Fatalf("board rendered a pause control: %s", body)
		}
		if board := strings.ToLower(htmlSection(t, body, `id="board-status" data-live>`, "</p>")); strings.Contains(board, "armed") || strings.Contains(board, "automatic sweep") {
			t.Fatalf("board status repeats serve's state: %s", board)
		}
		status := strings.ToLower(htmlSection(t, getBody(t, s, "/serve"), `id="serve-status" data-live>`, "</p>"))
		for _, want := range []string{"armed", "next sweep"} {
			if !strings.Contains(status, want) {
				t.Fatalf("serve status missing %q: %s", want, status)
			}
		}
		if pause == "" {
			if strings.Contains(status, "automatic sweep") {
				t.Fatalf("serve status reported inactive pause: %s", status)
			}
		} else if strings.Count(status, strings.ToLower(pause)) != 1 {
			t.Fatalf("serve status should report %q once: %s", pause, status)
		}
	}
	sweeps := func(body string) string {
		t.Helper()
		return htmlSection(t, body, `<div class="setting" id="serve-pause">`, "\n</div>")
	}
	assertBoard("")
	sw := sweeps(getBody(t, s, "/serve"))
	for _, want := range []string{"Automatic sweeps", `role="switch" aria-checked="true"`, `action="/serve/pause"`, `name="revision" value="0"`, "Serve starts a sweep when a project has new work."} {
		if !strings.Contains(sw, want) {
			t.Fatalf("/serve sweeps lacks %s: %s", want, sw)
		}
	}
	for _, form := range []string{"", "revision=x", "revision=-1"} {
		if r := postForm(t, s, "/serve/pause", form); r.Code != http.StatusBadRequest {
			t.Fatalf("bad form: %d %s", r.Code, r.Body.String())
		}
	}
	if r := postForm(t, s, "/serve/pause", "revision=0"); r.Code != http.StatusSeeOther {
		t.Fatalf("pause: %d %s", r.Code, r.Body.String())
	}
	state, err := overrides.Read(root)
	if err != nil || !state.SweepsPaused {
		t.Fatalf("state: %+v %v", state, err)
	}
	head := gittest.HeadSHA(t, root)
	if r := postForm(t, s, "/serve/pause", "revision=0"); r.Code != http.StatusSeeOther || gittest.HeadSHA(t, root) != head {
		t.Fatal("duplicate pause extended/committed")
	}
	stale := postForm(t, s, "/serve/unpause", "revision=0")
	retry := htmlSection(t, stale.Body.String(), `<main class="main" id="main">`, "</main>")
	if stale.Code != http.StatusConflict || !strings.Contains(retry, "Sweep pause changed") ||
		!strings.Contains(retry, `action="/serve/unpause"`) || !strings.Contains(retry, `aria-checked="false"`) {
		t.Fatalf("stale: %d %s", stale.Code, stale.Body)
	}
	summary := state.PauseSummary()
	assertBoard(summary)
	hub := getBody(t, s, "/projects/alpha")
	if !strings.Contains(hub, `action="/projects/alpha/ship"`) {
		t.Fatal("project hub lacks the alpha ship control")
	}
	for _, unwanted := range []string{`id="board-status"`, summary, `id="serve-pause"`} {
		if strings.Contains(hub, unwanted) {
			t.Fatalf("project hub rendered global pause UI %q", unwanted)
		}
	}
	sw = sweeps(getBody(t, s, "/serve"))
	if !strings.Contains(sw, "Paused. A sweep that had already started still finishes.") || !strings.Contains(sw, `action="/serve/unpause"`) || !strings.Contains(sw, `aria-checked="false"`) {
		t.Fatalf("paused view: %s", sw)
	}
	if nav := getBody(t, s, "/serve?live=1"); !strings.Contains(nav, "Sweeps paused") {
		t.Fatalf("nav status lacks the pause: %s", nav)
	}
	revision := htmlSection(t, retry, `name="revision" value="`, `"`)
	if r := postForm(t, s, "/serve/unpause", "revision="+revision); r.Code != http.StatusSeeOther {
		t.Fatalf("unpause: %d %s", r.Code, r.Body.String())
	}
	assertBoard("")
	// A remote write appears without a new server, and reading commits nothing.
	state, err = overrides.SetSweepsPaused(root, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	head = gittest.HeadSHA(t, root)
	assertBoard(summary)
	sw = sweeps(getBody(t, s, "/serve"))
	if !strings.Contains(sw, `aria-checked="false"`) || !strings.Contains(sw, fmt.Sprintf(`name="revision" value="%d"`, state.Revision)) {
		t.Fatalf("remote view: %s", sw)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("observation committed")
	}
	if err := os.WriteFile(filepath.Join(root, overrides.FileName), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	const unavailable = "automatic sweep pause unavailable"
	assertBoard(unavailable)
	if sw := sweeps(getBody(t, s, "/serve")); !strings.Contains(sw, " disabled>") {
		t.Fatalf("malformed state left the switch live: %s", sw)
	}
	if r := postForm(t, s, "/serve/unpause", "revision=3"); r.Code != http.StatusInternalServerError {
		t.Fatalf("malformed write: %d", r.Code)
	}
	if gate := s.children.sweepActive(); gate {
		t.Fatal("control spawned a child")
	}
}

type pauseDuringDue struct {
	*fakeHeartbeat
	root string
	t    *testing.T
}

func (g *pauseDuringDue) Due(log io.Writer) []HeartbeatDecision {
	decisions := g.fakeHeartbeat.Due(log)
	if _, err := overrides.SetSweepsPaused(g.root, true, nil); err != nil {
		g.t.Fatal(err)
	}
	return decisions
}

func TestPauseDuringDueWinsFinalAdmission(t *testing.T) {
	root := gittest.InitSeeded(t)
	bin, argv := argvRecorder(t, 0)
	gate := &pauseDuringDue{fakeHeartbeat: &fakeHeartbeat{due: []string{"alpha"}}, root: root, t: t}
	s := newTestServer(t, Options{Root: root, MoeBin: bin, Heartbeat: gate})
	s.heartbeatTick()
	if gate.dispatchingCount() != 0 || argv() != "" || len(gate.sweptList()) != 0 {
		t.Fatal("pause during evaluation admitted a child")
	}
	if lines := tickLines(s); !strings.Contains(strings.Join(lines, " "), "automatic sweeps paused") {
		t.Fatalf("pause verdict missing: %v", lines)
	}
	// Paused ticks are normal pacing and continue read-only evaluation.
	s.heartbeatTick()
	if gate.passCount() != 2 {
		t.Fatal("pause prevented due evaluation")
	}
	s.heartbeat.mu.Lock()
	defer s.heartbeat.mu.Unlock()
	if len(s.heartbeat.fails) != 0 || len(s.heartbeat.skip) != 0 {
		t.Fatal("paused ticks changed failure accounting")
	}
}

func TestPauseLetsAdmittedSweepFinishAndHoldsNext(t *testing.T) {
	root := gittest.InitSeeded(t)
	gate := &fakeHeartbeat{due: []string{"alpha"}}
	// The child writes its start before waiting on an explicit release. No
	// guessed timing or wall-clock runtime stands in for dispatch evidence.
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	bin := filepath.Join(dir, "fake-moe")
	body := fmt.Sprintf("#!/bin/sh\ntouch '%s'\nwhile [ ! -e '%s' ]; do sleep 0.01; done\n", started, release)
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Root: root, MoeBin: bin, Heartbeat: gate})
	// Ensure teardown also releases the child if an assertion fails.
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o644); s.children.shutdown(context.Background(), io.Discard) })
	s.heartbeatTick()
	waitFor(t, "admitted child", func() bool { _, err := os.Stat(started); return err == nil })
	if _, err := overrides.SetSweepsPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s.heartbeatTick()
	}
	if gate.dispatchingCount() != 1 || len(gate.sweptList()) != 0 {
		t.Fatal("paused running sweep replaced/cancelled")
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitForSweepSettled(t, s)
	if got := gate.sweptList(); len(got) != 1 {
		t.Fatalf("swept = %v, want one sweep", got)
	}
	if !gate.cleanList()[0] {
		t.Fatal("pause turned completion into failure")
	}
	s.heartbeatTick()
	if gate.dispatchingCount() != 1 {
		t.Fatal("paused next child admitted")
	}
	if _, err := overrides.SetSweepsPaused(root, false, nil); err != nil {
		t.Fatal(err)
	}
	if gate.dispatchingCount() != 1 {
		t.Fatal("unpause forced dispatch")
	}
	s.heartbeatTick()
	waitFor(t, "ordinary unpaused tick", func() bool { return len(gate.sweptList()) == 2 })
	if gate.dispatchingCount() != 2 {
		t.Fatal("unpause did not permit next tick")
	}
}

func TestPauseAndBackoffRemainIndependent(t *testing.T) {
	root := gittest.InitSeeded(t)
	bin, _ := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{"alpha"}}
	s := newTestServer(t, Options{Root: root, MoeBin: bin, Heartbeat: gate})
	if _, err := overrides.SetSweepsPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	s.heartbeat.record(DocketSubject, true)
	s.heartbeat.record(DocketSubject, true) // two cooling ticks
	s.heartbeatTick()
	if gate.dispatchingCount() != 0 {
		t.Fatal("paused tick dispatched")
	}
	if _, err := overrides.SetSweepsPaused(root, false, nil); err != nil {
		t.Fatal(err)
	}
	s.heartbeatTick()
	if gate.dispatchingCount() != 0 {
		t.Fatal("unpause reset backoff")
	}
	s.heartbeatTick()
	waitForSweepSettled(t, s)
	if got := gate.sweptList(); len(got) != 1 {
		t.Fatalf("swept = %v, want one sweep", got)
	}
	// A malformed record also holds final admission without changing completion.
	if err := os.WriteFile(filepath.Join(root, overrides.FileName), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.heartbeatTick()
	if gate.dispatchingCount() != 1 {
		t.Fatal("malformed state admitted sweep")
	}
}

func TestPausePreservesAdoptedRexSweep(t *testing.T) {
	fake := newFakeRex(t)
	fake.reply("whoami", `{"instance_id":"i-1"}`, 0)
	fake.reply("version", `{"api_revision":8}`, 0)
	fake.reply("block-ls", `{"blocks":[{"block_id":"block:A","label":"heartbeat:docket"}]}`, 0)
	fake.reply("wait", `{"exit_code":0}`, 0)
	fake.hold("wait")
	t.Cleanup(func() { fake.release("wait") })
	useRexBin(t, fake.bin)
	root := gittest.InitSeeded(t)
	if err := os.MkdirAll(filepath.Join(root, ".moe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rexSessionPath(root), []byte("session:OLD\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin, argv := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := newTestServer(t, Options{Root: root, MoeBin: bin, Heartbeat: gate})
	s.selectHost()
	c, ok := s.children.get("heartbeat:docket")
	if !ok {
		t.Fatal("sweep not adopted")
	}
	if _, err := overrides.SetSweepsPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s.heartbeatTick()
	}
	if gate.dispatchingCount() != 0 || fake.called("run ") || fake.called("new") || argv() != "" {
		t.Fatalf("paused adopted sweep replaced: %v", fake.calls())
	}
	if child, ok := s.children.get("heartbeat:docket"); !ok || child != c {
		t.Fatal("adopted identity lost")
	}
	fake.release("wait")
	waitFor(t, "adopted completion during pause", c.isSettled)
	waitRexWorkers(t, testRex(s.children))
	if got := gate.sweptList(); len(got) != 1 {
		t.Fatalf("adopted completion recorded %d times, want once", len(got))
	}
	s.heartbeatTick()
	if gate.dispatchingCount() != 0 || fake.called("run ") || argv() != "" {
		t.Fatal("next child launched through pause")
	}
}

// The pause has no clock, and the expiring record it replaced is never read:
// a pause set long ago still holds, and an unexpired legacy serve-pause.json
// alone does not.
func TestPauseHoldsWithoutClockAndLegacyRecordIsIgnored(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, "serve-pause.json", "{\"revision\":3,\"expires_at\":\"2099-01-01T00:00:00Z\"}\n", "legacy pause")
	bin, _ := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{"alpha"}}
	s := newTestServer(t, Options{Root: root, MoeBin: bin, Heartbeat: gate})
	gittest.WriteAndCommit(t, root, overrides.FileName, "{\"revision\": 1, \"sweeps_paused\": true}\n", "pause set long ago")
	gittest.Run(t, root, "commit", "--amend", "--no-edit", "--date=2001-01-01T00:00:00Z")
	for range 2 {
		s.heartbeatTick()
	}
	if gate.dispatchingCount() != 0 {
		t.Fatal("old pause admitted a sweep")
	}
	if _, err := overrides.SetSweepsPaused(root, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "serve-pause.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy record survived the write: %v", err)
	}
	gittest.WriteAndCommit(t, root, "serve-pause.json", "{\"revision\":3,\"expires_at\":\"2099-01-01T00:00:00Z\"}\n", "legacy pause again")
	s.heartbeatTick()
	waitForSweepSettled(t, s)
	if gate.dispatchingCount() != 1 {
		t.Fatal("legacy record held admission")
	}
}

// armedServer is a git-backed serve over one sdlc run, armed or not, whose
// board gather returns a single completed row.
func armedServer(t *testing.T, armed bool) *Server {
	t.Helper()
	gittest.SetupEnv(t)
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	now := time.Now()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return []dash.Row{{Project: "alpha", Run: "old", Workflow: "sdlc",
				Bucket: dash.BucketCompletedRuns, When: now.Add(-12 * time.Minute)}}, 1, 0, nil, nil
		},
		Dynamic: armed,
	})
	gittest.InitAt(t, root)
	gittest.Run(t, root, "add", "-A")
	gittest.Commit(t, root, "seed")
	return s
}
