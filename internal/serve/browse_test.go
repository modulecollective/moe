package serve

import (
	"html"
	"maps"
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

func TestLoreSearchIndexAndEntry(t *testing.T) {
	const entry = "---\ntitle: Anemone tide\napplies-when: checking the shore\ndiscovered-in: a beach survey\n---\n\n# Tide notes\n\nThe **body** of the lore.\n"
	for _, tc := range []struct {
		name string
		eol  string
	}{
		{"LF", "\n"},
		{"CRLF", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			gittest.InitAt(t, root)
			gittest.WriteAndCommit(t, root, "lore/beach.md", strings.ReplaceAll(entry, "\n", tc.eol), "seed lore")
			s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

			// "anemone" occurs only in the title.
			mustContain(t, get(t, s, "/search?q=anemone"),
				`<li class="row"><a class="slug" href="/lore/beach">beach</a><span class="note">Anemone tide</span></li>`)
			mustContain(t, get(t, s, "/search?q=anemone&fragment=1"),
				`<a role="option" href="/lore/beach" aria-selected="false"><span class="badge">Lore</span><span class="hit-text">beach <span class="muted">Anemone tide</span></span></a>`)
			mustContain(t, get(t, s, "/lore"),
				`<li class="row"><a href="/lore/beach">Anemone tide</a><span class="note">checking the shore</span></li>`)

			page := getBody(t, s, "/lore/beach")
			header := htmlSection(t, page, `<header class="page-head">`, "</header>")
			assertInOrder(t, "entry header", header, "<h1>Anemone tide</h1>", "Applies when checking the shore")
			article := htmlSection(t, page, `<article class="prose">`, "</article>")
			assertInOrder(t, "entry article", article, `<h1 id="user-content-tide-notes">Tide notes</h1>`, "<strong>body</strong>")
			if strings.Contains(article, "discovered-in") {
				t.Errorf("frontmatter leaked into article: %s", article)
			}
		})
	}
}

func TestLoreEntryUnterminatedFrontmatter(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "lore/beach.md", "---\ntitle: Anemone tide\n---draft\n\n# Tide notes\n")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	mustContain(t, get(t, s, "/search?q=anemone"), "Nothing matches")
	mustContain(t, get(t, s, "/lore"), `<a href="/lore/beach">beach</a>`)
	page := getBody(t, s, "/lore/beach")
	header := htmlSection(t, page, `<header class="page-head">`, "</header>")
	if !strings.Contains(header, "<h1>beach</h1>") {
		t.Errorf("entry header missing fallback title: %s", header)
	}
	article := htmlSection(t, page, `<article class="prose">`, "</article>")
	assertInOrder(t, "entry article", article, "title: Anemone tide", "---draft", `<h1 id="user-content-tide-notes">Tide notes</h1>`)
}

func TestSplitFrontmatter(t *testing.T) {
	const crlfBody = "\r\n# Body\r\n\r\ntext\r\n"
	const mixedBody = "\n# Body\r\ntext\n"
	const plain = "# Body\r\n---\r\ntitle: in the body\r\n---\r\n"
	const unclosed = "---\ntitle: discarded\r\n---draft\n\n# Body\r\n"
	const bareCR = "---\ntitle: discarded\n---\r"

	for _, tc := range []struct {
		name  string
		src   string
		front map[string]string
		body  string
	}{
		{"LF opener, CRLF closer", "---\ntitle: \"Low tide\"\r\n---\r\n\n" + crlfBody,
			map[string]string{"title": "Low tide"}, crlfBody},
		{"CRLF opener, LF closer", "---\r\n---draft\r\ntitle: 'High tide'\n---\n\r\n" + mixedBody,
			map[string]string{"title": "High tide"}, mixedBody},
		{"no separator", "---\r\ntitle: Low tide\n---\r\n \r\n# Body\r\n",
			map[string]string{"title": "Low tide"}, " \r\n# Body\r\n"},
		{"closing fence at EOF", "---\r\ntitle: Low tide\r\n---", map[string]string{"title": "Low tide"}, ""},
		{"empty block", "---\n---\n# Body\n", nil, "# Body\n"},
		{"plain Markdown", plain, nil, plain},
		{"unterminated block", unclosed, nil, unclosed},
		{"bare CR at EOF", bareCR, nil, bareCR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			front, body := splitFrontmatter(tc.src)
			if !maps.Equal(front, tc.front) || body != tc.body {
				t.Errorf("splitFrontmatter(%q) = %v, %q; want %v, %q", tc.src, front, body, tc.front, tc.body)
			}
		})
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
	seedProject(t, root, "alpha") // legacy record with ship absent
	writeFile(t, root, "projects/beta/project.json",
		`{"id":"beta","remote":"git@example.test:beta.git","mode":"paused","ship":"merge"}`)
	// A bureaucracy from before the root project was retired still holds it.
	writeFile(t, root, "projects/_cabinet/project.json", `{"id":"_cabinet"}`)
	writeFile(t, root, "projects/alpha/digital-twin/architecture.md", "# Architecture\n")
	writeFile(t, root, "projects/alpha/knowledge/topics/foo.md", "# Foo\n")
	gittest.Commit(t, root, "seed projects")
	s := newTestServer(t, Options{Root: root, GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
		return []dash.Row{
			{Project: "alpha", Run: "fix", Bucket: dash.BucketActiveRuns},
			{Project: "alpha", Run: "steady", Bucket: dash.BucketIntents},
			{Project: "alpha", Run: "aim", Bucket: dash.BucketIntents},
			{Project: "alpha", Run: "tidy", Bucket: dash.BucketChores},
			{Project: "alpha", Run: "spark", Bucket: dash.BucketBacklog},
			{Project: "alpha", Run: "old", Bucket: dash.BucketCompletedRuns},
			{Project: "beta", Run: "other", Bucket: dash.BucketActiveRuns},
			{Project: "beta", Run: "goal", Bucket: dash.BucketIntents},
		}, 2, 2, nil, nil
	}})
	// The index shows each project's settings as values; the controls
	// live on the hub. A retired mode in project.json shows nowhere.
	body := getBody(t, s, "/projects")
	if strings.Contains(body, `action="/projects/`) {
		t.Fatalf("index renders a settings form:\n%s", body)
	}
	if strings.Contains(body, "_cabinet") || strings.Contains(body, "Paused") {
		t.Fatalf("index shows the retired root project or mode:\n%s", body)
	}
	beta := projectIndexRow(t, body, "beta", "1 run · 1 intent · 0 chores · 0 topics · 0 twin docs")
	if !strings.Contains(beta, `title="Ship">Merge<`) {
		t.Fatalf("beta values:\n%s", beta)
	}
	// Intents count apart and no longer inflate the run count.
	projectIndexRow(t, body, "alpha", "3 runs · 2 intents · 1 chore · 1 topic · 1 twin doc")
	if rr := get(t, s, "/projects/_cabinet"); rr.Code != http.StatusNotFound {
		t.Fatalf("/projects/_cabinet = %d, want 404", rr.Code)
	}
	if rr := postForm(t, s, "/projects/alpha/mode", "mode=paused"); rr.Code != http.StatusNotFound && rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /projects/alpha/mode = %d, want the route gone", rr.Code)
	}

	check := func(ship string) url.Values {
		t.Helper()
		if got := project.ReadShip(root, "alpha"); string(got) != ship {
			t.Fatalf("ReadShip = %q, want %q", got, ship)
		}
		hub := getBody(t, s, "/projects/alpha")
		if strings.Contains(hub, `id="project-mode"`) {
			t.Fatalf("hub still renders a mode setting:\n%s", hub)
		}
		seg := htmlSection(t, hub, `<div class="setting-inline" id="project-ship">`, "</form>")
		if strings.Count(seg, `aria-pressed="true"`) != 1 || !strings.Contains(seg, `aria-pressed="true" title="`+html.EscapeString(tip(ship))+`">`) {
			t.Fatalf("ship current is not %s:\n%s", ship, seg)
		}
		m := regexp.MustCompile(`name="ship" value="([a-z]+)"`).FindStringSubmatch(seg)
		if m == nil {
			t.Fatalf("ship has no other segment:\n%s", seg)
		}
		return url.Values{"ship": {m[1]}}
	}
	form := check("pr")
	for _, want := range []string{"merge", "pr"} {
		rec := postForm(t, s, "/projects/alpha/ship", form.Encode())
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/projects/alpha" {
			t.Fatalf("ship POST: status=%d location=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body)
		}
		form = check(want)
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
		"---\r\ntitle: Index metadata\r\n---\r\n\r\n# alpha kb\n\n- [Claude Code](topics/claude-code.md) — the CLI\n")
	writeFile(t, root, "projects/alpha/knowledge/topics/claude-code.md",
		"---\r\ntitle: Topic metadata\r\n---\r\n\r\n# Claude Code\n\nbody.\n")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	idx := get(t, s, "/projects/alpha/knowledge")
	mustContain(t, idx,
		`<a href="/projects/alpha/knowledge/claude-code">Claude Code</a>`,
		`href="/projects/alpha/knowledge/claude-code"`,
	)

	topic := get(t, s, "/projects/alpha/knowledge/claude-code")
	mustContain(t, topic, `<h1 id="user-content-claude-code">Claude Code</h1>`, "<p>body.</p>")
	for _, page := range []*httptest.ResponseRecorder{idx, topic} {
		article := htmlSection(t, page.Body.String(), `<article class="prose">`, "</article>")
		if strings.Contains(article, "metadata") {
			t.Errorf("frontmatter leaked into article: %s", article)
		}
	}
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
	writeFile(t, root, "projects/alpha/digital-twin/patterns.md",
		"---\r\ntitle: Patterns metadata\r\n---\r\n\r\n# Patterns\n\nnamed patterns.\n")
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed twin\n\nMoE-Project: alpha\nMoE-Run: shape-twin")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	rr := get(t, s, "/projects/alpha/twin/patterns")
	mustContain(t, rr,
		`<h1 id="user-content-patterns">Patterns</h1>`,
		"<p>named patterns.</p>",
		`<a href="/run/alpha/shape-twin">alpha/shape-twin</a>`,
	)
	article := htmlSection(t, rr.Body.String(), `<article class="prose">`, "</article>")
	if strings.Contains(article, "Patterns metadata") {
		t.Errorf("frontmatter leaked into article: %s", article)
	}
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
	mustContain(t, get(t, s, "/lore/x"), `<h1 id="user-content-x">X</h1>`)
}

// Intents and chores appear above Active on the project hub and in
// its live response.
func TestIntentsAndChoresMoveToTheProjectHub(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Stage: "build", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "ship-faster", Bucket: dash.BucketIntents, Note: "Ship faster"},
		{Project: "alpha", Run: "readme-refresh", Bucket: dash.BucketChores, Note: "weekly"},
	}
	gather := func(project string) ([]dash.Row, int, int, []int, error) {
		if project == "" {
			return rows, 2, 1, nil, nil
		}
		var out []dash.Row
		for _, r := range rows {
			if r.Project == project {
				out = append(out, r)
			}
		}
		return out, 1, 1, nil, nil
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, GatherDash: gather})

	for _, path := range []string{"/", "/?live=1"} {
		body := getBody(t, s, path)
		for _, gone := range []string{`id="intents"`, `id="chores"`, "/intent/new", "ship-faster", "readme-refresh"} {
			if strings.Contains(body, gone) {
				t.Errorf("%s still carries %q", path, gone)
			}
		}
		if !strings.Contains(body, `id="active"`) || !strings.Contains(body, `id="backlog"`) {
			t.Errorf("%s lost Active or Backlog", path)
		}
	}
	for _, path := range []string{"/intents", "/chores"} {
		if rr := get(t, s, path); rr.Code != http.StatusNotFound {
			t.Errorf("%s answered %d, want no route", path, rr.Code)
		}
	}
	nav := htmlSection(t, getBody(t, s, "/"), "<nav", "</nav>")
	if strings.Contains(nav, `href="/intents"`) || strings.Contains(nav, `href="/chores"`) {
		t.Errorf("nav grew an intents or chores entry:\n%s", nav)
	}
	for _, path := range []string{"/projects/alpha", "/projects/alpha?live=1"} {
		body := getBody(t, s, path)
		assertInOrder(t, path, body, `<section id="intents"`, "ship-faster", `<section id="chores"`, "readme-refresh", `<section id="active"`, "fix-it", `<section id="backlog"`)
		assertInOrder(t, path+" capture actions", body, `href="/intent/new?project=alpha"`, `href="/projects/alpha/chores/new"`, `href="/idea/new?project=alpha"`)
	}
}

// Lore rows stack and render front-matter backtick spans as code.
// Text outside the spans is HTML-escaped.
func TestLoreIndexStacksRowsAndRendersCodeSpans(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "lore/json-attr.md",
		"---\ntitle: A PATH shim plus `go test -json` <b>attributes</b> it\napplies-when: a `*reflowing*` run & an *emphasis* that stays\n---\n\nbody\n")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	body := get(t, s, "/lore").Body.String()

	list := htmlSection(t, body, `<ul class="rows rows-stacked">`, "</ul>")
	want := `<li class="row"><a href="/lore/json-attr">A PATH shim plus <code>go test -json</code> &lt;b&gt;attributes&lt;/b&gt; it</a>` +
		`<span class="note">a <code>*reflowing*</code> run &amp; an *emphasis* that stays</span></li>`
	if !strings.Contains(list, want) {
		t.Errorf("lore row:\n got %s\nwant %s", list, want)
	}
	if strings.Contains(list, "`") {
		t.Errorf("lore row still shows backticks: %s", list)
	}
}

func TestCodeSpansHTML(t *testing.T) {
	for in, want := range map[string]string{
		"plain & simple":       "plain &amp; simple",
		"`a` and `b<c>`":       "<code>a</code> and <code>b&lt;c&gt;</code>",
		"an unpaired ` stays":  "an unpaired ` stays",
		"`x` then ` dangling":  "<code>x</code> then ` dangling",
		"**bold** and _under_": "**bold** and _under_",
		"":                     "",
	} {
		if got := string(codeSpansHTML(in)); got != want {
			t.Errorf("codeSpansHTML(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestDocumentsShareTheProseClass: every reading surface renders its body
// inside .prose, and the stylesheet sets a sans family there and mono on
// code inside it.
func TestDocumentsShareTheProseClass(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, RunStages: ladderStages,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil }})
	sw := searchServer(t, 0)
	for _, c := range []struct {
		s    *Server
		path string
	}{
		{sw, "/projects/alpha/knowledge/release-train"},
		{sw, "/projects/alpha/twin/vision"},
		{sw, "/lore/git-quirk"},
	} {
		if body := getBody(t, c.s, c.path); !strings.Contains(body, `class="prose`) {
			t.Errorf("%s renders no prose body", c.path)
		}
	}
	writeCanvas(t, root, "alpha", "fix-it", "design", "# Design\n\nBody text.\n")
	if body := getBody(t, s, "/run/alpha/fix-it/canvas/design"); !strings.Contains(body, `<article class="prose`) {
		t.Error("the canvas page renders no prose canvas")
	}
	js := getBody(t, s, "/static/moe.js")
	if !strings.Contains(js, `'moe-markdown prose'`) {
		t.Error("chat replies do not render in the prose class")
	}
}
