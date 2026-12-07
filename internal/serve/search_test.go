package serve

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/twin"
)

func searchServer(t *testing.T, extra int) *Server {
	t.Helper()
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-login", Workflow: "sdlc", Bucket: dash.BucketActiveRuns, When: now.Add(-time.Hour)},
		{Project: "alpha", Run: "old-fix-login", Workflow: "sdlc", Bucket: dash.BucketCompletedRuns, When: now.Add(-48 * time.Hour)},
		{Project: "alpha", Run: "faster-boot", Workflow: "sdlc", Bucket: dash.BucketBacklog, Note: "Make the login page faster", When: now},
		{Project: "alpha", Run: "steady-state", Workflow: "intent", Bucket: dash.BucketIntents, Note: "Hold the board steady", When: now},
		{Project: "alpha", Run: "readme-refresh", Workflow: "chore", Bucket: dash.BucketChores, When: now},
	}
	for i := range extra {
		rows = append(rows, dash.Row{Project: "alpha", Run: fmt.Sprintf("bulk-%03d", i), Workflow: "sdlc", Bucket: dash.BucketCompletedRuns, When: now})
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return rows, 1, 1, nil, nil }})
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(s.knowledgeTopicsDir("alpha"), "release-train.md"), "# Release train\n")
	write(filepath.Join(twin.Dir(root, "alpha"), "vision.md"), "# Vision\n")
	write(filepath.Join(lore.Dir(root), "git-quirk.md"), "---\ntitle: Git rebase refuses on dirty files\n---\nbody\n")
	return s
}

func TestSearchFindsEveryKindAndOrdersSlugPrefixFirst(t *testing.T) {
	s := searchServer(t, 0)
	page := func(q string) string {
		t.Helper()
		return htmlSection(t, getBody(t, s, "/search?q="+q), `<main class="main" id="main">`, "</main>")
	}
	// A slug fragment finds runs in every bucket.
	body := page("login")
	for _, want := range []string{`href="/run/alpha/fix-login"`, `href="/run/alpha/old-fix-login"`, `href="/run/alpha/faster-boot"`} {
		if !strings.Contains(body, want) {
			t.Errorf("login: missing %s", want)
		}
	}
	// Slug matches rank above the parked run found only by its title.
	if strings.Index(body, "fix-login") > strings.Index(body, "faster-boot") {
		t.Error("a title-only match outranked slug matches")
	}
	// A parked run and an intent by a word of their title.
	for q, want := range map[string]string{"faster": "faster-boot", "steady": "steady-state", "chore+readme": "", "readme": "/chore/alpha/readme-refresh",
		"alpha": `href="/projects/alpha"`, "release": "/projects/alpha/knowledge/release-train", "vision": "/projects/alpha/twin/vision", "rebase": "/lore/git-quirk"} {
		if want == "" {
			continue
		}
		if !strings.Contains(page(q), want) {
			t.Errorf("%s: missing %s", q, want)
		}
	}
	// Slug prefix first: fix-login starts with "fix"; old-fix-login only
	// contains it.
	body = page("fix")
	if i, j := strings.Index(body, "/run/alpha/fix-login"), strings.Index(body, "/run/alpha/old-fix-login"); i < 0 || j < 0 || i > j {
		t.Errorf("slug prefix should come first: %d %d", i, j)
	}
	// Two terms must both match.
	body = page("login+old")
	if !strings.Contains(body, "old-fix-login") || strings.Contains(body, `"/run/alpha/fix-login"`) {
		t.Errorf("two terms: %s", body)
	}
	// Empty and whitespace queries render the empty page.
	for _, q := range []string{"", "+++"} {
		if body := page(q); !strings.Contains(body, "Search runs, intents") || strings.Contains(body, `class="rows"`) {
			t.Errorf("%q: %s", q, body)
		}
	}
	// Query text is escaped.
	if body := getBody(t, s, "/search?q=%3Cscript%3Ex"); strings.Contains(body, "<script>x") || !strings.Contains(body, "&lt;script&gt;x") {
		t.Error("query text not escaped")
	}
}

func TestSearchCapReportsTheRestAndFragmentHasNoShell(t *testing.T) {
	s := searchServer(t, 80)
	body := getBody(t, s, "/search?q=bulk")
	if !strings.Contains(body, "80 results") || !strings.Contains(body, "30 more not shown") {
		t.Fatalf("cap: %s", htmlSection(t, body, `<main class="main" id="main">`, "</main>"))
	}
	if got := strings.Count(htmlSection(t, body, `<main class="main" id="main">`, "</main>"), `href="/run/alpha/bulk-`); got != searchCap {
		t.Fatalf("rendered %d hits, want %d", got, searchCap)
	}
	frag := getBody(t, s, "/search?fragment=1&q=bulk")
	if strings.Contains(frag, "<nav") || strings.Contains(frag, "<!doctype") {
		t.Fatal("fragment carries the shell")
	}
	// Eight hits plus the "All results" option.
	if got := strings.Count(frag, `role="option"`); got != searchDropdown+1 {
		t.Fatalf("fragment rendered %d options, want %d", got, searchDropdown)
	}
	if !strings.Contains(frag, `href="/search?q=bulk"`) {
		t.Fatal("fragment lacks its link to all results")
	}
}

// A board hit on /search renders as its board row; a library hit keeps its
// label and title.
func TestSearchRunHitsRenderAsBoardRows(t *testing.T) {
	s := searchServer(t, 0)
	body := htmlSection(t, getBody(t, s, "/search?q=login"), `<main class="main" id="main">`, "</main>")
	for _, gone := range []string{`<span class="badge">Active</span>`, `<span class="badge">Completed</span>`} {
		if strings.Contains(body, gone) {
			t.Errorf("search still carries %s:\n%s", gone, body)
		}
	}
	assertInOrder(t, "active hit", htmlSection(t, body, `href="/run/alpha/fix-login"`, "</li>"), `<span class="status-parts">`, `<span class="dot dot-idle"></span>`)
	assertInOrder(t, "completed hit", htmlSection(t, body, `href="/run/alpha/old-fix-login"`, "</li>"), `<span class="dot dot-done"></span>`)
	lore := htmlSection(t, getBody(t, s, "/search?q=rebase"), `<main class="main" id="main">`, "</main>")
	if want := `<li class="row"><a class="slug" href="/lore/git-quirk">git-quirk</a><span class="note">Git rebase refuses on dirty files</span></li>`; !strings.Contains(lore, want) {
		t.Errorf("lore hit changed:\n%s", lore)
	}
}
