package serve

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/run"
)

// slotIDs is the action bar's slot ids in order, read from the run page.
func slotIDs(t *testing.T, body string) []string {
	t.Helper()
	start := strings.Index(body, `<div class="action-bar" id="actions"`)
	if start < 0 {
		t.Fatalf("no action bar:\n%s", body)
	}
	bar := body[start:]
	bar = bar[:strings.Index(bar, "\n</div>")+1]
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
		Actions: []string{"pause", "handoff", "park", "finish"}, Requests: []string{"receipt"}}
	s, _, _ := controlServer(t, view, nil)
	body := get(t, s, "/run/alpha/fix-it").Body.String()
	order := []string{`id="run-statusline"`, `id="actions"`, `id="page-composer"`, `id="run-status"`, "owner: generation", "receipt"}
	last := -1
	for _, marker := range order {
		pos := strings.Index(body, marker)
		if pos <= last {
			t.Fatalf("%q out of order", marker)
		}
		last = pos
	}
	bar := body[strings.Index(body, `id="actions"`):strings.Index(body, `id="page-composer"`)]
	if strings.Count(bar, `name="revision" value="7"`) != 4 || strings.Count(bar, `name="id" value="web-fixed"`) != 4 {
		t.Fatalf("control slots lost their hidden fields:\n%s", bar)
	}
	assertTitled(t, bar, "Stop this run after its current step. It stays", "Stop this run after its current step so you can take it over", "Ask the agent to stop", "Run the remaining stages unattended")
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
		"held":    {Revision: 2, Actions: []string{"resume", "park", "finish"}},
		"parked":  {Revision: 3, Actions: []string{"resume"}},
		"pushed":  {Revision: 4, Actions: []string{"release-merge"}, MergeHoldID: "h-1"},
		"nothing": {Revision: 5},
	}
	want := []string{"advance", "pause", "handoff", "park", "finish", "merge", "close"}
	for name, view := range states {
		s, _, _ := controlServer(t, view, nil)
		body := get(t, s, "/run/alpha/fix-it").Body.String()
		if got := slotIDs(t, body); !slices.Equal(got, want) {
			t.Errorf("%s: slots %v, want %v", name, got, want)
		}
		bar := body[strings.Index(body, `id="actions"`):]
		bar = bar[:strings.Index(bar, `id="page-composer"`)]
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

// The run heading, composer hint and document title carry the project
// name alongside the slug.
func TestRunPageNamesTheProject(t *testing.T) {
	s, _ := docketServer(t, &docketFake{view: DocketView{Hash: "h1"}}, nil)
	body := getBody(t, s, "/run/alpha/fix-it")
	for _, want := range []string{
		`<h1 class="mono">alpha/fix-it</h1>`,
		`placeholder="Message MoE about alpha/fix-it"`,
		`<title>alpha/fix-it · MoE</title>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("run page lacks %s", want)
		}
	}
	if strings.Contains(body, `<h1 class="mono">fix-it</h1>`) || strings.Contains(body, "Message MoE about fix-it") {
		t.Error("run page still shows the bare slug")
	}
}

// TestComposerAndCaptureSlots: run and hub pages render the page composer,
// closed runs included; an open idea and intent lead their action bar with
// Edit.
func TestComposerAndCaptureSlots(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "my-idea", "idea")
	seedRun(t, root, "alpha", "my-intent", "intent")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	for _, path := range []string{"/run/alpha/fix-it", "/projects/alpha"} {
		form := htmlSection(t, getBody(t, s, path), `<form class="page-composer"`, "</form>")
		if !strings.Contains(form, `data-subject="`) {
			t.Errorf("%s composer lacks its subject", path)
		}
	}
	if !strings.Contains(getBody(t, s, "/run/alpha/fix-it"), `data-subject="alpha/fix-it"`) || !strings.Contains(getBody(t, s, "/projects/alpha"), `data-subject="project alpha"`) {
		t.Error("composer subjects")
	}
	for _, slug := range []string{"my-idea", "my-intent"} {
		if ids := slotIDs(t, getBody(t, s, "/run/alpha/"+slug)); len(ids) == 0 || ids[0] != "edit" {
			t.Errorf("%s first slot = %v, want edit", slug, ids)
		}
	}
	setStatus(t, root, "alpha", "fix-it", "closed")
	if !strings.Contains(getBody(t, s, "/run/alpha/fix-it"), `id="page-composer"`) {
		t.Error("a closed run lost its composer")
	}
}
