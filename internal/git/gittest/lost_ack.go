package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// LoseCommitAcknowledgment installs a Git shim that performs the next successful
// commit, then reports failure after the real ref update. Later calls, including
// receipt reads, use real Git. It spends no repository's commit hook seam.
func LoseCommitAcknowledgment(t *testing.T) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	body := "#!/bin/sh\nif [ \"$1\" = commit ] && [ ! -e " + quote(filepath.Join(dir, "spent")) + " ]; then\n" +
		quote(real) + " \"$@\" || exit \"$?\"\n: > " + quote(filepath.Join(dir, "spent")) + "\nprintf '%s\\n' 'lost acknowledgment after ref update' >&2\nexit 73\nfi\nexec " + quote(real) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
