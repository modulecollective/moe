// Package agenttest provides test fixture helpers for driving the agent
// CLIs: a fake executable on PATH that stands in for `claude` or
// `codex`, and the pid plumbing the process-group tests use to watch
// what that fake leaves behind. Helpers take *testing.T and fail the
// test on error.
package agenttest

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// FakeOnPath writes script as an executable named name into a fresh dir
// and prepends that dir to PATH, so a LookPath(name) resolves to it.
func FakeOnPath(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// ReadPID reads a pid the fake CLI wrote to path, retrying briefly since
// the shell writes it asynchronously after backgrounding the grandchild.
func ReadPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild pid file never appeared: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
