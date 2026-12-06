package cli

import (
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
)

// TestServePagesAfterACommitReadOnlyTheNewRange drives the handler moe
// serve builds: once the run page, /input, the dash and the project hub
// are warm, a note landed through the input route costs the next loads no
// walk of the whole journal. Every `git log` they run is bounded by the
// new range or by -1, and none narrows a --grep with a pathspec.
func TestServePagesAfterACommitReadOnlyTheNewRange(t *testing.T) {
	root := seedChoreRootWith(t, "")
	if _, err := run.New(root, "moe", run.Options{ID: "slow", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# slow\n"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Add(root, "moe", "slow", "An earlier note."); err != nil {
		t.Fatal(err)
	}
	srv, err := serve.New(serveOptions(root, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	pages := []string{"/run/moe/slow", "/input", "/", "/projects/moe"}
	for _, p := range pages {
		if rr := do(t, h, "GET", p, nil); rr.Code != http.StatusOK {
			t.Fatalf("warm %s: %d %s", p, rr.Code, rr.Body.String())
		}
	}

	var mu sync.Mutex
	var logs [][]string
	previous := git.Hook
	t.Cleanup(func() { git.Hook = previous })
	git.Hook = func(_ string, args []string, _ time.Duration, _ error) {
		if len(args) > 0 && args[0] == "log" {
			mu.Lock()
			logs = append(logs, slices.Clone(args))
			mu.Unlock()
		}
	}
	old := gittest.HeadSHA(t, root)
	if rr := do(t, h, "POST", "/run/moe/slow/input", url.Values{"text": {"A new note."}}); rr.Code != http.StatusSeeOther {
		t.Fatalf("note returned %d: %s", rr.Code, rr.Body.String())
	}
	if gittest.HeadSHA(t, root) == old {
		t.Fatal("the note landed no commit")
	}
	mu.Lock()
	logs = nil
	mu.Unlock()
	for _, p := range pages {
		if rr := do(t, h, "GET", p, nil); rr.Code != http.StatusOK {
			t.Fatalf("after the commit %s: %d", p, rr.Code)
		}
	}
	git.Hook = previous
	mu.Lock()
	defer mu.Unlock()
	ranged := 0
	for _, args := range logs {
		bounded := slices.Contains(args, "-1") || slices.ContainsFunc(args, func(a string) bool {
			return strings.Contains(a, "..") && !strings.HasPrefix(a, "-")
		})
		if !bounded {
			t.Errorf("unbounded git log after a commit: %q", args)
		}
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--grep") }) && slices.Contains(args, "--") {
			t.Errorf("git log narrows a --grep with a pathspec: %q", args)
		}
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, old+"..") }) {
			ranged++
		}
	}
	if ranged == 0 {
		t.Errorf("no log read the new range from %s; logs: %q", git.ShortSHA(old), logs)
	}
	body := do(t, h, "GET", "/run/moe/slow", nil).Body.String()
	for _, want := range []string{"An earlier note.", "A new note."} {
		if !strings.Contains(body, want) {
			t.Errorf("run page lacks %q after the commit", want)
		}
	}
}
