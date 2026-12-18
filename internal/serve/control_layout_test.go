package serve

import (
	"html/template"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// actionRegion is the run page's whole #actions region, nested markup and
// all: everything from its opening tag to the end of the page header.
func actionRegion(t *testing.T, body string) string {
	t.Helper()
	_, bar, ok := strings.Cut(body, `id="actions"`)
	if !ok {
		t.Fatalf("no action bar:\n%s", body)
	}
	bar, _, ok = strings.Cut(bar, "</header>")
	if !ok {
		t.Fatalf("action bar outside the page header:\n%s", body)
	}
	return bar
}

// slotIDs is the action bar's slot ids in order, read from the run page.
func slotIDs(t *testing.T, body string) []string {
	t.Helper()
	bar := actionRegion(t, body)
	var ids []string
	for _, m := range regexp.MustCompile(`data-slot="([a-z-]+)"`).FindAllStringSubmatch(bar, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

// The run page's sections keep their order under the new header: status
// line and action bar first, then canvases, provenance, traces, and the
// details disclosure last.
func TestRunPageLayoutOrder(t *testing.T) {
	view := RunControlView{Summary: "detailed summary", Lines: []string{"owner: generation"}, Revision: 7,
		Actions: []string{"pause", "handoff", "finish"}, Requests: []string{"receipt"}}
	s, _, _ := controlServer(t, view, nil)
	body := get(t, s, "/run/alpha/fix-it").Body.String()
	order := []string{`id="run-statusline"`, `id="actions"`, `id="run-status"`, "owner: generation", "receipt"}
	last := -1
	for _, marker := range order {
		pos := strings.Index(body, marker)
		if pos <= last {
			t.Fatalf("%q out of order", marker)
		}
		last = pos
	}
	bar := body[strings.Index(body, `id="actions"`):]
	bar = bar[:strings.Index(bar, "</header>")]
	if strings.Count(bar, `name="revision" value="7"`) != 3 || strings.Count(bar, `name="id" value="web-fixed"`) != 3 {
		t.Fatalf("control slots lost their hidden fields:\n%s", bar)
	}
	assertTitled(t, bar, "Stop this run after its current step. It stays", "Stop this run after its current step so you can take it over", "Run the remaining stages unattended")
	details := body[strings.Index(body, `id="run-status"`):]
	if strings.Contains(details, "<form") {
		t.Fatal("diagnostics and controls are mixed")
	}
}

// A run's action bar has the same slots in the same order whatever state
// the run is in; what is unavailable is disabled with its reason, and a
// toggling pair (pause/resume, hold/release merge) shares one slot.
func TestRunActionSlotsAreStable(t *testing.T) {
	states := map[string]RunControlView{
		"active":  {Revision: 1, Actions: []string{"pause", "handoff", "finish", "hold-merge"}},
		"held":    {Revision: 2, Actions: []string{"resume", "finish"}},
		"resume":  {Revision: 3, Actions: []string{"resume"}},
		"pushed":  {Revision: 4, Actions: []string{"release-merge"}, MergeHoldID: "h-1"},
		"nothing": {Revision: 5},
	}
	want := []string{"advance", "pause", "handoff", "finish", "merge", "close"}
	for name, view := range states {
		s, _, _ := controlServer(t, view, nil)
		body := get(t, s, "/run/alpha/fix-it").Body.String()
		if got := slotIDs(t, body); !slices.Equal(got, want) {
			t.Errorf("%s: slots %v, want %v", name, got, want)
		}
		bar := body[strings.Index(body, `id="actions"`):]
		bar = bar[:strings.Index(bar, "</header>")]
		disabled := strings.Count(bar, `aria-disabled="true"`)
		reasons := strings.Count(bar, `class="slot-reason"`)
		if disabled == 0 || disabled != reasons {
			t.Errorf("%s: %d disabled slots, %d reasons", name, disabled, reasons)
		}
		if strings.Contains(bar, `role="tooltip"></span>`) {
			t.Errorf("%s: a disabled slot without its reason", name)
		}
	}
	// A closed run keeps the same bar, everything disabled.
	s, _, _ := controlServer(t, RunControlView{}, nil)
	setStatus(t, s.opts.Root, "alpha", "fix-it", run.StatusClosed)
	body := get(t, s, "/run/alpha/fix-it").Body.String()
	if got := slotIDs(t, body); !slices.Equal(got, want) {
		t.Errorf("closed: slots %v, want %v", got, want)
	}
}

// The run heading and document title carry the project name alongside the
// slug.
func TestRunPageNamesTheProject(t *testing.T) {
	s, _ := docketServer(t, &docketFake{view: DocketView{Hash: "h1"}}, nil)
	body := getBody(t, s, "/run/alpha/fix-it")
	for _, want := range []string{
		`<h1 class="mono">alpha/fix-it</h1>`,
		`<title>alpha/fix-it · MoE</title>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("run page lacks %s", want)
		}
	}
	if strings.Contains(body, `<h1 class="mono">fix-it</h1>`) {
		t.Error("run page still shows the bare slug")
	}
}

// Run and hub pages carry no chat box of their own (talking to MoE is the
// chat page's), nor the script it needed; an open intent leads its flat
// bar with Edit, and an unstarted run's header carries none (its Edit
// brief sits on the Design canvas).
func TestNoPageComposerAndCaptureSlots(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "my-intent", "intent")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, EditableCanvas: testEditableCanvas})
	for _, path := range []string{"/run/alpha/fix-it", "/projects/alpha", "/run/alpha/my-intent"} {
		body := getBody(t, s, path)
		for _, gone := range []string{"page-composer", "Message MoE about", `src="/static/moe.js"`} {
			if strings.Contains(body, gone) {
				t.Errorf("%s still carries %q", path, gone)
			}
		}
	}
	if ids := slotIDs(t, getBody(t, s, "/run/alpha/my-intent")); len(ids) == 0 || ids[0] != "edit" {
		t.Errorf("my-intent first slot = %v, want edit", ids)
	}
	if ids := slotIDs(t, getBody(t, s, "/run/alpha/fix-it")); slices.Contains(ids, "edit") {
		t.Errorf("fix-it slots = %v, want no staged edit", ids)
	}
}

// runHeader is a staged run header read back: the slot ids before More,
// inside it and after it, and the markup of each part.
type runHeader struct {
	Lead, More, Tail       []string
	LeadHTML, MoreHTML     string
	TailHTML, RegionHTML   string
	HasMore, LinksRunSheet bool
}

func readRunHeader(t *testing.T, region string) runHeader {
	t.Helper()
	ids := func(s string) []string {
		var out []string
		for _, m := range regexp.MustCompile(`data-slot="([a-z-]+)"`).FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		return out
	}
	h := runHeader{RegionHTML: region, LeadHTML: region}
	if before, rest, ok := strings.Cut(region, `<details class="run-more" id="run-more">`); ok {
		panel, after, ok := strings.Cut(rest, "</div></details>")
		if !ok {
			t.Fatalf("unclosed More:\n%s", region)
		}
		h.HasMore, h.LeadHTML, h.MoreHTML, h.TailHTML = true, before, panel, after
	} else if before, after, ok := strings.Cut(region, `<span class="run-actions-sep"`); ok {
		h.LeadHTML, h.TailHTML = before, after
	}
	h.Lead, h.More, h.Tail = ids(h.LeadHTML), ids(h.MoreHTML), ids(h.TailHTML)
	return h
}

// A staged run's header puts Docket first, the stage and control slots
// once each behind More in runSlots' order, and one neutral action last —
// Close while open or pushed, Reopen once closed or merged — on the full
// page and in the live render alike. Disabled slots keep their reason and
// carry no form or link; enabled ones keep every hidden field.
func TestRunHeaderGroupsSlots(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "my-goal", "intent")
	seedRun(t, root, "alpha", "old", "pulse")
	gittest.Commit(t, root, "seed runs")
	trailerstest.CommitWorkTurnAt(t, root, "alpha", "fix-it", "sdlc", "build", time.Now().Add(-time.Hour))
	var (
		view     RunControlView
		editable bool
		stage    = "design"
		docketed bool
		noDocket bool
	)
	newControlID = func() string { return "web-fixed" }
	t.Cleanup(func() { newControlID = func() string { return "web-test" } })
	f := &docketFake{view: DocketView{Hash: "h1"}}
	writeDocket := func() {
		body := ""
		if docketed {
			body = "- alpha/fix-it\n"
		}
		if err := os.WriteFile(filepath.Join(root, docket.FileName), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	opts := Options{
		Addr: "127.0.0.1:0", Root: root,
		RunControl: func(string, string) (RunControlView, bool, error) { return view, true, nil },
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Stage: stage, Bucket: dash.BucketActiveRuns, When: time.Now()}, true, nil
		},
		EditableCanvas: func(md *run.Metadata) (string, error) {
			if editable {
				return testEditableCanvas(md)
			}
			return "", runopen.ErrNotCapture
		},
		ReadDocket: f.read, EditDocket: f.edit,
		ReopenRun: func(string, string, string) (*run.Metadata, error) {
			t.Fatal("rendering must not reopen")
			return nil, nil
		},
	}
	s := newTestServer(t, opts)
	bare := opts
	bare.ReadDocket, bare.EditDocket = nil, nil
	sNoDocket := newTestServer(t, bare)

	render := func(slug string) (runHeader, runHeader, string) {
		t.Helper()
		writeDocket()
		srv := s
		if noDocket {
			srv = sNoDocket
		}
		page := getBody(t, srv, "/run/alpha/"+slug)
		live := getBody(t, srv, "/run/alpha/"+slug+"?live=1")
		_, liveRegion, _ := strings.Cut(live, `id="actions"`)
		liveRegion, _, _ = strings.Cut(liveRegion, "<section")
		return readRunHeader(t, actionRegion(t, page)), readRunHeader(t, liveRegion), page
	}
	active := RunControlView{Revision: 4, Actions: []string{"pause", "handoff", "finish", "hold-merge"}}
	type want struct {
		lead, more, tail []string
		enabled          []string // slots that post or link
		has              []string // markup the region carries
	}
	moreIDs := []string{"advance", "pause", "handoff", "finish", "merge"}
	cases := []struct {
		name   string
		setup  func()
		status string
		want   want
	}{
		{"editable off the docket", func() { editable, view = true, active }, "", want{
			[]string{"docket"}, moreIDs, []string{"close"},
			[]string{"docket", "pause", "handoff", "finish", "merge", "close"},
			[]string{`<span class="run-word">Docket</span>`, `<details class="run-row" id="run-merge" data-slot="merge">`,
				`name="reason"`, `Reason <span class="muted">(optional)</span>`, `Design has no finished turn yet.`},
		}},
		{"running on the docket", func() { docketed, view = true, active }, "", want{
			[]string{"docket"}, moreIDs, []string{"close"},
			[]string{"docket", "pause", "handoff", "finish", "merge", "close"},
			[]string{`<span class="run-word">Undocket</span>`, `value="rm"`, `name="revision" value="4"`, `name="id" value="web-fixed-hold-merge"`,
				hints["pause"], hints["handoff"], hints["finish"], hints["hold-merge"]},
		}},
		{"advance ready", func() { stage, view = "build", active }, "", want{
			[]string{"docket"}, moreIDs, []string{"close"},
			[]string{"docket", "advance", "pause", "handoff", "finish", "merge", "close"},
			[]string{`action="/run/alpha/fix-it/advance"`, "Approve build as it stands.", advanceTip("build")},
		}},
		{"held", func() { view = RunControlView{Revision: 6, Actions: []string{"resume", "finish"}} }, "", want{
			[]string{"docket"}, moreIDs, []string{"close"},
			[]string{"docket", "pause", "finish", "close"},
			[]string{`name="action" value="resume"`, `name="revision" value="6"`, hints["resume"], "The run is already held.",
				"Only while the run&#39;s PR is open."},
		}},
		{"pushed, hold merge", func() { view = RunControlView{Revision: 7, Actions: []string{"hold-merge"}} }, run.StatusPushed, want{
			[]string{"docket"}, moreIDs, []string{"close"},
			[]string{"docket", "merge"},
			[]string{`name="action" value="hold-merge"`, "This run is pushed."},
		}},
		{"pushed, release merge", func() {
			view = RunControlView{Revision: 8, Actions: []string{"release-merge"}, MergeHoldID: "h-9"}
		}, run.StatusPushed, want{
			[]string{"docket"}, moreIDs, []string{"close"},
			[]string{"docket", "merge"},
			[]string{`name="action" value="release-merge"`, `name="merge_hold_id" value="h-9"`, hints["release-merge"]},
		}},
		{"closed", func() { view = RunControlView{} }, run.StatusClosed, want{
			[]string{"docket"}, moreIDs, []string{"reopen"},
			[]string{"reopen"},
			[]string{"Only an open or pushed run goes on the docket.", "This run is closed.", `action="/run/alpha/fix-it/reopen"`,
				`name="successors" value="`, reopenRunTip},
		}},
		{"merged", func() { view = RunControlView{} }, run.StatusMerged, want{
			[]string{"docket"}, moreIDs, []string{"reopen"},
			[]string{"reopen"},
			[]string{"This run is merged.", `action="/run/alpha/fix-it/reopen"`, reopenRunTip},
		}},
		{"no docket slot", func() { noDocket, view = true, active }, "", want{
			nil, moreIDs, []string{"close"},
			[]string{"pause", "handoff", "finish", "merge", "close"},
			nil,
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			view, editable, stage, docketed, noDocket = RunControlView{}, false, "design", false, false
			c.setup()
			status := c.status
			if status == "" {
				status = run.StatusInProgress
			}
			setStatus(t, root, "alpha", "fix-it", status)
			full, live, page := render("fix-it")
			if !strings.Contains(page, `<link rel="stylesheet" href="/static/run.css"><script defer src="/static/run.js"></script>`) {
				t.Error("staged run page does not load run.css and run.js")
			}
			for name, h := range map[string]runHeader{"page": full, "live": live} {
				if !slices.Equal(h.Lead, c.want.lead) || !slices.Equal(h.More, c.want.more) || !slices.Equal(h.Tail, c.want.tail) {
					t.Errorf("%s: lead %v more %v tail %v, want %v %v %v", name, h.Lead, h.More, h.Tail, c.want.lead, c.want.more, c.want.tail)
				}
				all := slotIDs(t, `id="actions"`+h.RegionHTML+"</header>")
				if want := slices.Concat(c.want.lead, c.want.more, c.want.tail); !slices.Equal(all, want) {
					t.Errorf("%s: region slots %v, want each once in order %v", name, all, want)
				}
				if last := c.want.tail[0]; !strings.Contains(h.TailHTML, `class="btn run-`+last) {
					t.Errorf("%s: %s is not the last control:\n%s", name, last, h.TailHTML)
				}
				// No staged action is styled as danger, and Edit is gone.
				for _, gone := range []string{"danger", "run-edit", `/edit"`} {
					if strings.Contains(h.RegionHTML, gone) {
						t.Errorf("%s: region carries %q", name, gone)
					}
				}
				for _, part := range strings.Split(h.RegionHTML, `data-slot="`)[1:] {
					id := part[:strings.IndexByte(part, '"')]
					// Each slot renders on its own line.
					body, _, _ := strings.Cut(part, "\n")
					enabled := strings.Contains(body, `type="submit"`) || strings.Contains(h.RegionHTML, `<a class="btn run-`+id+`" data-slot="`+id+`" href=`)
					if enabled != slices.Contains(c.want.enabled, id) {
						t.Errorf("%s: slot %s enabled = %v", name, id, enabled)
					}
					if disabled := strings.Contains(body, `aria-disabled="true"`); disabled == enabled {
						t.Errorf("%s: slot %s disabled = %v, enabled = %v", name, id, disabled, enabled)
					} else if disabled && (strings.Contains(body, "<form") || strings.Contains(body, "<a ")) {
						t.Errorf("%s: disabled slot %s carries a form or link", name, id)
					}
				}
				if d, r := strings.Count(h.RegionHTML, `aria-disabled="true"`), strings.Count(h.RegionHTML, `class="slot-reason"`); d != r {
					t.Errorf("%s: %d disabled slots, %d reasons", name, d, r)
				}
				if regexp.MustCompile(`id="why-[a-z]+"( role="tooltip")?></span>`).MatchString(h.RegionHTML) {
					t.Errorf("%s: a disabled slot without its reason", name)
				}
				for _, w := range c.want.has {
					if !strings.Contains(h.RegionHTML, template.HTMLEscapeString(w)) && !strings.Contains(h.RegionHTML, w) {
						t.Errorf("%s: region lacks %q:\n%s", name, w, h.RegionHTML)
					}
				}
			}
		})
	}

	// An intent keeps the flat bar and no run sheet; a workflow the web
	// has no actions for renders an empty region.
	setStatus(t, root, "alpha", "fix-it", run.StatusInProgress)
	for slug, want := range map[string][]string{"my-goal": {"edit", "close"}, "old": nil} {
		page := getBody(t, s, "/run/alpha/"+slug)
		region := actionRegion(t, page)
		if got := slotIDs(t, page); !slices.Equal(got, want) {
			t.Errorf("%s: slots %v, want %v", slug, got, want)
		}
		if strings.Contains(region, "run-more") || strings.Contains(region, "run-actions") || strings.Contains(page, "/static/run.css") {
			t.Errorf("%s: grouped header on a run that keeps the flat bar:\n%s", slug, region)
		}
	}
}

// run.css styles the run header and nothing else: every selector sits
// under .run-actions or names a run- class, every colour is a theme
// variable (so both themes hold), and the layout rules the header depends
// on are present: 44 px targets, More's panel on its own full-width row,
// and the dropdown only where script can dismiss it.
func TestRunSheetIsScopedToTheHeader(t *testing.T) {
	scopes := cssScopes(t, "run.css")
	scoped := regexp.MustCompile(`\.run-[a-z]`)
	literal := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|rgb\(|hsl\(`)
	for scope, rules := range scopes {
		for _, r := range rules {
			for _, sel := range r.Selectors {
				if !scoped.MatchString(sel) {
					t.Errorf("run.css %q: selector %q is not scoped to the run header", scope, sel)
				}
			}
			for k, v := range cssDecls(r.Body) {
				if k != "box-shadow" && literal.MatchString(v) {
					t.Errorf("run.css %q %v: %s: %s is not a theme variable", scope, r.Selectors, k, v)
				}
			}
		}
	}
	pin := func(scope, sel, prop, want string) {
		t.Helper()
		r, ok := hasSelector(scopes[scope], sel)
		if !ok {
			t.Errorf("run.css %q has no %s rule", scope, sel)
			return
		}
		if got := cssDecls(r.Body)[prop]; got != want {
			t.Errorf("run.css %q %s %s = %q, want %q", scope, sel, prop, got, want)
		}
	}
	pin("", ".run-actions .btn", "min-height", "2.75rem")
	pin("", ".run-row > button", "min-height", "2.75rem")
	pin("", ".run-more", "display", "contents")
	pin("", ".run-more::details-content", "flex", "0 0 100%")
	pin("", ".run-more:not([open])::details-content", "display", "none")
	pin("(min-width: 48rem) and (pointer: coarse)", ".run-actions .btn", "min-height", "2.75rem")
	pin("(min-width: 48rem)", "html.js .run-more-panel", "position", "absolute")
	pin("(min-width: 48rem)", "html.js .run-more", "display", "block")
	pin("(max-width: 22.5rem)", ".run-actions .btn > .icon:not(.run-chevron)", "display", "none")
	pin("(max-width: 22.5rem)", ".run-actions .btn", "padding-inline", ".6rem")
	// No staged action is red, and nothing keys off a staged Edit.
	for scope, rules := range scopes {
		for _, r := range rules {
			for _, sel := range r.Selectors {
				if strings.Contains(sel, "danger") || strings.Contains(sel, "run-edit") {
					t.Errorf("run.css %q keeps %q", scope, sel)
				}
			}
		}
	}
}
