package push

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/sync"
)

// fakeGH puts a shell-script gh first on PATH.
func fakeGH(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell shim gh only works on unix-y OSes")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestPRCallsTimeOut: a stalled GitHub must not hang an unattended push.
// Both PR-route gh calls come back at sync.GH's budget with an error
// openPRPath can recognise as a timeout.
func TestPRCallsTimeOut(t *testing.T) {
	// exec so the shell is the sleeping process and the kill lands on it.
	fakeGH(t, "#!/bin/sh\nexec sleep 10\n")
	prev := sync.GHTimeout
	sync.GHTimeout = 300 * time.Millisecond
	t.Cleanup(func() { sync.GHTimeout = prev })

	calls := map[string]func() error{
		"gh pr list": func() error {
			_, _, err := FindOpenPR("owner/repo", "moe/run")
			return err
		},
		"gh pr create": func() error {
			_, err := CreatePR(context.Background(), "owner/repo", "moe/run", "main", "run", "/dev/null")
			return err
		},
	}
	for name, call := range calls {
		start := time.Now()
		err := call()
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: err = %v, want one wrapping context.DeadlineExceeded", name, err)
		}
		if !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "timed out") {
			t.Errorf("%s: err = %q, want the call and a timeout named", name, err)
		}
		if elapsed > 5*time.Second {
			t.Errorf("%s returned after %s, want near the 300ms budget", name, elapsed)
		}
	}
}

// TestCreatePRFailureCarriesGHStderr: gh's stderr is no longer streamed
// live, so an auth or permission failure must arrive in the error text.
func TestCreatePRFailureCarriesGHStderr(t *testing.T) {
	fakeGH(t, "#!/bin/sh\necho 'HTTP 403: Resource not accessible' >&2\nexit 1\n")
	_, err := CreatePR(context.Background(), "owner/repo", "moe/run", "main", "run", "/dev/null")
	if err == nil || !strings.Contains(err.Error(), "HTTP 403: Resource not accessible") {
		t.Fatalf("err = %v, want gh's stderr in it", err)
	}
	if !strings.HasPrefix(err.Error(), "push: gh pr create") {
		t.Errorf("err = %q, want the push: prefix and the call named", err)
	}
}

// TestCreatePRReturnsURL: the stdout scan survives the move to sync.GH.
func TestCreatePRReturnsURL(t *testing.T) {
	fakeGH(t, "#!/bin/sh\necho 'Creating pull request' >&2\necho 'https://github.com/owner/repo/pull/5'\n")
	url, err := CreatePR(context.Background(), "owner/repo", "moe/run", "main", "run", "/dev/null")
	if err != nil || url != "https://github.com/owner/repo/pull/5" {
		t.Fatalf("CreatePR = %q, %v", url, err)
	}
}
