//go:build unix

package codex

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
)

// TestExecuteOneShotDrainsAllProgress is the drain-before-Wait
// regression for codex: the fake CLI emits thread.started plus a burst
// of command_execution items and exits 0 immediately, so the child is
// reaped while the pipe still holds buffered events. Under the fix every
// line lands and the sid comes back; under the old order the tail of the
// burst — sometimes thread.started itself — is dropped on reap.
func TestExecuteOneShotDrainsAllProgress(t *testing.T) {
	const sid = "019e28c3-feb5-7291-aafb-12a7071a8fdb"
	const burst = 200
	script := "#!/bin/sh\n" +
		`printf '%s\n' '{"type":"thread.started","thread_id":"` + sid + `"}'` + "\n" +
		"i=0\n" +
		"while [ $i -lt " + strconv.Itoa(burst) + " ]; do\n" +
		`  printf '%s\n' '{"type":"item.started","item":{"id":"c","type":"command_execution","command":"echo hi"}}'` + "\n" +
		"  i=$((i+1))\n" +
		"done\n"
	agenttest.FakeOnPath(t, "codex", script)

	// Stdout and Stderr must be distinct writers: the progress reader
	// writes to Stdout while exec's stderr copier writes to Stderr, so
	// aliasing them races the same buffer.
	var out, errBuf bytes.Buffer
	gotSid, err := Agent{}.ExecuteOneShot(agent.OneShotRequest{
		Root:       t.TempDir(),
		UserPrompt: "go",
		Timeout:    30 * time.Second,
		Stdout:     &out,
		Stderr:     &errBuf,
	})
	if err != nil {
		t.Fatalf("ExecuteOneShot: %v", err)
	}
	if gotSid != sid {
		t.Errorf("sid = %q, want %q", gotSid, sid)
	}
	if n := strings.Count(out.String(), "> bash: echo hi"); n != burst {
		t.Errorf("progress lines = %d, want %d (buffered events dropped on reap)", n, burst)
	}
}

// TestExecuteOneShotDeadlineKillsProcessGroup is the timeout fix for
// codex: the fake CLI backgrounds a grandchild that inherits stdout and
// never exits, so a leader-only SIGKILL would leave it holding the pipe
// (drain hangs) and running (writing into the sandbox after the turn).
// procgroup.Isolate's group-wide kill must take the grandchild too.
func TestExecuteOneShotDeadlineKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	script := "#!/bin/sh\n" +
		`printf '%s\n' '{"type":"thread.started","thread_id":"x"}'` + "\n" +
		"sleep 300 &\n" +
		"echo $! > " + pidFile + "\n" +
		"wait\n"
	agenttest.FakeOnPath(t, "codex", script)

	start := time.Now()
	_, err := Agent{}.ExecuteOneShot(agent.OneShotRequest{
		Root:       t.TempDir(),
		UserPrompt: "go",
		Timeout:    500 * time.Millisecond,
		Stdout:     io.Discard,
		Stderr:     io.Discard,
	})
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("ExecuteOneShot ran %s — the group kill didn't unblock the drain", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "codex: exec timed out") {
		t.Fatalf("err = %v, want a codex timeout error", err)
	}
	// Typed, carrying the cap: the stage commit reads the duration back
	// off this error to stamp MoE-Timed-Out.
	var toErr *agent.TimeoutError
	if !errors.As(err, &toErr) {
		t.Fatalf("err = %v (%T), want *agent.TimeoutError", err, err)
	}
	if toErr.Timeout != 500*time.Millisecond {
		t.Errorf("TimeoutError.Timeout = %s, want the request's 500ms cap", toErr.Timeout)
	}

	pid := agenttest.ReadPID(t, pidFile)
	if !agenttest.ProcessGoneWithin(pid, 5*time.Second) {
		t.Errorf("grandchild pid %d survived the deadline — group kill missed it", pid)
	}
}
