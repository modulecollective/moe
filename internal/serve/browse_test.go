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
	mustContain(t, entry, "<h1>Widgets</h1>", "<strong>body</strong>", "applies when: a widget is involved")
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
		`href="/projects/alpha/twin/architecture"`,
		`href="/run/alpha/pulse-1"`,
	)

	// A project with no knowledge/twin reads as empty-state, not broken.
	betaHub := get(t, s, "/projects/beta")
	mustContain(t, betaHub, "no knowledge base yet", "no twin yet")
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
	body := getBody(t, s, "/projects")
	cabinet := projectIndexRow(t, body, project.RootID, "0 runs · 0 chores · 0 topics · 0 twin docs")
	for _, page := range []string{cabinet, getBody(t, s, "/projects/"+project.RootID)} {
		if strings.Contains(page, `action="/projects/_cabinet/`) {
			t.Fatalf("cabinet offers a settings form:\n%s", page)
		}
		for _, value := range []string{"auto", "pr"} {
			if !strings.Contains(page, `aria-disabled="true">`+value+"</span>") {
				t.Fatalf("cabinet missing inert %s:\n%s", value, page)
			}
		}
	}

	checkRow := func(body, id, counts, mode, ship string) map[string]settingsForm {
		t.Helper()
		row := projectIndexRow(t, body, id, counts)
		if got, err := project.ReadMode(root, id); err != nil || string(got) != mode {
			t.Fatalf("ReadMode(%s) = %q, %v, want %q", id, got, err, mode)
		}
		if got := project.ReadShip(root, id); string(got) != ship {
			t.Fatalf("ReadShip(%s) = %q, want %q", id, got, ship)
		}
		return map[string]settingsForm{
			"mode": checkIndexSetting(t, row, id, "mode", mode),
			"ship": checkIndexSetting(t, row, id, "ship", ship),
		}
	}
	checkRows := func(body, mode, ship string) map[string]settingsForm {
		t.Helper()
		checkRow(body, "beta", "1 run · 0 chores · 0 topics · 0 twin docs", "paused", "merge")
		return checkRow(body, "alpha", "2 runs · 1 chore · 1 topic · 1 twin doc", mode, ship)
	}

	forms := checkRows(body, "auto", "pr")
	for _, step := range []struct{ field, mode, ship string }{
		{"mode", "paused", "pr"},
		{"ship", "paused", "merge"},
		{"mode", "auto", "merge"},
		{"ship", "auto", "pr"},
	} {
		form := forms[step.field]
		rec := postForm(t, s, form.path, form.fields.Encode())
		location := rec.Header().Get("Location")
		if rec.Code != http.StatusSeeOther || location != "/projects" {
			t.Fatalf("%s index POST: status=%d location=%q body=%s", step.field, rec.Code, location, rec.Body)
		}
		forms = checkRows(getBody(t, s, location), step.mode, step.ship)
		if step.field == "mode" && step.mode == "paused" {
			head := gittest.HeadSHA(t, root)
			replay := postForm(t, s, form.path, form.fields.Encode())
			if replay.Code != http.StatusSeeOther || replay.Header().Get("Location") != location || gittest.HeadSHA(t, root) != head {
				t.Fatalf("repeat POST changed HEAD or failed: %d %s", replay.Code, replay.Body)
			}
		}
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

var (
	indexSettingCurrent = regexp.MustCompile(`<span [^>]*title="([^"]+)" aria-disabled="true">([^<]+)</span>`)
	indexSettingForm    = regexp.MustCompile(`(?s)<form method="post" action="([^"]+)"[^>]*>(.*?)</form>`)
	indexSettingField   = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]+)">`)
)

type settingsForm struct {
	path   string
	fields url.Values
}

func checkIndexSetting(t *testing.T, row, id, field, selected string) settingsForm {
	t.Helper()
	label, first, second := "Mode", "paused", "auto"
	if field == "ship" {
		label, first, second = "Ship", "pr", "merge"
	}
	_, rest, found := strings.Cut(row, `role="group" aria-label="`+label+`">`)
	group, _, closed := strings.Cut(rest, "</div>")
	if !found || !closed || !strings.Contains(group, ">"+label+"</span>") {
		t.Fatalf("%s missing %s group or label:\n%s", id, label, row)
	}
	current := indexSettingCurrent.FindAllStringSubmatch(group, -1)
	form := indexSettingForm.FindAllStringSubmatch(group, -1)
	if len(current) != 1 || len(form) != 1 || strings.Count(group, "<button ") != 1 {
		t.Fatalf("%s %s needs one inert choice and one submit form:\n%s", id, label, group)
	}
	if current[0][2] != selected {
		t.Fatalf("%s %s renders %q as current, want %q", id, label, current[0][2], selected)
	}
	alternative := first
	if selected == first {
		alternative = second
	}
	if (strings.Index(group, current[0][0]) < strings.Index(group, form[0][0])) != (selected == first) {
		t.Errorf("%s %s choices out of order:\n%s", id, label, group)
	}
	path := form[0][1]
	fields := url.Values{}
	for _, input := range indexSettingField.FindAllStringSubmatch(form[0][2], -1) {
		fields.Add(input[1], input[2])
	}
	button := `type="submit" title="` + html.EscapeString(tip(alternative)) + `">` + alternative + "</button>"
	if path != "/projects/"+id+"/"+field || fields.Encode() != (url.Values{field: {alternative}, "from": {"projects"}}).Encode() ||
		html.UnescapeString(current[0][1]) != tip(selected) || !strings.Contains(form[0][2], button) {
		t.Fatalf("%s %s choices have wrong actions, fields or titles:\n%s", id, label, group)
	}
	return settingsForm{path: path, fields: fields}
}

// TestProjectHubRendersBannerArt pins requirement 2: the project hub
// gathers scoped to its own project (the projectID reaches GatherDash)
// and draws the project-scoped histogram under the header, its star
// reading this project's liveness.
func TestProjectHubRendersBannerArt(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")

	counts := make([]int, dash.HistDays)
	counts[dash.HistDays-1] = 7
	var gotProject string
	gather := func(projectID string) ([]dash.Row, int, int, []int, error) {
		gotProject = projectID
		return []dash.Row{
			{Project: "alpha", Run: "fix-1", Bucket: dash.BucketActiveRuns, RunningDoc: "build", When: time.Now()},
		}, 1, 1, counts, nil
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, GatherDash: gather})

	hub := get(t, s, "/projects/alpha")
	mustContain(t, hub,
		`class="banner-art"`,      // histogram <pre>
		`<span class="art-mid">`,  // glyphs banded, not flat-tinted
		`<span class="art-star">`, // the project's open session
	)
	// The caption's words land in separate band spans; strip the markup to
	// assert the text a reader sees.
	for _, want := range []string{
		"activity · last 60 days", // the histogram caption
		"peak 7 runs/day",         // scaled to the project's window
	} {
		if !strings.Contains(artText(hub.Body.String()), want) {
			t.Errorf("hub art missing %q\n%s", want, hub.Body.String())
		}
	}
	if gotProject != "alpha" {
		t.Errorf("GatherDash got projectID %q, want \"alpha\"", gotProject)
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
	mustContain(t, hub, `<a class="slug" href="/projects/alpha/twin/architecture">architecture</a>`)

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
