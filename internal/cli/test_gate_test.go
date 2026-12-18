package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/run"
)

// TestParseTestCanvasSections splits the canvas by `## ` headings; the
// preamble before the first H2 is discarded.
func TestParseTestCanvasSections(t *testing.T) {
	body := `# Test

## What was verified

ran tests

## What wasn't verified

UI rendering

## Fixes applied during this stage

(none)
`
	got := parseTestCanvasSections(body)
	if v := strings.TrimSpace(got["What was verified"]); v != "ran tests" {
		t.Fatalf("verified body = %q", v)
	}
	if v := strings.TrimSpace(got["What wasn't verified"]); v != "UI rendering" {
		t.Fatalf("unverified body = %q", v)
	}
	if v := strings.TrimSpace(got["Fixes applied during this stage"]); v != "(none)" {
		t.Fatalf("fixes body = %q", v)
	}
}

// TestParseTestCanvasSectionsFirstHeadingWins: when a heading repeats,
// the first occurrence binds. Canvases quote the seeded skeleton as
// captured evidence, and the quote's headings land after the real ones.
func TestParseTestCanvasSectionsFirstHeadingWins(t *testing.T) {
	body := "# Test\n\n## Gate\n\nreal gate\n\n## Evidence\n\nthe skeleton the agent was handed:\n\n## Gate\n\nquoted gate\n"
	got := parseTestCanvasSections(body)
	if v := strings.TrimSpace(got["Gate"]); v != "real gate" {
		t.Fatalf("Gate body = %q, want the first occurrence", v)
	}
}

// TestTestFileStampedAcceptsCanvasQuotingSkeleton is the regression for
// the phantom kickback that stranded moe/sdlc-for-b-repo-only-work: a
// legitimately-ready canvas that quotes the seeded skeleton — headings
// and a blocked ```json gate, nested inside its own fence — as evidence
// of what the agent was handed. Before first-heading-wins the quoted
// gate overrode the real one and the gate read blocked.
func TestTestFileStampedAcceptsCanvasQuotingSkeleton(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	fence := "```"
	writeTestCanvas(t, root, md, `# Test

## Gate

`+fence+`json
{"status":"ready"}
`+fence+`

## What was verified

ran `+"`go test ./...`"+`

## What wasn't verified

nothing — automated tests cover the change

## Evidence

The seeded skeleton the agent was handed, captured by a fake that
copies $CANVAS before writing it:

`+fence+`
## Gate

`+fence+`json
{"status":"blocked"}
`+fence+`

Allowed values: "ready" or "blocked".

## What was verified

(agent fills: what you exercised)
`+fence+`

## Fixes applied during this stage

None.
`)
	ok, err := testFileStamped(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected gate to pass: the real gate is ready, the blocked one is quoted evidence")
	}
	body, err := os.ReadFile(filepath.Join(root, run.ContentFilePath(md.Project, md.ID, "build", "test.md")))
	if err != nil {
		t.Fatal(err)
	}
	if gate, err := parseStageGate(string(body), "build", "test.md"); gate.Status != "ready" || err != nil {
		t.Fatalf("stage gate = (%q, %v), want ready", gate.Status, err)
	}
}

// TestTestSectionFilled drives the placeholder-aware section check.
// Blank lines and parenthetical placeholder lines don't count; any
// other non-blank line does.
func TestTestSectionFilled(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"empty", "", false},
		{"whitespace only", "   \n\n\n", false},
		{"placeholder", "(agent fills: verified what)\n", false},
		{"placeholder with leading whitespace", "  (agent fills: verified what)\n", false},
		{"real content", "ran `go test ./...`, all green\n", true},
		{"mixed", "(placeholder)\nran tests, all green\n", true},
		{"single line no newline", "actual content", true},
	}
	for _, tc := range cases {
		if got := testSectionFilled(tc.body); got != tc.want {
			t.Errorf("%s: testSectionFilled(%q) = %v, want %v", tc.name, tc.body, got, tc.want)
		}
	}
}

func TestStageGateFirstFence(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status string
		ok     bool
	}{
		{
			name:   "ready",
			body:   "# Review\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n",
			status: "ready",
			ok:     true,
		},
		{
			name:   "blocked",
			body:   "# Review\n\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```\n",
			status: "blocked",
			ok:     true,
		},
		{
			name: "missing",
			body: "# Review\n\n## Findings\n\nnone\n",
			ok:   false,
		},
		{
			name: "malformed",
			body: "# Review\n\n## Gate\n\n```json\n{\"status\":\n```\n",
			ok:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate, err := parseStageGate(tc.body, "review", "")
			status, ok := gate.Status, err == nil
			if status != tc.status || ok != tc.ok {
				t.Fatalf("stage gate = (%q, %v), want (%q, %v)", status, ok, tc.status, tc.ok)
			}
		})
	}
}

func TestStageGateRejectsMalformedObjects(t *testing.T) {
	for _, tc := range []struct{ stage, file, gate, want string }{
		{"design", "", `null`, "JSON object"},
		{"design", "", `[]`, "JSON object"},
		{"design", "", `{"status":"ready"} {}`, "invalid gate JSON"},
		{"design", "", `{"Status":"ready"}`, "unknown gate field"},
		{"design", "", `{"status":"wat"}`, "invalid gate status"},
		{"design", "", `{"status":true}`, "cannot unmarshal bool"},
		{"design", "", `{"status":null}`, "cannot be null"},
		{"design", "", `{"status":"ready","serves":"x"}`, "unknown gate field"},
		{"review", "", `{"status":"ready","status":null}`, "duplicate gate field"},
		{"review", "", `{"status":"ready","statu\u0073":"ready"}`, "duplicate gate field"},
		{"review", "", `{"status":"ready","sevres":"x"}`, "unknown gate field"},
		{"review", "", `{"status":"ready","Chores":[]}`, "unknown gate field"},
		{"review", "", `{"status":"ready","chores":["x",null]}`, "chore name cannot be null"},
		{"review", "", `{"status":"blocked","escalate":null}`, "cannot be null"},
		{"review", "", `{"status":"blocked","escalate":true,"reason":{}}`, "cannot unmarshal object"},
		{"build", "code.md", `{"status":"ready","ship":"none"}`, "unknown gate field"},
		{"build", "extra.md", `{"status":"ready","ship":"none"}`, "unknown gate field"},
		{"build", "test.md", `{"status":"ready","ship":"push"}`, "invalid ship verdict"},
		{"build", "test.md", `{"status":"ready","ship":null}`, "cannot be null"},
	} {
		t.Run(tc.stage+"/"+tc.file+"/"+tc.gate, func(t *testing.T) {
			gate, err := parseStageGate(reviewCanvas(tc.gate), tc.stage, tc.file)
			if err == nil || !strings.Contains(err.Error(), tc.want) || gate.Status != "" {
				t.Fatalf("parsed %q as %+v, %v, want %q", tc.gate, gate, err, tc.want)
			}
		})
	}
}

func TestReviewStageGateAcceptsReadyCanvas(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	commitReviewCanvas(t, root, md, `# Review

## Gate

`+"```json"+`
{"status":"ready"}
`+"```"+`
`)
	ok, err := reviewStageGate(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected review gate to pass on ready status")
	}
}

// reviewCanvasWithFollowups builds a ready review canvas whose
// "## Followups filed" section carries the given body.
func reviewCanvasWithFollowups(followups string) string {
	return "# Review\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n\n## Followups filed\n\n" + followups + "\n"
}

// TestReviewStageGateEnforcesFollowupsSection: a ready canvas carrying
// the "## Followups filed" heading passes only when the section is
// filled — a real "None" statement or slug rows — and is refused while
// it still sits on the seeded placeholder.
func TestReviewStageGateEnforcesFollowupsSection(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	cases := []struct {
		name      string
		followups string
		want      bool
	}{
		{
			"placeholder refused",
			"(agent fills: one row per followup filed in the run's followups.md — `slug` — why it's deferred; or an explicit \"None — every finding was fixed in place, blocks the gate, or wasn't worth deferring.\")",
			false,
		},
		{"empty refused", "", false},
		{
			"explicit none passes",
			"None — every finding was fixed in place, blocks the gate, or wasn't worth deferring.",
			true,
		},
		{
			"slug rows pass",
			"`pulse-noop-auto-closes-skeleton` — deferred to its own run",
			true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			commitReviewCanvas(t, root, md, reviewCanvasWithFollowups(tc.followups))
			ok, err := reviewStageGate(root, md)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.want {
				t.Fatalf("reviewStageGate = %v, want %v", ok, tc.want)
			}
		})
	}
}

func TestReviewStageGateRefusesBlockedAndMalformedCanvas(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	for _, body := range []string{
		reviewCanvasSkeleton,
		"# Review\n\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```\n",
		"# Review\n\n## Gate\n\n```json\n{\"status\":\n```\n",
	} {
		commitReviewCanvas(t, root, md, body)
		ok, err := reviewStageGate(root, md)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			t.Fatalf("expected review gate to refuse canvas:\n%s", body)
		}
	}
}

func TestReviewStageGateRefusesUncommittedReadyCanvas(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	commitReviewCanvas(t, root, md, blockedReviewCanvas)
	writeStageCanvas(t, root, md, "review", reviewCanvasWithFollowups("None."))
	if ready, err := reviewStageGate(root, md); ready || err == nil {
		t.Fatalf("reviewStageGate = (%v, %v), want a refusal for the uncommitted canvas", ready, err)
	}
}

func commitReviewCanvas(t *testing.T, root string, md *run.Metadata, body string) {
	t.Helper()
	gittest.WriteAndCommit(t, root, run.ContentPath(md.Project, md.ID, "review"), body, "Commit review canvas")
}

// TestTestFileStampedAcceptsFilledCanvas: a canvas with substantive
// content in both required sections satisfies the gate.
func TestTestFileStampedAcceptsFilledCanvas(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	writeTestCanvas(t, root, md, `# Test

## Gate

`+"```json"+`
{"status":"ready"}
`+"```"+`

## What was verified

ran `+"`go test ./...`"+`

## What wasn't verified

nothing — automated tests cover the change

## Fixes applied during this stage

None.
`)
	ok, err := testFileStamped(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected gate to pass on filled canvas")
	}
}

// TestTestFileStampedRefusesPlaceholderCanvas: a canvas that left the
// placeholder text in place is detected as theater.
func TestTestFileStampedRefusesPlaceholderCanvas(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	writeTestCanvas(t, root, md, buildTestSkeleton)
	ok, err := testFileStamped(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("expected gate to refuse the unfilled skeleton")
	}
}

// TestTestFileStampedRefusesEmptySection: filling only "What was
// verified" while leaving "What wasn't verified" empty is also
// theater — the design's silence-isn't-valid rule.
func TestTestFileStampedRefusesEmptySection(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	writeTestCanvas(t, root, md, `# Test

## Gate

`+"```json"+`
{"status":"ready"}
`+"```"+`

## What was verified

ran tests

## What wasn't verified

(agent fills: skipped surfaces)
`)
	ok, err := testFileStamped(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("expected gate to refuse: unverified section still a placeholder")
	}
}

func TestTestFileStampedRequiresReadyStatus(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	writeTestCanvas(t, root, md, `# Test

## Gate

`+"```json"+`
{"status":"blocked"}
`+"```"+`

## What was verified

ran tests

## What wasn't verified

nothing
`)
	ok, err := testFileStamped(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("expected gate to refuse: status is blocked")
	}
}

// TestTestFileStampedMissingCanvasIsUnsatisfied: a stage that never ran
// (no canvas on disk) reports unsatisfied; the work-turn check
// upstream is the authoritative "did the stage run" signal, but the
// gate must not produce an error here.
func TestTestFileStampedMissingCanvasIsUnsatisfied(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	ok, err := testFileStamped(root, md)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Fatal("expected gate to refuse: canvas missing")
	}
}

// TestTestGateShipNone drives the no-ship declaration reader. The field
// only counts on a ready gate and malformed gates return an error.
func TestTestGateShipNone(t *testing.T) {
	gate := func(payload string) string {
		return "# Test\n\n## Gate\n\n```json\n" + payload + "\n```\n\n## What was verified\n\nran tests\n"
	}
	cases := []struct {
		name string
		body string
		want bool
		bad  bool
	}{
		{name: "ready and ship none", body: gate(`{"status":"ready","ship":"none"}`), want: true},
		{name: "field order and spacing", body: gate(`{ "ship": "none", "status": "ready" }`), want: true},
		{name: "ready without ship", body: gate(`{"status":"ready"}`)},
		{name: "ready with ship push", body: gate(`{"status":"ready","ship":"push"}`), bad: true},
		{name: "ready with empty ship", body: gate(`{"status":"ready","ship":""}`), bad: true},
		{name: "blocked with ship none", body: gate(`{"status":"blocked","ship":"none"}`)},
		{name: "ship none without status", body: gate(`{"ship":"none"}`), bad: true},
		{name: "malformed json", body: gate(`{"status":"ready","ship":`), bad: true},
		{name: "no gate section", body: "# Test\n\n## What was verified\n\nran tests\n"},
		{name: "unfilled skeleton", body: buildTestSkeleton},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
			writeTestCanvas(t, root, md, tc.body)
			if got, err := testGateShipNone(root, md); got != tc.want || (err != nil) != tc.bad {
				t.Fatalf("testGateShipNone = (%v, %v), want declared=%v, error=%v for canvas:\n%s", got, err, tc.want, tc.bad, tc.body)
			}
		})
	}
}

// TestTestGateShipNoneMissingCanvas: a run whose build never wrote
// test.md carries no signal, so push keeps its existing behaviour.
func TestTestGateShipNoneMissingCanvas(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	if got, err := testGateShipNone(root, md); got || err != nil {
		t.Fatalf("testGateShipNone = (%v, %v), want (false, nil) for a missing canvas", got, err)
	}
}

// TestTestFileStampedAcceptsShipNone: a valid no-ship declaration keeps
// the test file ready.
func TestTestFileStampedAcceptsShipNone(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	writeTestCanvas(t, root, md, `# Test

## Gate

`+"```json"+`
{"status":"ready","ship":"none"}
`+"```"+`

## What was verified

ran `+"`go test ./...`"+`

## What wasn't verified

nothing — the run ships no project change
`)
	ok, err := testFileStamped(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected the advance gate to accept a ready no-ship gate")
	}
}

// writeTestCanvas seeds build's test.md under root.
func writeTestCanvas(t *testing.T, root string, md *run.Metadata, body string) {
	t.Helper()
	writeBuildCanvas(t, root, md, "test.md", body)
}

// writeBuildCanvas seeds one of build's content files under root.
func writeBuildCanvas(t *testing.T, root string, md *run.Metadata, name, body string) {
	t.Helper()
	path := filepath.Join(root, run.ContentFilePath(md.Project, md.ID, "build", name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testFileStamped is the test.md half of build's derived gate: the
// file's own stamped check, as canvasFileProblems applies it.
func testFileStamped(root string, md *run.Metadata) (bool, error) {
	body, err := os.ReadFile(filepath.Join(root, run.ContentFilePath(md.Project, md.ID, "build", "test.md")))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return canvasFileProblem(string(body), "build", "test.md") == "", nil
}

func writeStageCanvas(t *testing.T, root string, md *run.Metadata, stage, body string) {
	t.Helper()
	path := filepath.Join(root, run.ContentPath(md.Project, md.ID, stage))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// stageGateLines names the fence parseStageGate reads, as the canvas
// renders that block's data-lines: the first Gate section's first closed
// JSON fence, markers included.
func TestStageGateLinesNameTheParsedFence(t *testing.T) {
	long := "{\n  \"status\": \"ready\",\n  \"review_files\": [\n    {\"path\": \"a.go\", \"reason\": \"r\"}\n  ]\n}\n"
	for _, tc := range []struct {
		name       string
		body       string
		start, end int
		ok         bool
	}{
		{"plain", "# T\n\n## Gate\n\n```json\n" + long + "```\n\n## After\n", 5, 12, true},
		{"prose and an earlier fence elsewhere", "# T\n\n```json\n{}\n```\n\n## Gate\n\nSays why.\n\n```json\n" + long + "```\n\n```json\n{}\n```\n", 11, 18, true},
		{"first Gate heading wins", "## Gate\n```json\n{\"status\":\"ready\"}\n```\n## Gate\n```json\n" + long + "```\n", 2, 4, true},
		{"no gate", "# T\n\n## Problem\n\n```json\n{}\n```\n", 0, 0, false},
		{"unclosed in its section", "## Gate\n```json\n{}\n## Next\n```\n", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end, ok := stageGateLines(tc.body)
			if start != tc.start || end != tc.end || ok != tc.ok {
				t.Fatalf("stageGateLines = (%d, %d, %v), want (%d, %d, %v)", start, end, ok, tc.start, tc.end, tc.ok)
			}
			if !ok {
				return
			}
			html := md.RenderWith(tc.body, md.Options{Anchored: true})
			if want := fmt.Sprintf(`<pre data-lines="%d-%d"`, start, end); !strings.Contains(html, want) {
				t.Errorf("the canvas renders no %s:\n%s", want, html)
			}
		})
	}
}
