package cli

import (
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// Real definitions and journal timestamps exercise the gatherer's due filter,
// including time-only transitions through the HEAD-keyed journal/edit caches.
func TestRegisteredChoresGatherUIAndHTTP(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	root := newMoeHome(t)
	trailerstest.SeedProject(t, root, "alpha")
	trailerstest.SeedProject(t, root, "beta")
	parkedRun(t, root, "alpha", "parked", "# Parked\n")
	now := time.Now().UTC().Truncate(time.Second)
	atTime(t, now.Add(-8*time.Hour), func() {
		if _, err := run.New(root, "alpha", run.Options{
			ID: "linked", Workflow: "sdlc", Trailers: trailers.Block{Chore: "alpha/linked"},
		}); err != nil {
			t.Fatal(err)
		}
	})
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	criterion := "landed <artifact> changes docs with a full unabridged criterion"
	prompt := "# Full authored prompt\n\nInspect everything.\x1b[2J\n" + strings.Repeat("More maintenance detail.\n", 60) + "Final prompt line.\n"
	defs := map[string]string{
		"judged":  `{"when":"` + criterion + `"}`,
		"due":     `{"cadence":"1d"}`,
		"idle":    `{"cadence":"1d","cooldown":"2h","trigger":"*.go"}`,
		"cooling": `{"cadence":"1d","cooldown":"12h"}`,
		"expired": `{"when":"check the landed work","cooldown":"2h"}`,
		"linked":  `{"when":"check linked work","cooldown":"12h"}`,
	}
	for name, def := range defs {
		write("projects/alpha/chores/"+name+"/chore.json", def)
		write("projects/alpha/chores/"+name+"/prompt.md", prompt)
	}
	write("projects/beta/chores/other/chore.json", `{"when":"other project"}`)
	gittest.Run(t, root, "add", "-A")
	stamp := now.Add(-48 * time.Hour).Format(time.RFC3339)
	gittest.RunWithEnv(t, root, []string{"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp}, "commit", "-m", "register chores")
	for _, name := range []string{"idle", "cooling", "expired", "linked"} {
		trailerstest.CommitTrailer(t, root, "skip chore", "MoE-Chore-Skipped: alpha/"+name, now.Add(-6*time.Hour))
	}
	before := gittest.HeadSHA(t, root)
	// Any accidentally launched agent fails visibly without spending a session.
	bin := t.TempDir()
	marker := filepath.Join(bin, "called")
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 91\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gather := func(at time.Time, filter dashFilter) dashSnapshot {
		t.Helper()
		s, err := gatherDashSnapshot(root, at, filter)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	snap := gather(now, dashFilter{})
	// The chore-opened run is open, off the docket and unstarted: Backlog,
	// like the parked one, so no project has top-section work.
	if n := len(bucketRows(snap, dash.BucketChores)); n != 7 || snap.ActiveProjects != 0 {
		t.Fatalf("snapshot chores=%d active=%d", n, snap.ActiveProjects)
	}
	wantStates := map[string]string{"judged": "judged — review decides", "due": "due — ", "idle": "not due", "cooling": "cooling down until ", "expired": "judged — review decides", "linked": "open run alpha/linked"}
	var choreOrder []string
	for _, r := range snap.Rows {
		if r.Bucket != dash.BucketChores {
			continue
		}
		choreOrder = append(choreOrder, r.Project+"/"+r.Run)
		if r.Control != "" {
			t.Fatalf("chore inherited run overlay: %+v", r)
		}
		if r.Project == "alpha" && !strings.HasPrefix(r.Note, wantStates[r.Run]) {
			t.Fatalf("state %s: %s", r.Run, r.Note)
		}
	}
	if len(choreOrder) != 7 || choreOrder[0] != "alpha/due" || !slices.IsSorted(choreOrder[1:]) {
		t.Fatalf("order=%v", choreOrder)
	}
	if dash.Live(snap.Rows) {
		t.Fatal("no open session, yet the board reads live")
	}
	for _, f := range []dashFilter{{ProjectFilter: "alpha"}, {WorkflowFilter: "sdlc"}} {
		s := gather(now, f)
		for _, r := range s.Rows {
			if f.ProjectFilter != "" && r.Project != "alpha" || f.WorkflowFilter != "" && r.Bucket == dash.BucketChores {
				t.Fatalf("filter %+v: %+v", f, r)
			}
		}
		if n := len(bucketRows(s, dash.BucketChores)); f.ProjectFilter != "" && n != 6 || f.WorkflowFilter != "" && n != 0 {
			t.Fatalf("filtered states %+v", f)
		}
	}
	alpha := gather(now, dashFilter{ProjectFilter: "alpha"})
	if n, b := len(bucketRows(alpha, dash.BucketChores)), len(bucketRows(alpha, dash.BucketBacklog)); n != 6 || b != 2 {
		t.Fatalf("alpha board chores=%d backlog=%d", n, b)
	}
	row, ok, err := gatherRunRow(root, "alpha", "linked", now)
	if err != nil || !ok || row.Bucket == dash.BucketChores {
		t.Fatalf("run lookup: %+v %v %v", row, ok, err)
	}
	choreNote := func(at time.Time, name string) string {
		t.Helper()
		for _, r := range bucketRows(gather(at, dashFilter{ProjectFilter: "alpha"}), dash.BucketChores) {
			if r.Run == name {
				return r.Note
			}
		}
		t.Fatalf("no chore row %s at %s", name, at)
		return ""
	}
	if note := choreNote(now, "linked"); !strings.HasPrefix(note, "open run alpha/linked") {
		t.Fatalf("linked chore note %q", note)
	}
	for _, advance := range []struct {
		d     time.Duration
		state string
	}{{6 * time.Hour, "not due"}, {18 * time.Hour, "due — cadence"}} {
		if note := choreNote(now.Add(advance.d), "cooling"); !strings.HasPrefix(note, advance.state) {
			t.Fatalf("time-only transition %s: %q", advance.d, note)
		}
	}
	// Use the same callbacks as moe serve, including its real GatherChore and
	// gatherRunRow paths; no listener or heartbeat is started.
	s, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	request := func(path string) string {
		t.Helper()
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}
	// The board lists no registrations; each project hub does, above its
	// runs.
	if body := request("/"); strings.Contains(body, `<section id="chores"`) || strings.Contains(body, `href="/chore/`) {
		t.Fatal("the board should not list chores")
	}
	for _, path := range []string{"/projects/alpha"} {
		body := request(path)
		for _, want := range []string{`href="/chore/alpha/judged"`, `href="/chore/alpha/cooling"`, `href="/chore/alpha/linked"`, `href="/run/alpha/linked"`, "judged — review decides", "cooling down until", "open run alpha/linked"} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s missing %q", path, want)
			}
		}
		if !(strings.Index(body, `<section id="intents"`) < strings.Index(body, `<section id="chores"`) && strings.Index(body, `<section id="chores"`) < strings.Index(body, `<section id="active"`) && strings.Index(body, `<section id="active"`) < strings.Index(body, `<section id="backlog"`)) {
			t.Fatalf("%s section order", path)
		}
		if !strings.Contains(body, html.EscapeString(criterion)) || strings.Contains(body, "landed <artifact>") {
			t.Fatalf("%s criterion escaping", path)
		}
		if strings.Contains(body, `href="/chore/beta/other"`) {
			t.Fatal("unfiltered hub")
		}
	}
	if body := request("/projects"); !strings.Contains(body, "6 chores") {
		t.Fatal("project count misses non-due chores")
	}
	for _, name := range []string{"judged", "cooling", "linked"} {
		body := request("/chore/alpha/" + name)
		// "open now" is offered exactly when no run is open; it is a form
		// post, so rendering it opens nothing (HEAD is checked below).
		if !strings.Contains(body, "Full authored prompt") || strings.Contains(body, "/open\"") != (name != "linked") {
			t.Fatalf("detail %s", name)
		}
		if name == "judged" && !strings.Contains(body, html.EscapeString(criterion)) {
			t.Fatal("judged criterion missing")
		}
		if name == "linked" && !strings.Contains(body, `href="/run/alpha/linked"`) {
			t.Fatal("linked navigation missing")
		}
	}
	request("/run/alpha/linked")
	if gittest.HeadSHA(t, root) != before {
		t.Fatal("read paths changed journal HEAD")
	}
	mds, err := run.Scan(root)
	if err != nil || len(mds) != 2 {
		t.Fatalf("read paths opened runs: %d %v", len(mds), err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("read paths invoked an agent")
	}
}

// Registrations precede completed rows, so a same-name lookup must skip them.
func TestGatherRunRowSkipsSameNameChore(t *testing.T) {
	root := newMoeHome(t)
	trailerstest.SeedRun(t, root, "alpha", "same", "sdlc", run.StatusMerged)
	gittest.WriteAndCommit(t, root, "projects/alpha/chores/same/chore.json", `{"when":"inspect changes"}`, "register same-name chore")
	row, found, err := gatherRunRow(root, "alpha", "same", time.Now())
	if err != nil || !found || row.Bucket != dash.BucketCompletedRuns {
		t.Fatalf("row=%+v found=%v err=%v", row, found, err)
	}
}
