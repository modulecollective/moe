package overrides

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/modulecollective/moe/internal/agent/claude"
	_ "github.com/modulecollective/moe/internal/agent/codex"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
)

func readRecord(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, FileName))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Each setter writes only its own key and bumps the one revision; the other
// setting is left as it was, and a matching request makes no commit.
func TestSettersShareOneRevisionAndKeepTheOtherKey(t *testing.T) {
	root := gittest.InitSeeded(t)
	state, err := Read(root)
	if err != nil || state != (State{}) {
		t.Fatalf("missing: %+v %v", state, err)
	}
	head := gittest.HeadSHA(t, root)
	if _, err := SetRidesPaused(root, false, nil); err != nil || gittest.HeadSHA(t, root) != head {
		t.Fatalf("empty unpause committed: %v", err)
	}
	if _, err := SetAgent(root, "", nil); err != nil || gittest.HeadSHA(t, root) != head {
		t.Fatalf("empty reset committed: %v", err)
	}

	state, err = SetRidesPaused(root, true, nil)
	if err != nil || state != (State{Revision: 1, RidesPaused: true}) {
		t.Fatalf("pause: %+v %v", state, err)
	}
	if got := readRecord(t, root); got != "{\n  \"revision\": 1,\n  \"rides_paused\": true\n}\n" {
		t.Fatalf("record after pause:\n%s", got)
	}
	if got := gittest.Output(t, root, "log", "-1", "--format=%s"); got != "Set override: rides paused" {
		t.Fatalf("subject %q", got)
	}

	state, err = SetAgent(root, "codex", nil)
	if err != nil || state != (State{Revision: 2, RidesPaused: true, Agent: "codex"}) {
		t.Fatalf("agent: %+v %v", state, err)
	}
	if got := gittest.Output(t, root, "log", "-1", "--format=%s"); got != "Set override: agent codex" {
		t.Fatalf("subject %q", got)
	}

	head = gittest.HeadSHA(t, root)
	stale := 0
	if state, err = SetAgent(root, "codex", &stale); err != nil || state.Revision != 2 || gittest.HeadSHA(t, root) != head {
		t.Fatalf("matching agent request: %+v %v", state, err)
	}
	if state, err = SetRidesPaused(root, true, &stale); err != nil || state.Revision != 2 || gittest.HeadSHA(t, root) != head {
		t.Fatalf("matching pause request: %+v %v", state, err)
	}

	state, err = SetRidesPaused(root, false, nil)
	if err != nil || state != (State{Revision: 3, Agent: "codex"}) {
		t.Fatalf("unpause: %+v %v", state, err)
	}
	if got := gittest.Output(t, root, "log", "-1", "--format=%s"); got != "Set override: rides on" {
		t.Fatalf("subject %q", got)
	}
	state, err = SetAgent(root, "", nil)
	if err != nil || state != (State{Revision: 4}) {
		t.Fatalf("reset: %+v %v", state, err)
	}
	if got := gittest.Output(t, root, "log", "-1", "--format=%s"); got != "Set override: agent stylesheet" {
		t.Fatalf("subject %q", got)
	}
	if got := readRecord(t, root); got != "{\n  \"revision\": 4\n}\n" {
		t.Fatalf("cleared record:\n%s", got)
	}
}

// One revision: a control rendered before a change to either setting refuses.
func TestStaleRevisionRefusesAcrossSettings(t *testing.T) {
	root := gittest.InitSeeded(t)
	shown := 0
	if _, err := SetAgent(root, "claude", nil); err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	if _, err := SetRidesPaused(root, true, &shown); !errors.Is(err, ErrStale) {
		t.Fatalf("pause after agent change: %v", err)
	}
	if _, err := SetRidesPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	shown = 1
	if _, err := SetAgent(root, "codex", &shown); !errors.Is(err, ErrStale) {
		t.Fatalf("agent after pause change: %v", err)
	}
	if gittest.HeadSHA(t, root) == head {
		t.Fatal("fixture pause did not commit")
	}
	shown = 2
	if s, err := SetAgent(root, "codex", &shown); err != nil || s.Revision != 3 {
		t.Fatalf("current revision: %+v %v", s, err)
	}
}

// Nothing in the package reads a clock: the record has no time field and the
// package imports no time.
func TestNoClock(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(`"time"`)) {
			t.Fatalf("%s imports time", f)
		}
	}
	for _, body := range []string{`{"revision":1,"expires_at":"2099-01-01T00:00:00Z"}`, `{"revision":1,"agent":"codex","expires_at":"2099-01-01T00:00:00Z"}`} {
		root := gittest.InitSeeded(t)
		if err := os.WriteFile(filepath.Join(root, FileName), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(root); err == nil {
			t.Fatalf("accepted expiry %s", body)
		}
	}
}

func TestMalformedRefusesAndHoldsAdmission(t *testing.T) {
	for _, body := range []string{"", "null", "[]", "{}", `{"revision":0}`, `{"revision":-1}`, `{"revision":1.5}`, `{"revision":1,"extra":true}`, `{"revision":1} {}`, `{"revision":null}`, `{"revision":1,"agent":null}`, `{"revision":1,"rides_paused":null}`, `{"revision":1,"agent":"nope"}`, `{"revision":1,"rides_paused":"yes"}`} {
		t.Run(body, func(t *testing.T) {
			root := gittest.InitSeeded(t)
			if err := os.WriteFile(filepath.Join(root, FileName), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Read(root); err == nil {
				t.Fatalf("accepted %q", body)
			}
			if err := Check(root); err == nil {
				t.Fatal("malformed state admitted ride")
			}
			if _, err := SetRidesPaused(root, false, nil); err == nil {
				t.Fatal("malformed state silently unpaused")
			}
			if _, err := SetAgent(root, "", nil); err == nil {
				t.Fatal("malformed state silently reset")
			}
		})
	}
	root := gittest.InitSeeded(t)
	if err := os.Mkdir(filepath.Join(root, FileName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Check(root); err == nil {
		t.Fatal("unreadable state admitted ride")
	}
}

// The key was renamed from sweeps_paused with no compatibility reader. A
// record an older binary wrote is a read error, so the brake holds rather
// than reading an old pause as unpaused.
func TestRetiredSweepsPausedKeyIsAReadError(t *testing.T) {
	for _, body := range []string{`{"revision":1,"sweeps_paused":true}`, `{"revision":1,"sweeps_paused":false}`} {
		t.Run(body, func(t *testing.T) {
			root := gittest.InitSeeded(t)
			if err := os.WriteFile(filepath.Join(root, FileName), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Read(root); err == nil {
				t.Fatalf("accepted %s", body)
			}
			if err := Check(root); err == nil {
				t.Fatal("retired key admitted a ride")
			}
		})
	}
}

func TestCheckFollowsTheSwitch(t *testing.T) {
	root := gittest.InitSeeded(t)
	if err := Check(root); err != nil {
		t.Fatal(err)
	}
	if _, err := SetRidesPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := Check(root); err == nil || err.Error() != "new docket rides paused" {
		t.Fatalf("paused check: %v", err)
	}
	// An agent default is not a pause.
	if _, err := SetRidesPaused(root, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := SetAgent(root, "codex", nil); err != nil {
		t.Fatal(err)
	}
	if err := Check(root); err != nil {
		t.Fatal(err)
	}
}

func TestSummaries(t *testing.T) {
	t.Setenv("MOE_FORCE_AGENT", "")
	for _, c := range []struct {
		s             State
		pause, agent_ string
	}{
		{State{}, "new docket rides unpaused", "Default: stylesheet"},
		{State{Revision: 3, RidesPaused: true, Agent: "codex"}, "new docket rides paused", "Default: Codex"},
	} {
		if got := c.s.PauseSummary(); got != c.pause {
			t.Errorf("%+v pause %q", c.s, got)
		}
		if got := c.s.AgentSummary(); got != c.agent_ {
			t.Errorf("%+v agent %q", c.s, got)
		}
	}
	t.Setenv("MOE_FORCE_AGENT", "claude")
	if got := (State{}).AgentSummary(); got != "Default: stylesheet (this process forces claude)" {
		t.Errorf("forced %q", got)
	}
}

const (
	legacyPause = "serve-pause.json"
	legacyAgent = "agent-default.json"
)

func seedLegacy(t *testing.T, root string) {
	t.Helper()
	gittest.WriteAndCommit(t, root, legacyPause, "{\"revision\":3,\"expires_at\":\"2099-01-01T00:00:00Z\"}\n", "seed old pause")
	gittest.WriteAndCommit(t, root, legacyAgent, "{\"revision\":2,\"agent\":\"codex\",\"expires_at\":\"2099-01-01T00:00:00Z\"}\n", "seed old agent")
}

// The old expiring records are never read, and the first committed write
// deletes them in its own commit.
func TestLegacyRecordsIgnoredAndRemovedByFirstWrite(t *testing.T) {
	root := gittest.InitSeeded(t)
	seedLegacy(t, root)
	state, err := Read(root)
	if err != nil || state != (State{}) {
		t.Fatalf("legacy records read: %+v %v", state, err)
	}
	if err := Check(root); err != nil {
		t.Fatalf("legacy pause held admission: %v", err)
	}
	if _, err := SetAgent(root, "claude", nil); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Output(t, root, "show", "--name-status", "--format=", "HEAD"); got != "D\tagent-default.json\nA\toverrides.json\nD\tserve-pause.json" {
		t.Fatalf("first write commit:\n%s", got)
	}
	for _, p := range []string{legacyPause, legacyAgent} {
		if _, err := os.Stat(filepath.Join(root, p)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains: %v", p, err)
		}
	}
	if st := gittest.Output(t, root, "status", "--porcelain"); st != "" {
		t.Fatalf("residue:\n%s", st)
	}
	// Only one tracked: the other path is not named.
	root = gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, legacyPause, "{\"revision\":1}\n", "seed old pause")
	if _, err := SetRidesPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Output(t, root, "show", "--name-status", "--format=", "HEAD"); got != "A\toverrides.json\nD\tserve-pause.json" {
		t.Fatalf("one legacy file:\n%s", got)
	}
}

func failCommits(t *testing.T, root string) {
	t.Helper()
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
}

// A failed commit leaves the new record and both legacy records exactly as
// they were, in worktree and index.
func TestFailedCommitRestoresAllThreePaths(t *testing.T) {
	for _, initial := range []string{"missing", "tracked", "untracked"} {
		t.Run(initial, func(t *testing.T) {
			root := gittest.InitSeeded(t)
			seedLegacy(t, root)
			before := "{\"revision\":7,\"agent\":\"claude\"}\n"
			if initial != "missing" {
				if err := os.WriteFile(filepath.Join(root, FileName), []byte(before), 0o644); err != nil {
					t.Fatal(err)
				}
				if initial == "tracked" {
					gittest.Commit(t, root, "seed overrides")
				}
			}
			gittest.WriteAndCommit(t, root, "unrelated", "keep", "seed unrelated")
			if err := os.WriteFile(filepath.Join(root, "scratch"), []byte("keep too"), 0o644); err != nil {
				t.Fatal(err)
			}
			legacy := map[string]string{}
			for _, p := range []string{legacyPause, legacyAgent} {
				b, err := os.ReadFile(filepath.Join(root, p))
				if err != nil {
					t.Fatal(err)
				}
				legacy[p] = string(b)
			}
			failCommits(t, root)
			head := gittest.HeadSHA(t, root)
			index := gittest.Output(t, root, "ls-files", "-s")
			status := gittest.Output(t, root, "status", "--porcelain")
			_, err := SetRidesPaused(root, true, nil)
			if err == nil || !strings.Contains(err.Error(), "nothing recorded") {
				t.Fatalf("failure: %v", err)
			}
			if gittest.HeadSHA(t, root) != head || gittest.Output(t, root, "ls-files", "-s") != index || gittest.Output(t, root, "status", "--porcelain") != status {
				t.Fatal("HEAD/index/status changed")
			}
			body, e := os.ReadFile(filepath.Join(root, FileName))
			if initial == "missing" {
				if !errors.Is(e, os.ErrNotExist) {
					t.Fatalf("failed file remains: %q %v", body, e)
				}
			} else if e != nil || string(body) != before {
				t.Fatalf("record changed: %q %v", body, e)
			}
			for path, want := range legacy {
				b, e := os.ReadFile(filepath.Join(root, path))
				if e != nil || string(b) != want {
					t.Fatalf("%s changed: %q %v", path, b, e)
				}
			}
			for path, want := range map[string]string{"unrelated": "keep", "scratch": "keep too"} {
				b, e := os.ReadFile(filepath.Join(root, path))
				if e != nil || string(b) != want {
					t.Fatalf("%s changed", path)
				}
			}
			gittest.Run(t, root, "config", "--unset", "core.hooksPath")
			if _, err := SetRidesPaused(root, true, nil); err != nil {
				t.Fatalf("retry cannot enter: %v", err)
			}
		})
	}
}

func TestDirtyTreeAndInvalidBackendRefuse(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, "unrelated", "original", "seed")
	if err := os.WriteFile(filepath.Join(root, "unrelated"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	if _, err := SetRidesPaused(root, true, nil); err == nil {
		t.Fatal("accepted dirty tree")
	}
	if _, err := SetAgent(root, "codex", nil); err == nil {
		t.Fatal("accepted dirty tree")
	}
	if _, err := SetAgent(gittest.InitSeeded(t), "nope", nil); err == nil {
		t.Fatal("accepted unknown backend")
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("refusal committed")
	}
}

func TestConcurrentControls(t *testing.T) {
	// Two identical pauses: at least one succeeds, one commit.
	root := gittest.InitSeeded(t)
	var wg sync.WaitGroup
	outcomes := make(chan error, 2)
	for range 2 {
		wg.Go(func() { revision := 0; _, err := SetRidesPaused(root, true, &revision); outcomes <- err })
	}
	wg.Wait()
	close(outcomes)
	ok := false
	for err := range outcomes {
		ok = ok || err == nil
	}
	if !ok {
		t.Fatal("no writer succeeded")
	}
	if state, err := Read(root); err != nil || state.Revision != 1 {
		t.Fatalf("concurrent pauses: %+v %v", state, err)
	}
	// Two different agents from the same view: exactly one wins.
	root = gittest.InitSeeded(t)
	outcomes = make(chan error, 2)
	for _, name := range []string{"claude", "codex"} {
		wg.Go(func() { revision := 0; _, err := SetAgent(root, name, &revision); outcomes <- err })
	}
	wg.Wait()
	close(outcomes)
	successes := 0
	for err := range outcomes {
		if err == nil {
			successes++
		}
	}
	if state, err := Read(root); successes != 1 || err != nil || state.Revision != 1 {
		t.Fatalf("successes=%d state=%+v err=%v", successes, state, err)
	}
}

func TestStagingFailureRestoresUntrackedRecord(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, ".gitignore", FileName+"\n", "ignore setting to induce add failure")
	before := []byte("{\"revision\":8}\n")
	if err := os.WriteFile(filepath.Join(root, FileName), before, 0o644); err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	if _, err := SetAgent(root, "codex", nil); err == nil || !strings.Contains(err.Error(), "nothing recorded") {
		t.Fatalf("add failure: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(root, FileName))
	if err != nil || string(after) != string(before) || gittest.HeadSHA(t, root) != head || gittest.Output(t, root, "diff", "--cached") != "" {
		t.Fatal("add failure left effective/staged changes")
	}
}

func TestRollbackFailureIsReported(t *testing.T) {
	root := gittest.InitSeeded(t)
	hooks := t.TempDir()
	// Confined to the fixture: replacing our new file with a directory makes
	// restoring absence fail after the hook refuses the commit.
	body := "#!/bin/sh\nrm overrides.json\nmkdir overrides.json\ntouch overrides.json/keep\nexit 1\n"
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	if _, err := SetRidesPaused(root, true, nil); !errors.Is(err, ErrRollback) {
		t.Fatalf("rollback error hidden: %v", err)
	}
	if _, err := Read(root); err == nil {
		t.Fatal("rollback residue claimed configured state")
	}
}

// A real writer process keeps the lock while its commit hook exposes an
// uncommitted unpause. Admission must see the restored pause after rollback.
func TestAdmissionSerializesWithFailedUnpause(t *testing.T) {
	root := gittest.InitSeeded(t)
	if _, err := SetRidesPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	entered, release := filepath.Join(dir, "entered"), filepath.Join(dir, "release")
	hook := "#!/bin/sh\ntouch '" + entered + "'\ni=0\nwhile [ ! -e '" + release + "' ] && [ $i -lt 500 ]; do sleep 0.01; i=$((i+1)); done\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "pre-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", dir)
	cmd := exec.Command(os.Args[0], "-test.run=^TestFailedUnpauseWriterProcess$")
	cmd.Env = append(os.Environ(), "MOE_PAUSE_WRITER_ROOT="+root)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	joined := false
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o644)
		if !joined {
			_ = cmd.Wait()
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("writer did not reach commit hook")
		}
		time.Sleep(time.Millisecond)
	}
	state, err := Read(root)
	if err != nil || state.RidesPaused {
		t.Fatalf("fixture did not expose transient unpause: %+v %v", state, err)
	}
	// The writer stays blocked until this attempt has begun. A lock-free
	// admission would return nil from the transient record.
	timer := time.AfterFunc(150*time.Millisecond, func() { _ = os.WriteFile(release, nil, 0o644) })
	defer timer.Stop()
	if err := Check(root); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("admission saw uncommitted unpause: %v", err)
	}
	err = cmd.Wait()
	joined = true
	if err != nil {
		t.Fatalf("writer: %v %s", err, &output)
	}
	state, err = Read(root)
	if err != nil || !state.RidesPaused || state.Revision != 1 {
		t.Fatalf("rollback: %+v %v", state, err)
	}
}

func TestFailedUnpauseWriterProcess(t *testing.T) {
	root := os.Getenv("MOE_PAUSE_WRITER_ROOT")
	if root == "" {
		return
	}
	if _, err := SetRidesPaused(root, false, nil); err == nil || !strings.Contains(err.Error(), "nothing recorded") {
		t.Fatalf("expected commit refusal: %v", err)
	}
}

// A rebase stopped with a clean tree passes the dirty-tree check, and the
// path-limited commit would land on the rebase's detached HEAD for --abort to
// discard. It is refused instead, and the record is rolled back.
func TestSetRefusedDuringPausedRebase(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.Run(t, root, "checkout", "-q", "-b", "side")
	gittest.WriteAndCommit(t, root, "side.md", "side\n", "side")
	gittest.Run(t, root, "checkout", "-q", "main")
	gittest.WriteAndCommit(t, root, "main.md", "main\n", "main")
	gittest.Run(t, root, "checkout", "-q", "side")
	gittest.RunFails(t, root, "rebase", "--exec", "false", "main")
	head := gittest.HeadSHA(t, root)
	_, err := SetRidesPaused(root, true, nil)
	var p *git.PausedError
	if !errors.As(err, &p) || p.State != "rebase-merge" {
		t.Fatalf("Set = %v; want the paused-rebase error", err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("refused pause committed onto the rebase's HEAD")
	}
	if _, err := os.Stat(filepath.Join(root, FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused pause left its record: %v", err)
	}
	if st := gittest.Output(t, root, "status", "--porcelain"); st != "" {
		t.Fatalf("refused pause left residue:\n%s", st)
	}
	gittest.Run(t, root, "rebase", "--abort")
	if _, err := SetRidesPaused(root, true, nil); err != nil {
		t.Fatalf("Set after abort: %v", err)
	}
}
