package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
)

// TestPushPRCreateTimeoutRecoversOnRerun pins the claim that a short
// budget on the mutating `gh pr create` is safe: the timed-out push
// fails without a record and says a re-run is safe, and the re-run —
// whose `gh pr list` now finds the PR GitHub opened before the kill —
// takes the existing-PR arm and records it.
func TestPushPRCreateTimeoutRecoversOnRerun(t *testing.T) {
	f := newPRRecordFixture(t)
	defer withRideMode(rideNone)()
	shortenGHTimeout(t)

	// Shadow the fixture's gh: no open PR yet, and a create that stalls.
	dir := t.TempDir()
	gittest.WriteFile(t, filepath.Join(dir, "gh"), fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = "pr" ] && [ "$2" = "list" ]; then
  echo '[]'
  exit 0
fi
if [ "$1" = "pr" ] && [ "$2" = "create" ]; then
  exec sleep 10
fi
echo "fake gh: unsupported invocation: $*" >&2
exit 2
`, f.ghLog))
	if err := os.Chmod(filepath.Join(dir, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	basePath := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+basePath)

	ref := f.projectID + "/" + f.runID
	_, stderr, code := f.runInRoot("sdlc", "push", "--pr", ref)
	if code != 1 {
		t.Fatalf("timed-out create: exit=%d, want 1\nstderr=%s", code, stderr)
	}
	for _, want := range []string{
		"gh pr create",
		"timed out after",
		"the PR may have been opened anyway",
		"`moe sdlc push --pr " + ref + "`",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr)
		}
	}
	if got := push.TrailerValue(f.root, f.projectID, f.runID, "MoE-PR"); got != "" {
		t.Fatalf("timed-out create recorded MoE-PR %q", got)
	}
	if md := f.reloadRun(); md.Status == run.StatusPushed {
		t.Fatalf("timed-out create flipped the run to %s", md.Status)
	}

	// GitHub opened the PR anyway: drop the shadow so the fixture's gh,
	// whose `pr list` returns the URL, answers the re-run.
	t.Setenv("PATH", basePath)
	stdout, stderr, code := f.runInRoot("sdlc", "push", "--pr", ref)
	if code != 0 {
		t.Fatalf("re-run: exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "existing PR: "+f.url) {
		t.Errorf("re-run stdout missing the existing-PR arm:\n%s", stdout)
	}
	if got := push.TrailerValue(f.root, f.projectID, f.runID, "MoE-PR"); got != f.url {
		t.Fatalf("re-run MoE-PR = %q, want %q", got, f.url)
	}
	if strings.Count(f.ghCalls(t), "pr create") != 1 {
		t.Errorf("want exactly one pr create across both pushes:\n%s", f.ghCalls(t))
	}
}
