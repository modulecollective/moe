package serve

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
)

// writeFile creates parent dirs and writes a browse-corpus file under
// the bureaucracy root.
func writeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
	return rr
}

func mustContain(t *testing.T, rr *httptest.ResponseRecorder, wants ...string) {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	out := rr.Body.String()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("body missing %q\n%s", w, out)
		}
	}
}

func TestLoreIndexAndEntry(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "lore/widget-thing.md",
		"---\ntitle: Widgets jam on Tuesdays\napplies-when: a widget is involved\n---\n\n# Widgets\n\nThe **body** of the lore.\n")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	idx := get(t, s, "/lore")
	mustContain(t, idx, "Widgets jam on Tuesdays", "a widget is involved", `href="/lore/widget-thing"`)

	entry := get(t, s, "/lore/widget-thing")
	mustContain(t, entry, "<h1>Widgets</h1>", "<strong>body</strong>", "Applies when a widget is involved")
	// Frontmatter must not leak into the rendered body.
	if strings.Contains(entry.Body.String(), "applies-when:") {
		t.Errorf("frontmatter leaked into body:\n%s", entry.Body.String())
	}
}

func TestLoreEntryRejectsBadName(t *testing.T) {
	root := t.TempDir()
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	for _, bad := range []string{"/lore/bad.name", "/lore/..%2fetc"} {
		if rr := get(t, s, bad); rr.Code != http.StatusNotFound {
			t.Errorf("GET %s: want 404, got %d", bad, rr.Code)
		}
	}
}

func TestProjectsIndexAndHub(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	seedProject(t, root, "beta")
	writeFile(t, root, "projects/alpha/digital-twin/architecture.md", "# Architecture\n\nshape.\n")
	writeFile(t, root, "projects/alpha/knowledge/index.md", "# alpha kb\n")
	writeFile(t, root, "projects/alpha/knowledge/topics/foo.md", "# Foo\n")

	gather := func(string) ([]dash.Row, int, int, []int, error) {
		return []dash.Row{
			{Project: "alpha", Run: "fix-1", Bucket: dash.BucketActiveRuns, RunningDoc: "build", When: time.Now()},
			{Project: "alpha", Run: "pulse-1", Bucket: dash.BucketActiveRuns, When: time.Now()},
			{Project: "alpha", Run: "tidy", Bucket: dash.BucketChores, When: time.Now()},
			{Project: "beta", Run: "old", Bucket: dash.BucketCompletedRuns, When: time.Now()},
		}, 2, 1, nil, nil
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, GatherDash: gather})

	idx := get(t, s, "/projects")
	mustContain(t, idx, `href="/projects/alpha"`, `href="/projects/beta"`, "1 topic", "1 twin doc")

	hub := get(t, s, "/projects/alpha")
	mustContain(t, hub,
		`href="/run/alpha/fix-1"`,
		`href="/chore/alpha/tidy"`,
		`href="/projects/alpha/knowledge"`,
		`href="/run/alpha/pulse-1"`,
	)
	// Library holds one row each for knowledge and the twin, each leading
	// to a landing page that lists its entries.
	library := htmlSection(t, hub.Body.String(), `<section id="library">`, "</section>")
	if !strings.Contains(library, `href="/projects/alpha/twin">Digital twin</a><span class="note">1 doc</span>`) || strings.Contains(library, "/twin/") {
		t.Errorf("library twin row:\n%s", library)
	}
	twinIndex := get(t, s, "/projects/alpha/twin")
	mustContain(t, twinIndex, "<h1>Digital twin</h1>", "1 doc", `href="/projects/alpha/twin/architecture"`)
	mustContain(t, get(t, s, "/projects/alpha/twin/architecture"), `href="/projects/alpha/twin">Digital twin</a>`)

	// A project with no knowledge/twin reads as empty-state, not broken.
	betaHub := get(t, s, "/projects/beta")
	mustContain(t, betaHub, "No knowledge or twin yet")
	mustContain(t, get(t, s, "/projects/beta/twin"), "No docs yet")
}

func TestProjectsIndexSettingsRoundTrip(t *testing.T) {
	root := gittest.Init(t)
	seedProject(t, root, "alpha") // legacy record with both settings absent
	writeFile(t, root, "projects/beta/project.json",
		`{"id":"beta","remote":"git@example.test:beta.git","mode":"paused","ship":"merge"}`)
	writeFile(t, root, "projects/alpha/digital-twin/architecture.md", "# Architecture\n")
	writeFile(t, root, "projects/alpha/knowledge/topics/foo.md", "# Foo\n")
	gittest.Commit(t, root, "seed projects")
	if err := project.EnsureRoot(root, ""); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Root: root, GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
		return []dash.Row{
			{Project: "alpha", Run: "fix", Bucket: dash.BucketActiveRuns},
			{Project: "alpha", Run: "old", Bucket: dash.BucketCompletedRuns},
			{Project: "alpha", Run: "tidy", Bucket: dash.BucketChores},
			{Project: "beta", Run: "other", Bucket: dash.BucketActiveRuns},
		}, 2, 2, nil, nil
	}})
	// The index shows each project's settings as values; the controls
	// live on the hub.
	body := getBody(t, s, "/projects")
	if strings.Contains(body, `action="/projects/`) {
		t.Fatalf("index renders a settings form:\n%s", body)
	}
	projectIndexRow(t, body, project.RootID, "0 runs · 0 chores · 0 topics · 0 twin docs")
	beta := projectIndexRow(t, body, "beta", "1 run · 0 chores · 0 topics · 0 twin docs")
	if !strings.Contains(beta, `title="Mode">Paused<`) || !strings.Contains(beta, `title="Ship">Merge<`) {
		t.Fatalf("beta values:\n%s", beta)
	}
	projectIndexRow(t, body, "alpha", "2 runs · 1 chore · 1 topic · 1 twin doc")

	// The root project's settings are fixed: one current segment each and
	// nothing to submit.
	cabinet := htmlSection(t, getBody(t, s, "/projects/"+project.RootID), `<div class="action-bar hub-settings" id="actions" data-live>`, "</div></div>")
	if strings.Contains(cabinet, `type="submit"`) || strings.Count(cabinet, `aria-pressed="true"`) != 2 {
		t.Fatalf("cabinet settings:\n%s", cabinet)
	}

	check := func(mode, ship string) map[string]url.Values {
		t.Helper()
		if got, err := project.ReadMode(root, "alpha"); err != nil || string(got) != mode {
			t.Fatalf("ReadMode = %q, %v, want %q", got, err, mode)
		}
		if got := project.ReadShip(root, "alpha"); string(got) != ship {
			t.Fatalf("ReadShip = %q, want %q", got, ship)
		}
		hub := getBody(t, s, "/projects/alpha")
		forms := map[string]url.Values{}
		for field, want := range map[string]string{"mode": mode, "ship": ship} {
			seg := htmlSection(t, hub, `<div class="setting-inline" id="project-`+field+`">`, "</form>")
			if strings.Count(seg, `aria-pressed="true"`) != 1 || !strings.Contains(seg, `aria-pressed="true" title="`+html.EscapeString(tip(want))+`">`) {
				t.Fatalf("%s current is not %s:\n%s", field, want, seg)
			}
			if !strings.Contains(seg, `action="/projects/alpha/`+field+`"`) {
				t.Fatalf("%s posts elsewhere:\n%s", field, seg)
			}
			m := regexp.MustCompile(`name="` + field + `" value="([a-z]+)"`).FindStringSubmatch(seg)
			if m == nil {
				t.Fatalf("%s has no other segment:\n%s", field, seg)
			}
			forms[field] = url.Values{field: {m[1]}}
		}
		return forms
	}
	forms := check("auto", "pr")
	for _, step := range []struct{ field, mode, ship string }{
		{"mode", "paused", "pr"},
		{"ship", "paused", "merge"},
		{"mode", "auto", "merge"},
		{"ship", "auto", "pr"},
	} {
		rec := postForm(t, s, "/projects/alpha/"+step.field, forms[step.field].Encode())
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/projects/alpha" {
			t.Fatalf("%s POST: status=%d location=%q body=%s", step.field, rec.Code, rec.Header().Get("Location"), rec.Body)
		}
		if step.field == "mode" && step.mode == "paused" {
			head := gittest.HeadSHA(t, root)
			replay := postForm(t, s, "/projects/alpha/mode", forms["mode"].Encode())
			if replay.Code != http.StatusSeeOther || gittest.HeadSHA(t, root) != head {
				t.Fatalf("repeat POST changed HEAD or failed: %d %s", replay.Code, replay.Body)
			}
		}
		forms = check(step.mode, step.ship)
	}
}

func projectIndexRow(t *testing.T, body, id, counts string) string {
	t.Helper()
	_, rest, found := strings.Cut(body, `href="/projects/`+id+`">`+id+"</a>")
	row, _, closed := strings.Cut(rest, "</li>")
	if !found || !closed || !strings.Contains(row, counts) {
		t.Fatalf("index missing project %s link and counts %q:\n%s", id, counts, body)
	}
	return row
}

// The hub's rows are the board snapshot's filtered to the project: one
// unscoped gather serves the nav and the hub, another project's rows never
// show, and an open session marks the hub live.
func TestProjectHubFiltersSnapshotRows(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	seedProject(t, root, "beta")
	var scopes []string
	gather := func(projectID string) ([]dash.Row, int, int, []int, error) {
		scopes = append(scopes, projectID)
		return []dash.Row{
			{Project: "alpha", Run: "fix-1", Bucket: dash.BucketActiveRuns, RunningDoc: "build", When: time.Now()},
			{Project: "beta", Run: "other-1", Bucket: dash.BucketActiveRuns, When: time.Now()},
		}, 2, 2, nil, nil
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, GatherDash: gather})
	hub := get(t, s, "/projects/alpha").Body.String()
	main := hub[strings.Index(hub, `<main`):]
	if !strings.Contains(main, "alpha/fix-1") || strings.Contains(main, "beta/other-1") {
		t.Errorf("hub rows not filtered to alpha:\n%s", main)
	}
	if !strings.Contains(main, `<span class="status-label">Live</span>`) {
		t.Error("hub with an open session is not marked live")
	}
	if len(scopes) != 1 || scopes[0] != "" {
		t.Errorf("gathers = %q, want one unscoped", scopes)
	}
}

func TestProjectHubUnknownProject404(t *testing.T) {
	root := t.TempDir()
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	if rr := get(t, s, "/projects/ghost"); rr.Code != http.StatusNotFound {
		t.Errorf("want 404, got %d", rr.Code)
	}
}

func TestProjectHubListsTwinDocsWithoutGitProvenance(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	writeFile(t, root, "projects/alpha/digital-twin/architecture.md", "# Architecture\n")

	oldHook := git.Hook
	t.Cleanup(func() { git.Hook = oldHook })
	var gitCalls [][]string
	git.Hook = func(_ string, args []string, _ time.Duration, _ error) {
		gitCalls = append(gitCalls, args)
	}

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	hub := get(t, s, "/projects/alpha")
	mustContain(t, hub, `<a href="/projects/alpha/twin">Digital twin</a><span class="note">1 doc</span>`)

	// What this pin protects is the history walk: provenance was a
	// `git log -1` per twin doc, so the hub's git cost grew with the
	// number of docs on it. The header cluster's ahead-count came later
	// and is deliberately not that shape — a fixed handful of local-ref
	// reads, the same ones the pusher's own two-second tick already
	// makes, and bounded whatever the project holds.
	for _, args := range gitCalls {
		if len(args) > 0 && args[0] == "log" {
			t.Fatalf("project hub walked history: git %v", args)
		}
	}
	if len(gitCalls) > 4 {
		t.Fatalf("project hub made %d git calls (%v), want only the ahead-count's fixed handful",
			len(gitCalls), gitCalls)
	}
}

func TestKnowledgeIndexRewritesTopicLinks(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	writeFile(t, root, "projects/alpha/knowledge/index.md",
		"# alpha kb\n\n- [Claude Code](topics/claude-code.md) — the CLI\n")
	writeFile(t, root, "projects/alpha/knowledge/topics/claude-code.md", "# Claude Code\n\nbody.\n")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	idx := get(t, s, "/projects/alpha/knowledge")
	mustContain(t, idx,
		`<a href="/projects/alpha/knowledge/claude-code">Claude Code</a>`,
		`href="/projects/alpha/knowledge/claude-code"`,
	)

	topic := get(t, s, "/projects/alpha/knowledge/claude-code")
	mustContain(t, topic, "<h1>Claude Code</h1>", "<p>body.</p>")
}

// The "all topics" listing is the source of truth for navigation: a topic
// absent from the curated index.md must still be reachable. The listing is
// built from os.ReadDir, not from index.md, and carries no per-topic git
// provenance (that badge lives on the topic detail page).
func TestKnowledgeIndexListsUnlinkedTopics(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	writeFile(t, root, "projects/alpha/knowledge/index.md", "# alpha kb\n\nno links here.\n")
	writeFile(t, root, "projects/alpha/knowledge/topics/orphan.md", "# Orphan\n\nbody.\n")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	idx := get(t, s, "/projects/alpha/knowledge")
	mustContain(t, idx, `<a class="slug" href="/projects/alpha/knowledge/orphan">orphan</a>`)
	if strings.Contains(idx.Body.String(), "updated ") {
		t.Errorf("index page should carry no per-topic git provenance, got:\n%s", idx.Body.String())
	}
}

func TestTwinDocRenders(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	writeFile(t, root, "projects/alpha/digital-twin/patterns.md", "# Patterns\n\nnamed patterns.\n")
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed twin\n\nMoE-Project: alpha\nMoE-Run: shape-twin")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	rr := get(t, s, "/projects/alpha/twin/patterns")
	mustContain(t, rr,
		"<h1>Patterns</h1>",
		"<p>named patterns.</p>",
		`<a href="/run/alpha/shape-twin">alpha/shape-twin</a>`,
	)
}

func TestBrowseMissingDocIs404(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	if rr := get(t, s, "/projects/alpha/twin/nonesuch"); rr.Code != http.StatusNotFound {
		t.Errorf("want 404, got %d", rr.Code)
	}
}

// TestBrowseWorksUnarmed: read-only views must not touch the spawn
// bucket — they render identically with Dynamic off.
func TestBrowseWorksUnarmed(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "lore/x.md", "# X\n\nbody.\n")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	mustContain(t, get(t, s, "/lore"), "lore")
	mustContain(t, get(t, s, "/lore/x"), "<h1>X</h1>")
}
