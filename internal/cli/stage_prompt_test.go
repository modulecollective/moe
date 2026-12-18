package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/stylesheet"
	"github.com/modulecollective/moe/internal/twin"
)

// TestStageLocationSectionSDLC pins the rendered header for each sdlc
// stage. The header is the agent-facing replacement for the
// neighbor-command prose the fragments used to carry; pinning the
// expected substrings catches a future rendering bug at build time
// rather than at "operator complained the agent said the wrong thing."
func TestStageLocationSectionSDLC(t *testing.T) {
	md := &run.Metadata{Project: "p", ID: "r", Workflow: "sdlc"}
	cases := []struct {
		stage string
		want  []string
		deny  []string
	}{
		{
			stage: "design",
			want: []string{
				"## Stage location",
				"Workflow: sdlc — **design** → build → review → push",
				"You are at: design",
				"Next stage: build",
				"`moe sdlc build p/r`.",
			},
			deny: []string{"Previous stage"},
		},
		{
			stage: "build",
			want: []string{
				"Workflow: sdlc — design → **build** → review → push",
				"You are at: build",
				"Previous stage: design",
				"Next stage: review",
				"`moe sdlc review p/r`.",
			},
		},
		{
			stage: "review",
			want: []string{
				"Workflow: sdlc — design → build → **review** → push",
				"You are at: review",
				"Previous stage: build",
				"Next stage: push",
				"`moe sdlc push p/r`.",
			},
		},
		{
			stage: "push",
			want: []string{
				"Workflow: sdlc — design → build → review → **push**",
				"You are at: push",
				"Previous stage: review",
			},
			deny: []string{"Next stage"},
		},
	}
	for _, tc := range cases {
		got := stageLocationSection(md, tc.stage)
		for _, sub := range tc.want {
			if !strings.Contains(got, sub) {
				t.Errorf("stage %q: missing %q in:\n%s", tc.stage, sub, got)
			}
		}
		for _, sub := range tc.deny {
			if strings.Contains(got, sub) {
				t.Errorf("stage %q: unexpected %q in:\n%s", tc.stage, sub, got)
			}
		}
	}
}

// TestStageLocationSectionUnknownStage returns "" for stages not in
// the workflow's ladder — buildSystemPrompt then drops the section the
// same way it drops a missing fragment, instead of rendering a header
// that names a stage outside the workflow.
func TestStageLocationSectionUnknownStage(t *testing.T) {
	md := &run.Metadata{Project: "p", ID: "r", Workflow: "sdlc"}
	if got := stageLocationSection(md, "bogus"); got != "" {
		t.Errorf("expected empty for unknown stage, got:\n%s", got)
	}
}

// TestBuildSystemPromptInjectsLoreAfterTwin pins the design contract:
// the lore catalog appears right after the twin reference, before the
// operational core, so the agent reads project-specific intent first,
// then project-agnostic operational facts that build on it.
func TestBuildSystemPromptInjectsLoreAfterTwin(t *testing.T) {
	root := newTestBureaucracy(t)

	twinDir := twin.Dir(root, "tele")
	if err := os.MkdirAll(twinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(twinDir, "vision.md"), []byte("# vision\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	loreDir := lore.Dir(root)
	if err := os.MkdirAll(loreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loreDir, "entry.md"),
		[]byte("---\ntitle: Sentinel Lore Entry\napplies-when: testing prompt placement\n---\n\nbody\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	got, _, err := buildSystemPrompt(root, md, "build", "", false, "claude")
	if err != nil {
		t.Fatal(err)
	}

	twinIdx := strings.Index(got, "## Project digital twin")
	loreIdx := strings.Index(got, "## Lore (cross-project)")
	opIdx := strings.Index(got, "You are collaborating with the operator")
	if twinIdx < 0 || loreIdx < 0 || opIdx < 0 {
		t.Fatalf("missing one of the expected sections; twin=%d lore=%d op=%d in:\n%s",
			twinIdx, loreIdx, opIdx, got)
	}
	if !(twinIdx < loreIdx && loreIdx < opIdx) {
		t.Errorf("expected twin < lore < operational-core ordering; got twin=%d lore=%d op=%d",
			twinIdx, loreIdx, opIdx)
	}
	if !strings.Contains(got, "Sentinel Lore Entry") {
		t.Errorf("lore catalog missing entry title; got:\n%s", got)
	}
	if strings.Contains(got, "testing prompt placement") {
		t.Errorf("lore catalog carries the applies-when hint; got:\n%s", got)
	}
}

// seedIntentRun materialises an intent run on disk: run.json (workflow
// intent, given status) plus a canvas with the given body. Test helper
// for the intents reference section and dash tests, which read run.json
// (via run.Scan) and the canvas's first heading.
func seedIntentRun(t *testing.T, root, projectID, slug, status, canvasBody string) {
	t.Helper()
	md := &run.Metadata{
		ID:        slug,
		Project:   projectID,
		Status:    status,
		Workflow:  "intent",
		Documents: map[string]*run.Document{},
	}
	if err := run.Save(root, md); err != nil {
		t.Fatalf("save intent run %s: %v", slug, err)
	}
	path := filepath.Join(root, run.ContentPath(projectID, slug, "intent"))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(canvasBody), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestIntentsReferenceSection pins the inlined intents: each open intent
// renders under a `### `slug` — title` heading (title from the canvas's
// first heading) with its body below — that heading dropped, the rest
// demoted two levels, fenced lines left alone; closed intents are
// excluded; and a project with no open intents produces no section.
func TestIntentsReferenceSection(t *testing.T) {
	root := newTestBureaucracy(t)
	seedIntentRun(t, root, "tele", "north-star", run.StatusInProgress,
		"# Be the fastest dash\n\nThe bet body.\n\n## Done when\n\n```sh\n# not a heading\n```\n#hashtag\n")
	seedIntentRun(t, root, "tele", "retired", run.StatusClosed, "# Old direction\n\nold body\n")
	seedIntentRun(t, root, "tele", "quiet", run.StatusInProgress, "# Pure direction\n\nNo status.\n")
	if err := os.WriteFile(filepath.Join(root, run.StatusPath("tele", "north-star")), []byte("2026-11-24, pulse\n- Landed: half.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := intentsReferenceSection(root, "tele", true)
	for _, want := range []string{
		"## Project intents",
		"### `north-star` — Be the fastest dash\n\nThe bet body.\n\n#### Done when\n\n```sh\n# not a heading\n```\n#hashtag\n\n#### Status\n\n2026-11-24, pulse\n- Landed: half.\n",
		"### `quiet` — Pure direction\n\nNo status.\n",
		"review records the intent a run serves and keeps that",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("intents section missing %q in:\n%s", want, got)
		}
	}
	if strings.Count(got, "#### Status") != 1 {
		t.Errorf("only the intent with a status.md gets a Status heading:\n%s", got)
	}
	if strings.Count(got, "Be the fastest dash") != 1 {
		t.Errorf("title should render once, as the ### heading:\n%s", got)
	}
	if strings.Contains(got, "retired") || strings.Contains(got, "Old direction") || strings.Contains(got, "old body") {
		t.Errorf("closed intent must be excluded:\n%s", got)
	}

	// A project with no open intents produces no section — the empty
	// case pays zero prompt cost.
	if empty := intentsReferenceSection(root, "no-such-project", false); empty != "" {
		t.Errorf("expected empty section for a project with no open intents, got:\n%s", empty)
	}
}

// TestIntentsReferenceSectionSummary: outside review and the intent
// workflow each open intent renders as its title, the canvas's first
// paragraph and the canvas path with its line count — nothing from its
// later sections and no status.
func TestIntentsReferenceSectionSummary(t *testing.T) {
	root := newTestBureaucracy(t)
	canvas := "# Be the fastest dash\n\nThe bet body,\nwrapped.\n\nSECOND-PARA\n\n## Done when\n\nDONE-SENTINEL\n"
	seedIntentRun(t, root, "tele", "north-star", run.StatusInProgress, canvas)
	seedIntentRun(t, root, "tele", "heading-first", run.StatusInProgress, "# Heading first\n\n## Why\n\nThe reason.\n")
	if err := os.WriteFile(filepath.Join(root, run.StatusPath("tele", "north-star")), []byte("STATUS-SENTINEL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := intentsReferenceSection(root, "tele", false)
	path := filepath.Join(root, run.ContentPath("tele", "north-star", "intent"))
	for _, want := range []string{
		"## Project intents",
		"### `north-star` — Be the fastest dash\n\nThe bet body,\nwrapped.\n\nCanvas: " + path + " (10 lines)\n",
		"### `heading-first` — Heading first\n\nThe reason.\n",
		"review records the intent a run serves and keeps that",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary section missing %q in:\n%s", want, got)
		}
	}
	for _, banned := range []string{"SECOND-PARA", "DONE-SENTINEL", "Done when", "STATUS-SENTINEL", "#### Status"} {
		if strings.Contains(got, banned) {
			t.Errorf("summary section carries %q:\n%s", banned, got)
		}
	}
}

// TestBuildSystemPromptIntentsFullForReviewAndIntent: the prompt picks
// the form. Review keeps the intent a run serves and its status, and
// intent chat edits the canvas, so both get every open intent's whole
// body and nonblank status; design, build and push synthesis get the
// opening paragraph and the canvas path with its line count. Closed
// intents and other projects' intents reach none of them.
func TestBuildSystemPromptIntentsFullForReviewAndIntent(t *testing.T) {
	root := newTestBureaucracy(t)
	aimBody := "# AIM-TITLE\n\nAIM-OPENING.\n\n## Later\n\nAIM-LATER\n"
	seedIntentRun(t, root, "tele", "aim", run.StatusInProgress, aimBody)
	seedIntentRun(t, root, "tele", "spare", run.StatusInProgress, "# SPARE-TITLE\n\nSPARE-OPENING.\n\n## Later\n\nSPARE-LATER\n")
	seedIntentRun(t, root, "tele", "shut", run.StatusClosed, "# SHUT-TITLE\n\nSHUT-OPENING.\n")
	seedIntentRun(t, root, "else", "away", run.StatusInProgress, "# AWAY-TITLE\n\nAWAY-OPENING.\n")
	for slug, text := range map[string]string{"aim": "AIM-STATUS\n", "spare": "  \n"} {
		if err := os.WriteFile(filepath.Join(root, run.StatusPath("tele", slug)), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	aimPath := filepath.Join(root, run.ContentPath("tele", "aim", "intent"))
	sparePath := filepath.Join(root, run.ContentPath("tele", "spare", "intent"))
	aimCanvas := "Canvas: " + aimPath + " (" + strconv.Itoa(strings.Count(aimBody, "\n")) + " lines)"

	for _, tc := range []struct {
		workflow, id, doc string
		full              bool
	}{
		{"sdlc", "fix-it", "design", false},
		{"sdlc", "fix-it", "build", false},
		{"sdlc", "fix-it", "review", true},
		{"sdlc", "fix-it", "push", false},
		{"intent", "spare", "intent", true},
	} {
		name := tc.workflow + "/" + tc.doc
		// An unlinked run: review's full form does not hang on `serves`.
		md := &run.Metadata{ID: tc.id, Project: "tele", Workflow: tc.workflow}
		got, _, err := buildSystemPrompt(root, md, tc.doc, "", false, "claude")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		start := strings.Index(got, "## Project intents\n")
		if start < 0 {
			t.Fatalf("%s: no Project intents section in:\n%s", name, got)
		}
		section := got[start:]
		if end := strings.Index(section[1:], "\n## "); end >= 0 {
			section = section[:end+1]
		}
		for _, want := range []string{"### `aim` — AIM-TITLE", "AIM-OPENING.", "### `spare` — SPARE-TITLE", "SPARE-OPENING."} {
			if !strings.Contains(section, want) {
				t.Errorf("%s: intents section missing %q in:\n%s", name, want, section)
			}
		}
		for _, banned := range []string{"SHUT-", "AWAY-"} {
			if strings.Contains(got, banned) {
				t.Errorf("%s: prompt carries %q from a closed or foreign intent", name, banned)
			}
		}
		for _, marker := range []string{"AIM-LATER", "SPARE-LATER", "AIM-STATUS"} {
			if strings.Contains(section, marker) != tc.full {
				t.Errorf("%s: %s present=%v, want %v", name, marker, !tc.full, tc.full)
			}
		}
		// Only aim's status is nonblank, so the full form has one Status heading.
		wantStatus := 0
		if tc.full {
			wantStatus = 1
		}
		if n := strings.Count(section, "#### Status"); n != wantStatus {
			t.Errorf("%s: %d Status headings, want %d", name, n, wantStatus)
		}
		for _, want := range []string{aimCanvas, "Canvas: " + sparePath + " ("} {
			if strings.Contains(section, want) == tc.full {
				t.Errorf("%s: %q present=%v, want %v", name, want, tc.full, !tc.full)
			}
		}
	}
}

// TestKnowledgeReferenceSection: a project with knowledge/index.md gets
// one section naming its absolute path and line count; a project
// without one gets nothing.
func TestKnowledgeReferenceSection(t *testing.T) {
	root := newTestBureaucracy(t)
	index := filepath.Join(root, "projects", "tele", "knowledge", "index.md")
	if err := os.MkdirAll(filepath.Dir(index), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index, []byte("# tele knowledge\n\n- [a](topics/a.md)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := knowledgeReferenceSection(root, "tele")
	for _, want := range []string{"## Project knowledge", index + " (3 lines)", "`knowledge/topics/`"} {
		if !strings.Contains(got, want) {
			t.Errorf("knowledge section missing %q in:\n%s", want, got)
		}
	}
	if empty := knowledgeReferenceSection(root, "other"); empty != "" {
		t.Errorf("expected no section without a knowledge index, got:\n%s", empty)
	}
}

// TestIntentTitleFallsBackToSlug: a headless canvas (no `# ` heading)
// falls back to the slug rather than rendering a blank title.
func TestIntentTitleFallsBackToSlug(t *testing.T) {
	root := newTestBureaucracy(t)
	seedIntentRun(t, root, "tele", "headless", run.StatusInProgress, "no heading here, just prose\n")
	if got := intentTitle(root, "tele", "headless"); got != "headless" {
		t.Errorf("expected slug fallback %q, got %q", "headless", got)
	}
}

// TestBuildSystemPromptInjectsIntentsBetweenTwinAndLore pins the design
// contract: twin, then intents, then the knowledge line, then lore, so
// the agent reads project-specific direction between what the project
// *is* (twin) and the project-agnostic facts (lore). Also pins the
// agent plumbing: only the codex prompt names the tool-result cap.
func TestBuildSystemPromptInjectsIntentsBetweenTwinAndLore(t *testing.T) {
	root := newTestBureaucracy(t)

	twinDir := twin.Dir(root, "tele")
	if err := os.MkdirAll(twinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(twinDir, "vision.md"), []byte("# vision\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	loreDir := lore.Dir(root)
	if err := os.MkdirAll(loreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loreDir, "entry.md"),
		[]byte("---\ntitle: Sentinel\napplies-when: testing\n---\n\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedIntentRun(t, root, "tele", "aim-here", run.StatusInProgress, "# Aim here\n")
	index := filepath.Join(root, "projects", "tele", "knowledge", "index.md")
	if err := os.MkdirAll(filepath.Dir(index), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index, []byte("# tele knowledge\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	got, _, err := buildSystemPrompt(root, md, "build", "", false, "claude")
	if err != nil {
		t.Fatal(err)
	}
	twinIdx := strings.Index(got, "## Project digital twin")
	intentIdx := strings.Index(got, "## Project intents")
	knowIdx := strings.Index(got, "## Project knowledge")
	loreIdx := strings.Index(got, "## Lore (cross-project)")
	if twinIdx < 0 || intentIdx < 0 || knowIdx < 0 || loreIdx < 0 {
		t.Fatalf("missing a section; twin=%d intents=%d knowledge=%d lore=%d in:\n%s", twinIdx, intentIdx, knowIdx, loreIdx, got)
	}
	if !(twinIdx < intentIdx && intentIdx < knowIdx && knowIdx < loreIdx) {
		t.Errorf("expected twin < intents < knowledge < lore ordering; got twin=%d intents=%d knowledge=%d lore=%d", twinIdx, intentIdx, knowIdx, loreIdx)
	}
	if strings.Contains(got, "capped at about 10k tokens") {
		t.Errorf("claude prompt must not carry the codex result-cap sentence")
	}
	codex, _, err := buildSystemPrompt(root, md, "build", "", false, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(codex, "capped at about 10k tokens") {
		t.Errorf("codex prompt missing the result-cap sentence in:\n%s", codex)
	}
}

// TestBuildSystemPromptOmitsIntentsWhenNone: a project with no open
// intents produces no "## Project intents" section in the assembled
// prompt.
func TestBuildSystemPromptOmitsIntentsWhenNone(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	got, _, err := buildSystemPrompt(root, md, "build", "", false, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "## Project intents") {
		t.Errorf("expected no intents section for a project with no open intents:\n%s", got)
	}
}

// TestOutOfScopeSectionCarriesFilingContract pins the filing contract inlined in the
// prompt: the new run's design-canvas path and what makes it open, the
// lore path,
// the skill by name, and the prerequisite and live-dependency contract
// — and none of the retired checklist channels.
func TestOutOfScopeSectionCarriesFilingContract(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{Project: "tele", ID: "fix-it", Workflow: "sdlc"}
	got := followupsReferenceSection(root, md)
	for _, want := range []string{
		"## Out-of-scope work",
		"`moe-bureaucracy`",
		filepath.Join(root, "projects", "tele", "runs", "<slug>", "documents", "design", "content.md"),
		filepath.Join(root, "lore"),
		"opens each new canvas as a parked\nrun in the Backlog",
		"committed\nunopened",
		"not just a path",
		"A twin edit this run shouldn't make\nis a new run too",
		"naming the new run's slug in\nbackticks",
		"name the owner run\non the gate",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("followups reference missing %q in:\n%s", want, got)
		}
	}
	for _, deny := range []string{"followups.md", "feedback/twin.md", "feedback/lore.md", "harvest", "- [ ]"} {
		if strings.Contains(got, deny) {
			t.Errorf("followups reference still names %q:\n%s", deny, got)
		}
	}
}

// TestSystemPromptPlacesOutOfScopeBeforeOperationalCore pins that the
// assembled prompt carries the out-of-scope section, with the new run's
// canvas path, ahead of operationalCore, and names none of the retired
// channels.
func TestSystemPromptPlacesOutOfScopeBeforeOperationalCore(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	got, _, err := buildSystemPrompt(root, md, "build", "", false, "claude")
	if err != nil {
		t.Fatal(err)
	}
	followupsIdx := strings.Index(got, "## Out-of-scope work")
	opIdx := strings.Index(got, "You are collaborating with the operator")
	if followupsIdx < 0 || opIdx < 0 {
		t.Fatalf("missing sections; followups=%d op=%d in:\n%s", followupsIdx, opIdx, got)
	}
	if !(followupsIdx < opIdx) {
		t.Errorf("followups nudge must precede operationalCore; followups=%d op=%d",
			followupsIdx, opIdx)
	}
	wantPath := filepath.Join(root, run.ContentPath(md.Project, "<slug>", "design"))
	if !strings.Contains(got, wantPath) {
		t.Errorf("followups nudge missing the new run canvas path %q in:\n%s", wantPath, got)
	}
	// Item 10 of the design: no rendered stage prompt names the retired
	// channels.
	for _, deny := range []string{"followups.md", "feedback/lore.md", "feedback/twin.md", "harvest"} {
		if strings.Contains(got, deny) {
			t.Errorf("rendered prompt still names %q", deny)
		}
	}
}

// TestStageLocationSectionUnknownWorkflow returns "" for an unregistered
// workflow rather than a partial header. Symmetric with the unknown-
// stage case — both are upstream data bugs and both should surface as
// "no header" rather than wrong header.
func TestStageLocationSectionUnknownWorkflow(t *testing.T) {
	md := &run.Metadata{Project: "p", ID: "r", Workflow: "bogus"}
	if got := stageLocationSection(md, "build"); got != "" {
		t.Errorf("expected empty for unknown workflow, got:\n%s", got)
	}
}

// TestOperationalCoreCanvasPathIsAbsoluteAcrossStages pins the canvas
// path operationalCore renders. Under the cwd-inversion shape both
// code-bearing and document-only stages name the canvas at its
// absolute bureaucracy path. Build reaches it because cwd is
// the bureaucracy session worktree (the clone is reached via
// --add-dir for source edits), so the agent's natural write target
// matches the path MoE reads back at commit time.
//
// Trace-recording paths (followups, twin feedback, lore feedback)
// used to be checked here too; that guidance now lives in the
// moe-bureaucracy skill so the prompt itself only carries the
// always-on framing.
func TestOperationalCoreCanvasPathIsAbsoluteAcrossStages(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}

	wantDocOnly := filepath.Join(root, run.ContentPath(md.Project, md.ID, "design"))
	docOnly := operationalCore(root, md, "design", "", false)
	if !strings.Contains(docOnly, wantDocOnly) {
		t.Errorf("doc-only prompt missing absolute canvas path %q:\n%s", wantDocOnly, docOnly)
	}

	build := operationalCore(root, md, "build", "/sandbox/clones/tele/fix-it", false)
	for _, name := range []string{"code.md", "test.md"} {
		want := filepath.Join(root, run.ContentFilePath(md.Project, md.ID, "build", name))
		if !strings.Contains(build, want) {
			t.Errorf("build prompt missing absolute canvas path %q:\n%s", want, build)
		}
	}
	// The legacy `./.moe-run/` shuttle paths must not leak back into
	// the prompt — they belong to the removed clone-canvas indirection.
	for _, deny := range []string{"./.moe-run/", ".moe-run/documents", ".moe-run/followups", ".moe-run/feedback"} {
		if strings.Contains(build, deny) {
			t.Errorf("build prompt still names shuttle path %q:\n%s", deny, build)
		}
	}
}

// TestOperationalCoreReadOnlySandboxParagraph pins the two variants of
// the clone paragraph. A strict-boundary stage (design, chat, pulse,
// twin) used to inherit the writable wording — "additional writable
// directory … where you read and edit the project's code" — and then
// had to contradict it in its own fragment, which only sdlc/design.md
// actually did. Rendering the honest paragraph centrally is what lets
// twin's six fragments say nothing about the sandbox at all.
//
// The writable leg covers build, whose agent edits the project clone.
func TestOperationalCoreReadOnlySandboxParagraph(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "pass", Project: "moe", Workflow: "sdlc"}
	clone := "/sandbox/clones/moe/pass"

	readOnly := operationalCore(root, md, "design", clone, true)
	if !strings.Contains(readOnly, clone) {
		t.Fatalf("read-only prompt must still name the clone path:\n%s", readOnly)
	}
	for _, want := range []string{"exposed read-only", "refuses to close"} {
		if !strings.Contains(readOnly, want) {
			t.Errorf("read-only prompt missing %q:\n%s", want, readOnly)
		}
	}
	for _, deny := range []string{"additional writable", "read and edit the project's code"} {
		if strings.Contains(readOnly, deny) {
			t.Errorf("read-only prompt still carries writable wording %q:\n%s", deny, readOnly)
		}
	}

	writable := operationalCore(root, md, "build", clone, false)
	if !strings.Contains(writable, "additional writable") {
		t.Errorf("writable prompt lost its wording:\n%s", writable)
	}
	if strings.Contains(writable, "exposed read-only") {
		t.Errorf("writable prompt leaked the read-only wording:\n%s", writable)
	}
	documentOnly := operationalCore(root, md, "design", "", true)
	for name, got := range map[string]string{
		"document-only": documentOnly,
		"read-only":     readOnly,
		"writable":      writable,
	} {
		for _, want := range []string{
			"The harness commits run artifacts after the turn",
			"never run `git add` or `git commit` in the bureaucracy worktree",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s prompt missing no-commit guard %q:\n%s", name, want, got)
			}
		}
	}

	// Document-only stages have no clone, so neither paragraph renders.
	if strings.Contains(documentOnly, "exposed read-only") {
		t.Errorf("no clone means no sandbox paragraph:\n%s", documentOnly)
	}
}

// TestOperationalCoreNamesMoeContextSkill pins the always-on read cue:
// every stage's operationalCore points the agent at the moe-context
// skill for prior-run canvases / transcripts / journal slicing. Sibling
// to the per-trace-channel cues that point at moe-bureaucracy from
// twin / lore / followups sections — those name the *write* skill, this
// names the *read* skill in the always-on framing.
func TestOperationalCoreNamesMoeContextSkill(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	for _, stage := range []string{"design", "build"} {
		clone := ""
		if stage == "build" {
			clone = "/sandbox/clones/tele/fix-it"
		}
		got := operationalCore(root, md, stage, clone, false)
		for _, want := range []string{
			"`moe-context`",
			"prior run",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("stage %q: operationalCore missing %q in:\n%s", stage, want, got)
			}
		}
	}
}

// TestOperationalCoreNoLongerCarriesTraceBlocks pins the moe-bureaucracy
// skill extraction: the three trace-recording paragraphs (twin
// observations, portable lore, followups) are out of the per-turn
// prompt and live in the skill's progressive-disclosure body. A
// regression that reinlines them undoes the token savings the
// adopt-agent-skills run shipped to claw back.
func TestOperationalCoreNoLongerCarriesTraceBlocks(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}

	for _, stage := range []string{"design", "build"} {
		clone := ""
		if stage == "build" {
			clone = "/sandbox/clones/tele/fix-it"
		}
		got := operationalCore(root, md, stage, clone, false)
		// Phrases that anchor the three extracted paragraphs.
		for _, deny := range []string{
			"belongs in the digital",
			"`moe twin reflect`",
			"belongs in `lore/`",
			"applies-when:",
			"out of scope for this cycle",
			"compose-tailscale-binds",
		} {
			if strings.Contains(got, deny) {
				t.Errorf("stage %q: trace-recording phrase %q reinlined into operationalCore:\n%s", stage, deny, got)
			}
		}
		// Negative path check: the trace-recording file paths must not
		// appear in operationalCore either, since they only made sense
		// alongside their now-extracted prose.
		for _, deny := range []string{
			filepath.Join(root, run.ContentPath(md.Project, "<slug>", "design")),
		} {
			if strings.Contains(got, deny) {
				t.Errorf("stage %q: trace-recording path %q reinlined into operationalCore:\n%s", stage, deny, got)
			}
		}
	}
}

// TestStageLocationSectionSingleStage exercises the single-stage / no-
// runnable-verb branch: intent registers `intent` as its only stage and
// has no `moe intent intent` verb, so the header renders the ladder and
// the you-are-at line without a chain-prompt invocation hint and
// without prev/next lines.
func TestStageLocationSectionSingleStage(t *testing.T) {
	md := &run.Metadata{Project: "p", ID: "r", Workflow: "intent"}
	got := stageLocationSection(md, "intent")
	wantSubs := []string{
		"## Stage location",
		"Workflow: intent — **intent**",
		"You are at: intent",
	}
	for _, sub := range wantSubs {
		if !strings.Contains(got, sub) {
			t.Errorf("missing %q in:\n%s", sub, got)
		}
	}
	for _, sub := range []string{"Previous stage", "Next stage", "chain prompt will offer"} {
		if strings.Contains(got, sub) {
			t.Errorf("unexpected %q in:\n%s", sub, got)
		}
	}
}

// TestProjectAgentsGuidance pins the path-mention shape that replaced
// the body-inline approach. The agent's cwd doesn't reach the clone
// under the cwd-inversion shape, so the prompt names the absolute
// path to the project's AGENTS.md / CLAUDE.md and trusts the agent
// to read it on its first relevant action. Inlining the body would
// pay the cost on every turn even when the guidance never got read;
// the path mention is one short paragraph.
//
// Misroute = the project's ground rules silently vanish from the
// agent's context.
func TestProjectAgentsGuidance(t *testing.T) {
	clone := t.TempDir()
	if err := os.WriteFile(filepath.Join(clone, "AGENTS.md"), []byte("stdlib only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, "CLAUDE.md"), []byte("internal/git is the sole seam\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := projectAgentsGuidance(clone)
	for _, want := range []string{
		"## Project guidance",
		clone,
		filepath.Join(clone, "AGENTS.md"),
		filepath.Join(clone, "CLAUDE.md"),
		"Read it before",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// AGENTS.md listed first so its path mention precedes CLAUDE.md's.
	if strings.Index(got, "AGENTS.md") > strings.Index(got, "CLAUDE.md") {
		t.Errorf("AGENTS.md must precede CLAUDE.md:\n%s", got)
	}
	// The file bodies must NOT be inlined — that's the whole reason
	// for the path-mention rewrite.
	for _, deny := range []string{"stdlib only", "internal/git is the sole seam"} {
		if strings.Contains(got, deny) {
			t.Errorf("file body %q must not be inlined into prompt:\n%s", deny, got)
		}
	}

	emptyClone := t.TempDir()
	if got := projectAgentsGuidance(emptyClone); got != "" {
		t.Errorf("expected empty string when no files, got %q", got)
	}

	if got := projectAgentsGuidance(""); got != "" {
		t.Errorf("expected empty string for empty clonePath, got %q", got)
	}

	onlyClaude := t.TempDir()
	if err := os.WriteFile(filepath.Join(onlyClaude, "CLAUDE.md"), []byte("just claude\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = projectAgentsGuidance(onlyClaude)
	if !strings.Contains(got, filepath.Join(onlyClaude, "CLAUDE.md")) {
		t.Errorf("single-file case missing CLAUDE.md path: %q", got)
	}
	if strings.Contains(got, "AGENTS.md") {
		t.Errorf("AGENTS.md path mentioned when file absent: %q", got)
	}
}

// writePriorRun materialises a fake prior run dir on disk: writes
// run.json with the given metadata, plus a content.md per docID
// listed in docs, plus followups.md when withFollowups is true. Test
// helper for priorRunsSection — the section reads run.json (status,
// chain pointer) and globs documents/*/content.md, so the fakes need
// to match those shapes.
func writePriorRun(t *testing.T, root, projectID, slug, status, reopenOf string, docs []string, withFollowups bool) {
	t.Helper()
	md := &run.Metadata{
		ID:        slug,
		Project:   projectID,
		Status:    status,
		Workflow:  "sdlc",
		ReopenOf:  reopenOf,
		Documents: map[string]*run.Document{},
	}
	if err := run.Save(root, md); err != nil {
		t.Fatalf("save prior run %s: %v", slug, err)
	}
	for _, doc := range docs {
		path := filepath.Join(root, run.ContentPath(projectID, slug, doc))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("# "+doc+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if withFollowups {
		// A run from before ideas were filed directly: its followups.md
		// stays on disk as history and the prompt does not list it.
		path := filepath.Join(root, run.Dir(projectID, slug), "followups.md")
		if err := os.WriteFile(path, []byte("- something\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPriorRunsSectionSingleDeep: a reopen with one prior names the
// prior's slug, its status, and the absolute paths to each existing
// documents/<doc>/content.md, and not an old followups.md. This is the
// common case — most reopens are one level deep.
func TestPriorRunsSectionSingleDeep(t *testing.T) {
	root := newTestBureaucracy(t)
	writePriorRun(t, root, "tele", "fix-it", run.StatusClosed, "",
		[]string{"design", "review"}, true)
	md := &run.Metadata{
		ID:       "fix-it-2026-05-27",
		Project:  "tele",
		Workflow: "sdlc",
		ReopenOf: "fix-it",
	}
	got := priorRunsSection(root, md)
	wantSubs := []string{
		"## Prior runs",
		"This run is a reopen.",
		"Listed most-recent first",
		"`fix-it` (status: closed):",
		filepath.Join(root, run.ContentPath("tele", "fix-it", "design")),
		filepath.Join(root, run.ContentPath("tele", "fix-it", "review")),
	}
	for _, want := range wantSubs {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "followups.md") {
		t.Errorf("prior runs section lists followups.md:\n%s", got)
	}
}

// TestPriorRunsSectionTwoDeep: a chain of A → A-2 → A-3 (newest is
// the active run, A-2 is its prior, A is the grandprior) lists both
// priors with A-2 first. Order matters: the agent is told to read
// most-recent first so it sees the immediately-preceding attempt
// before deeper history.
func TestPriorRunsSectionTwoDeep(t *testing.T) {
	root := newTestBureaucracy(t)
	writePriorRun(t, root, "tele", "fix-it", run.StatusMerged, "",
		[]string{"design"}, false)
	writePriorRun(t, root, "tele", "fix-it-2", run.StatusClosed, "fix-it",
		[]string{"design", "review"}, false)
	md := &run.Metadata{
		ID:       "fix-it-3",
		Project:  "tele",
		Workflow: "sdlc",
		ReopenOf: "fix-it-2",
	}
	got := priorRunsSection(root, md)
	for _, want := range []string{
		"`fix-it-2` (status: closed):",
		"`fix-it` (status: merged):",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	idx2 := strings.Index(got, "`fix-it-2`")
	idx1 := strings.Index(got, "`fix-it` ")
	if !(idx2 >= 0 && idx1 > idx2) {
		t.Errorf("expected fix-it-2 before fix-it (most-recent first); fix-it-2=%d fix-it=%d in:\n%s",
			idx2, idx1, got)
	}
}

// TestPriorRunsSectionAbsentForNonReopen: a fresh run with no
// ReopenOf produces no section, so non-reopen runs pay zero prompt
// cost. Pinned because the slot is conditional in buildSystemPrompt
// and the negative case is the common case.
func TestPriorRunsSectionAbsentForNonReopen(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fresh", Project: "tele", Workflow: "sdlc"}
	if got := priorRunsSection(root, md); got != "" {
		t.Errorf("expected empty section for non-reopen, got:\n%s", got)
	}
}

// TestPriorRunsSectionStopsOnBrokenChain: if a prior's run.json
// can't be loaded (missing dir, corrupt json, etc.) the walk stops
// rather than failing the whole prompt. The walk so far still
// renders; downstream priors are silently dropped. Failing-soft
// matches every other prompt section's behaviour.
func TestPriorRunsSectionStopsOnBrokenChain(t *testing.T) {
	root := newTestBureaucracy(t)
	writePriorRun(t, root, "tele", "fix-it", run.StatusClosed, "missing-grandprior",
		[]string{"design"}, false)
	md := &run.Metadata{
		ID:       "fix-it-2",
		Project:  "tele",
		Workflow: "sdlc",
		ReopenOf: "fix-it",
	}
	got := priorRunsSection(root, md)
	if !strings.Contains(got, "`fix-it` (status: closed):") {
		t.Errorf("loaded prior must still render:\n%s", got)
	}
	if strings.Contains(got, "missing-grandprior") {
		t.Errorf("broken chain link must not appear:\n%s", got)
	}
}

// TestBuildSystemPromptIncludesPriorRunsAfterProjectGuidance pins
// the slot order: lineage lands after project AGENTS.md guidance so
// the agent reads project ground rules first, then run-specific
// history. Sequence is checked by substring index, not exact string
// match, so the test stays robust to prose edits.
func TestBuildSystemPromptIncludesPriorRunsAfterProjectGuidance(t *testing.T) {
	root := newTestBureaucracy(t)
	writePriorRun(t, root, "tele", "fix-it", run.StatusClosed, "",
		[]string{"design"}, false)
	md := &run.Metadata{
		ID:       "fix-it-2",
		Project:  "tele",
		Workflow: "sdlc",
		ReopenOf: "fix-it",
	}
	clone := t.TempDir()
	if err := os.WriteFile(filepath.Join(clone, "AGENTS.md"), []byte("stdlib only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _, err := buildSystemPrompt(root, md, "build", clone, false, "claude")
	if err != nil {
		t.Fatal(err)
	}
	projIdx := strings.Index(got, "## Project guidance")
	priorIdx := strings.Index(got, "## Prior runs")
	if projIdx < 0 || priorIdx < 0 {
		t.Fatalf("missing sections; project=%d prior=%d in:\n%s", projIdx, priorIdx, got)
	}
	if !(projIdx < priorIdx) {
		t.Errorf("project guidance must precede prior runs; project=%d prior=%d",
			projIdx, priorIdx)
	}
}

// TestOperationalCoreNamesProjectCommitDirs: the read-only-context
// sentence tells the agent every bureaucracy path outside the run is
// off-limits, so the dirs that *do* ride the turn commit need naming —
// otherwise a stage that writes a chore assumes it dropped. Rendered
// from stageCommitPaths, so it appears exactly where staging does.
func TestOperationalCoreNamesProjectCommitDirs(t *testing.T) {
	root := newTestBureaucracy(t)
	cases := []struct {
		workflow string
		docID    string
		want     []string
		absent   bool
	}{
		{workflow: sdlcWorkflow, docID: "build",
			want: []string{
				"projects/tele/hooks", "projects/tele/chores", "projects/tele/knowledge",
				"projects/tele/digital-twin",
				"projects/tele/runs/fix-it/model-stylesheet.css",
				"proposed model/backend selection: a full replacement for the root `model-stylesheet.css`",
				"moe applies it when this run ships",
				"Stage selection uses the active root and optional project stylesheets",
				// The knowledge line has to invite, not just permit —
				// nothing else tells an agent a durable domain fact has a
				// home, or that the close gate polices the tree's shape.
				"on your own initiative",
				"orphaned topics, broken links,\nempty docs, dangling cross-references",
				// The twin cue points at the skill that carries the
				// writing contract; the routing sentence still has to
				// name the out-of-scope channel so the two don't blur.
				"`moe-twin` skill has the writing contract",
				"`lore/`; a twin edit you can see but this run shouldn't make, and\nother work worth doing later → a new run's canvas",
			}},
		// Every other workflow stages nothing under projects/<p>/ —
		// no carve-out sentence.
	}
	for _, tc := range cases {
		md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: tc.workflow}
		got, _, err := buildSystemPrompt(root, md, tc.docID, "", false, "claude")
		if err != nil {
			t.Fatal(err)
		}
		if tc.absent {
			if strings.Contains(got, "The exception:") {
				t.Errorf("workflow %q should not advertise extra commit dirs:\n%s", tc.workflow, got)
			}
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("workflow %q prompt missing %q:\n%s", tc.workflow, want, got)
			}
		}
	}
}

func TestSDLCPromptsAuthorizeProposedStylesheet(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: sdlcWorkflow}
	wf, err := lookupWorkflow(sdlcWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range wf.Stages() {
		for _, readOnly := range []bool{false, true} {
			got, _, err := buildSystemPrompt(root, md, stage, "/sandbox/clone", readOnly, "claude")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"session\nworktree. This turn's commit",
				"projects/tele/hooks", "projects/tele/chores", "projects/tele/knowledge",
				"projects/tele/digital-twin", "projects/tele/runs/fix-it/" + stylesheet.FileName,
				"never run `git add` or `git commit` in the bureaucracy worktree",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("%s readOnly=%t prompt missing %q", stage, readOnly, want)
				}
			}
		}
	}
	for _, workflow := range []string{chatWorkflow, "pulse", "idea"} {
		got := operationalCore(root, &run.Metadata{ID: "fix-it", Project: "tele", Workflow: workflow}, workflow, "", false)
		if strings.Contains(got, stylesheet.FileName) {
			t.Errorf("%s prompt grants stylesheet write", workflow)
		}
	}
}

// TestSDLCPromptsDoNotRevokeProjectCommitDirs pins the assembled permission
// boundary: the operational core advertises the sdlc-only project trees, so a
// stage fragment must not later reduce the bureaucracy write surface to the
// canvas alone.
func TestSDLCPromptsDoNotRevokeProjectCommitDirs(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: sdlcWorkflow}
	wf, err := lookupWorkflow(sdlcWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	for _, docID := range wf.Stages() {
		got, _, err := buildSystemPrompt(root, md, docID, "", false, "claude")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "only document you should write to") {
			t.Errorf("%s prompt revokes its project commit dirs:\n%s", docID, got)
		}
		if !strings.Contains(got, "projects/tele/digital-twin") {
			t.Errorf("%s prompt does not advertise its project commit dirs:\n%s", docID, got)
		}
	}
}

func TestRexGuidanceInSharedPromptsWithoutRex(t *testing.T) {
	root := newTestBureaucracy(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// Leave git available for journal reads, but no Rex executable or server.
	binDir := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("REX_RUNTIME_DIR", t.TempDir())
	for _, backend := range []string{"claude", "codex"} {
		for _, tc := range []struct {
			workflow string
			stage    string
		}{
			{sdlcWorkflow, "design"}, {sdlcWorkflow, "build"}, {sdlcWorkflow, "review"},
			{"intent", "intent"}, {"pulse", "pulse"},
		} {
			t.Run(backend+"/"+tc.workflow+"/"+tc.stage, func(t *testing.T) {
				md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: tc.workflow}
				s := &stageSession{md: md}
				if err := s.materializeSkills(root, t.TempDir()); err != nil {
					t.Fatal(err)
				}
				prompt, _, err := buildSystemPrompt(root, md, tc.stage, "", true, backend)
				if err != nil {
					t.Fatal(err)
				}
				for _, want := range []string{"Before using Rex for MoE work, read the `moe-rex`", "`rex skill show`", "not expand stage permissions"} {
					if !strings.Contains(prompt, want) {
						t.Errorf("prompt missing %q", want)
					}
				}
				if strings.Contains(prompt, "# Rex in MoE") {
					t.Error("full skill inlined into prompt")
				}
			})
		}
	}
}

// TestStageLocationSectionOnAPushedBuild: a pushed run's build turn is
// told its PR is open and a raw `git push` is the wrong move; no other
// stage or status gets the paragraph.
func TestStageLocationSectionOnAPushedBuild(t *testing.T) {
	const marker = "This run is already pushed and its PR is open."
	pushed := &run.Metadata{Project: "moe", ID: "fix", Workflow: "sdlc", Status: run.StatusPushed}
	open := &run.Metadata{Project: "moe", ID: "fix", Workflow: "sdlc", Status: run.StatusInProgress}

	got := stageLocationSection(pushed, "build")
	if !strings.Contains(got, marker) || !strings.Contains(got, "Do not run `git push`") || !strings.Contains(got, "`moe sdlc review --ship moe/fix`") {
		t.Errorf("pushed build block =\n%s\nwant the paragraph", got)
	}
	if got := stageLocationSection(open, "build"); strings.Contains(got, marker) {
		t.Errorf("in-progress build block =\n%s\nwant no paragraph", got)
	}
	if got := stageLocationSection(pushed, "review"); strings.Contains(got, marker) {
		t.Errorf("pushed review block =\n%s\nwant no paragraph", got)
	}
}

// Every stage's prompt tells the agent what the board draws beyond text,
// in both canvas forms: the file form and the directory form.
func TestOperationalCoreNamesDiagramsAndImages(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	for _, doc := range []string{"design", "build"} {
		got := operationalCore(root, md, doc, "", false)
		for _, want := range []string{
			"A fenced `mermaid` block draws as a diagram on the canvas page\n(no mindmap, architecture or math)",
			"`![alt](name.png)` shows an\nimage file saved beside the Markdown file that names it (.png, .jpg,\n.jpeg, .gif, .webp or .svg).",
			stageFolderKeepRule,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s prompt missing %q:\n%s", doc, want, got)
			}
		}
	}
}

// stageFolderKeepRule is the prompt's statement of what pruneStageFolder
// deletes.
const stageFolderKeepRule = "Nothing else in the canvas's folder is\nkept: other files there are deleted when the turn is committed."

// The keep rule reaches the assembled prompt of both backends, in both
// canvas forms.
func TestBuildSystemPromptStatesStageFolderKeepRule(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	for _, agentName := range []string{"claude", "codex"} {
		for _, doc := range []string{"design", "build"} {
			got, _, err := buildSystemPrompt(root, md, doc, "", false, agentName)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(got, stageFolderKeepRule) != 1 {
				t.Errorf("%s/%s prompt states the keep rule %d times, want 1", agentName, doc, strings.Count(got, stageFolderKeepRule))
			}
		}
	}
}

// Every stage shape states the scratch boundary once: doc-only,
// read-only source and writable source.
func TestOperationalCoreStatesScratchOnce(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	for name, got := range map[string]string{
		"doc-only":  operationalCore(root, md, "design", "", false),
		"read-only": operationalCore(root, md, "review", "/sandbox/clone", true),
		"writable":  operationalCore(root, md, "build", "/sandbox/clone", false),
	} {
		if n := strings.Count(got, "`$TMPDIR` is a private directory for this agent process."); n != 1 {
			t.Errorf("%s: scratch boundary stated %d times:\n%s", name, n, got)
		}
		if !strings.Contains(got, "MoE deletes it when the agent exits") {
			t.Errorf("%s: scratch lifetime missing", name)
		}
	}
}
