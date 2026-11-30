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
// receipt reads, use real Git. If supplied, subject selects a commit by its
// first message line.
func LoseCommitAcknowledgment(t *testing.T, subject ...string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	spent := filepath.Join(dir, "spent")
	body := "#!/bin/sh\n"
	if len(subject) != 0 {
		t.Cleanup(func() {
			if _, err := os.Stat(spent); err != nil {
				t.Errorf("did not lose the acknowledgement for %q: %v", subject[0], err)
			}
		})
		body += `if [ "$1" = commit ]; then
  message=
  previous=
  for arg in "$@"; do
    if [ "$previous" = "-m" ]; then message=$arg; break; fi
    previous=$arg
  done
  if [ "${message%%
*}" != ` + quote(subject[0]) + ` ]; then exec ` + quote(real) + ` "$@"; fi
fi
`
	}
	body += "if [ \"$1\" = commit ] && [ ! -e " + quote(spent) + " ]; then\n" +
		quote(real) + " \"$@\" || exit \"$?\"\n: > " + quote(spent) + "\nprintf '%s\\n' 'lost acknowledgment after ref update' >&2\nexit 73\nfi\nexec " + quote(real) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
