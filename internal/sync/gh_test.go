package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestGHTimesOut pins the bound: a gh that never answers comes back as
// an error the reconcile walk can key on, near the budget rather than
// when gh gives up.
func TestGHTimesOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell shim gh only works on unix-y OSes")
	}
	dir := t.TempDir()
	// exec so the shell is the sleeping process and the kill lands on it.
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nexec sleep 10\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	prev := GHTimeout
	GHTimeout = 300 * time.Millisecond
	t.Cleanup(func() { GHTimeout = prev })

	start := time.Now()
	_, err := GH("pr", "view", "https://github.com/o/r/pull/1")
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want one wrapping context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "gh pr view") {
		t.Errorf("err = %q, want the call and a timeout named", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("GH returned after %s, want near the 300ms budget", elapsed)
	}
}

// TestGHKeepsStderrOutOfStdout: chatter on stderr must not reach a JSON
// parse, and a failure carries it in the error text — where
// DeleteRemoteBranch looks for GitHub's 422.
func TestGHKeepsStderrOutOfStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell shim gh only works on unix-y OSes")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
echo "a notice" >&2
if [ "$1" = "api" ]; then
  echo "gh: Reference does not exist (HTTP 422)" >&2
  exit 1
fi
echo '{"state":"OPEN"}'
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	s, err := PRStateOf("https://github.com/o/r/pull/1")
	if err != nil || s.State != "OPEN" {
		t.Fatalf("PRStateOf = %+v, %v; want OPEN with stderr ignored", s, err)
	}
	if err := DeleteRemoteBranch("o/r", "moe/x"); err != nil {
		t.Fatalf("DeleteRemoteBranch on a 422 = %v, want nil", err)
	}
}
