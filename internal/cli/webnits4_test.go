package cli

import (
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
)

// web-nits-4: through the real serve wiring, the Docket section is one line
// per entry with no walk reason or summary (the CLI listing keeps both),
// and every run an intent links, in each status, renders as its board row:
// a dot, the board's workflow:state stage, no workflow badge.
func TestServeRendersDocketAndIntentWorkAsBoardRows(t *testing.T) {
	root := walkBoard(t)
	for _, o := range []run.Options{
		{ID: "spark", Workflow: dash.IdeaWorkflow, SeedDocs: map[string]string{"capture": "# spark\n"}},
		{ID: "goal", Workflow: dash.IntentWorkflow, SeedDocs: map[string]string{"intent": "# Goal\n"}},
		{ID: "grown", Workflow: dash.IdeaWorkflow, SeedDocs: map[string]string{"capture": "# grown\n"}},
	} {
		if _, err := run.New(root, "moe", o); err != nil {
			t.Fatal(err)
		}
	}
	groomFixture(t, root, "shipped", "landed", "dropped")
	for id, status := range map[string]string{"a": run.StatusInProgress, "shipped": run.StatusPushed, "landed": run.StatusMerged, "dropped": run.StatusClosed, "grown": run.StatusPromoted} {
		md, err := run.Load(root, "moe", id)
		if err != nil {
			t.Fatal(err)
		}
		md.Status, md.Intent = status, "moe/goal"
		if err := run.Save(root, md); err != nil {
			t.Fatal(err)
		}
	}
	docketRuns(t, root, "moe/a", "moe/b", "moe/spark")

	var list bytes.Buffer
	if code := runDocketList(nil, &list, io.Discard); code != 0 || !strings.Contains(list.String(), "waits behind moe/a") {
		t.Fatalf("the CLI listing should keep the walk's reasons: %d\n%s", code, list.String())
	}

	srv, err := serve.New(serveOptions(root, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		t.Helper()
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != 200 {
			t.Fatalf("GET %s: %d %s", path, rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}
	between := func(body, from, to string) string {
		t.Helper()
		_, rest, ok := strings.Cut(body, from)
		if !ok {
			t.Fatalf("no %q in:\n%s", from, body)
		}
		rest, _, _ = strings.Cut(rest, to)
		return from + rest
	}

	sec := between(get("/"), `<section id="docket" data-live>`, "</section>")
	for _, gone := range []string{"waits behind", "docket-reason", "docket-head", "docket-body", "status-line", "next: "} {
		if strings.Contains(sec, gone) {
			t.Errorf("docket section still carries %q:\n%s", gone, sec)
		}
	}
	if n := strings.Count(sec, `<span class="status-parts">`); n != 3 {
		t.Errorf("docket section: %d status lines, want one per entry:\n%s", n, sec)
	}
	for _, want := range []string{`<span class="docket-state next">next</span>`, `<span class="docket-state held">held</span>`} {
		if !strings.Contains(sec, want) {
			t.Errorf("docket section lacks %s:\n%s", want, sec)
		}
	}
	spark := between(sec, `data-ref="moe/spark"`, "</li>")
	if !strings.Contains(spark, `<span class="dot dot-idle"></span>`) || !strings.Contains(spark, `<span class="run-stage">idea:capture</span>`) || strings.Contains(spark, `class="note"`) {
		t.Errorf("docketed idea should read as a dot and idea:capture with no note:\n%s", spark)
	}

	work := between(get("/run/moe/goal"), `<section class="intent-work">`, "</section>")
	for slug, want := range map[string][]string{
		"a":       {`<span class="dot dot-idle"></span>`, `<span class="run-stage">sdlc:`},
		"shipped": {`<span class="dot dot-idle"></span>`, `<span class="run-stage">sdlc:awaiting merge</span>`},
		"landed":  {`<span class="dot dot-done"></span>`, `<span class="run-stage">sdlc:merged</span>`},
		"dropped": {`<span class="dot dot-done"></span>`, `<span class="run-stage">sdlc:closed</span>`},
		"grown":   {`<span class="dot dot-done"></span>`, `<span class="run-stage">idea:promoted</span>`},
	} {
		row := between(work, `href="/run/moe/`+slug+`"`, "</li>")
		for _, w := range want {
			if !strings.Contains(row, w) {
				t.Errorf("intent work row %s lacks %s:\n%s", slug, w, row)
			}
		}
	}
	if strings.Contains(work, `<span class="badge">sdlc</span>`) || strings.Contains(work, "plain-list") {
		t.Errorf("intent work still renders the old list:\n%s", work)
	}

	hits := between(get("/search?q=spark"), `<main class="main" id="main">`, "</main>")
	if !strings.Contains(hits, `<span class="run-stage">idea:capture</span>`) || strings.Contains(hits, `<span class="badge">Active</span>`) {
		t.Errorf("search hit should render as its board row:\n%s", hits)
	}
}
