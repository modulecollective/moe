package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// writeThread drops a minimal thread file into the run/stage's
// documents dir so the renderer has something to print.
func writeThread(t *testing.T, root, project, runID, stage, agent string, lines []string) {
	t.Helper()
	dir := filepath.Join(root, run.DocDir(project, runID, stage))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "thread-"+agent+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLogRegisteredOnEveryWorkflow: every workflow whose runs land a
// thread-*.jsonl transcript grows a `log` subcommand on its group.
// Skipping a workflow drops the shared shape — this test is the
// tripwire, mirroring TestCatRegisteredOnEveryWorkflow.
func TestLogRegisteredOnEveryWorkflow(t *testing.T) {
	for _, wf := range []string{"intent", "sdlc", "chat"} {
		g, err := lookupGroup(wf)
		if err != nil {
			t.Fatalf("workflow %q not registered as a group: %v", wf, err)
		}
		if g.Lookup("log") == nil {
			t.Fatalf("workflow %q has no `log` subcommand registered", wf)
		}
	}
}

func TestMoeLog_RequiresStageForMultiStage(t *testing.T) {
	newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	for _, args := range [][]string{
		{"sdlc", "log"},
		{"sdlc", "log", "moe"},
		{"sdlc", "log", "moe", "demo-run", "design", "extra"},
	} {
		var out, errb bytes.Buffer
		code := Run(args, &out, &errb)
		if code != 2 {
			t.Errorf("args=%v: exit=%d, want 2; stderr=%q", args, code, errb.String())
		}
		if !strings.Contains(errb.String(), "usage:") {
			t.Errorf("args=%v: expected usage in stderr, got %q", args, errb.String())
		}
	}
}

func TestMoeLog_UnknownRun(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	// project.json exists but the named run does not.
	trailerstest.SeedRun(t, root, "moe", "some-other-run", "sdlc", run.StatusInProgress)

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "moe/missing-run", "design"}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "does not exist") {
		t.Errorf("expected 'does not exist' in stderr, got %q", errb.String())
	}
}

func TestMoeLog_UnknownProject(t *testing.T) {
	newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "nope/demo-run", "design"}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "not registered") {
		t.Errorf("expected 'not registered' in stderr, got %q", errb.String())
	}
}

func TestMoeLog_RendersClaudeThread(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "moe", "demo-run", "sdlc", run.StatusInProgress)
	writeThread(t, root, "moe", "demo-run", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"assistant","timestamp":"2026-05-16T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"hi back"}]}}`,
	})

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "moe/demo-run", "design"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d, want 0; stderr=%q", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"user", "hello", "assistant", "hi back"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\n---output---\n%s", want, got)
		}
	}
}

func TestMoeLog_StagePicksThatStage(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "moe", "demo-run", "sdlc", run.StatusInProgress)
	writeThread(t, root, "moe", "demo-run", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"in design"}}`,
	})
	writeThread(t, root, "moe", "demo-run", "build", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"in build"}}`,
	})

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "moe/demo-run", "build"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d, want 0; stderr=%q", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "in build") {
		t.Errorf("expected 'in build' from the build stage, got %q", got)
	}
	if strings.Contains(got, "in design") {
		t.Errorf("did not expect design content when 'build' stage was requested, got %q", got)
	}
}

func TestMoeLog_NoTranscriptForStage(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "moe", "demo-run", "sdlc", run.StatusInProgress)
	writeThread(t, root, "moe", "demo-run", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"x"}}`,
	})

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "moe/demo-run", "build"}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), `no transcript for stage "build"`) {
		t.Errorf("expected 'no transcript for stage \"build\"' in stderr, got %q", errb.String())
	}
}

func TestMoeLog_AgentFlagPins(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "moe", "demo-run", "sdlc", run.StatusInProgress)
	writeThread(t, root, "moe", "demo-run", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"claude-side"}}`,
	})
	writeThread(t, root, "moe", "demo-run", "design", "codex", []string{
		`{"timestamp":"2026-05-16T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex-side"}]}}`,
	})

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "--agent", "claude", "moe/demo-run", "design"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d; stderr=%q", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "claude-side") {
		t.Errorf("expected claude content, got %q", got)
	}
	if strings.Contains(got, "codex-side") {
		t.Errorf("did not expect codex content when --agent claude was pinned, got %q", got)
	}
}

func TestMoeLog_CodexOversizedRecord(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")
	trailerstest.SeedRun(t, root, "moe", "demo-run", "sdlc", run.StatusInProgress)
	writeThread(t, root, "moe", "demo-run", "design", "codex", []string{
		`{"type":"event_msg","payload":{"type":"item_completed","padding":"` + strings.Repeat("x", 9*1024*1024) + `"}}`,
		`{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"visible after oversized record"}]}}`,
	})
	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "--agent", "codex", "moe/demo-run", "design"}, &out, &errb)
	if code != 0 || errb.Len() != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	for _, want := range []string{"visible after oversized record", "gpt-6.2-sol"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q: %s", want, out.String())
		}
	}
}

func TestMoeLog_AmbiguousAgentRefuses(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	trailerstest.SeedRun(t, root, "moe", "demo-run", "sdlc", run.StatusInProgress)
	writeThread(t, root, "moe", "demo-run", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"claude-side"}}`,
	})
	writeThread(t, root, "moe", "demo-run", "design", "codex", []string{
		`{"timestamp":"2026-05-16T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex-side"}]}}`,
	})

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "moe/demo-run", "design"}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "both claude and codex transcripts") {
		t.Errorf("expected ambiguity refusal in stderr, got %q", errb.String())
	}
	if !strings.Contains(errb.String(), "--agent") {
		t.Errorf("expected --agent hint in stderr, got %q", errb.String())
	}
	if out.Len() != 0 {
		t.Errorf("expected no stdout on refusal, got %q", out.String())
	}
}

func TestMoeLog_BadAgentFlag(t *testing.T) {
	newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "--agent", "gpt", "moe/demo-run", "design"}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit=%d, want 2; stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "--agent must be claude or codex") {
		t.Errorf("expected agent rejection, got %q", errb.String())
	}
}

// TestMoeLog_WrongWorkflow: pointing `moe <wf> log` at a run that
// belongs to another workflow refuses loudly and points at the right
// verb — mirrors TestCatWrongWorkflow.
func TestMoeLog_WrongWorkflow(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"chat", "log", "tele/fix-it", "chat"}, &out, &errb)
	if code != 1 {
		t.Fatalf("expected exit=1 on wrong-workflow, got %d; stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "fix-it is a sdlc run, use 'moe sdlc log'") {
		t.Fatalf("expected wrong-workflow error pointing at sdlc, got: %q", errb.String())
	}
}

// TestMoeLog_RetiredWorkflowRenders: the transcript of a run whose
// workflow was retired is JSONL on disk — no error message can stand in
// for it, so the verb the operator typed renders it rather than naming
// a command the binary rejects.
func TestMoeLog_RetiredWorkflowRenders(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	seedRetiredRun(t, root, "tele", "amp-code", "kb", "research", "summarize")
	writeThread(t, root, "tele", "amp-code", "research", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"retired body"}}`,
	})
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "tele/amp-code", "research"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "retired body") {
		t.Fatalf("expected the retired run's transcript, got: %q", out.String())
	}
}

// TestMoeLog_RetiredWorkflowNoTranscript: a retired run reaches the
// same empty-transcript message as a live one — the retired arm swaps
// the stage list, not the tail.
func TestMoeLog_RetiredWorkflowNoTranscript(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	seedRetiredRun(t, root, "tele", "amp-code", "kb", "research", "summarize")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "tele/amp-code", "summarize"}, &out, &errb)
	if code != 1 {
		t.Fatalf("expected exit=1 with no transcript, got %d; stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), `no transcript for stage "summarize" in run tele/amp-code`) {
		t.Fatalf("expected no-transcript message, got: %q", errb.String())
	}
}

// TestMoeLog_RetiredWorkflowEmptyMetadataRenders: run.json records no
// documents, but the transcript is on disk under documents/research/. log
// takes its stage list from the same dir cat does, so the thread
// renders instead of being refused as a stage that doesn't exist.
func TestMoeLog_RetiredWorkflowEmptyMetadataRenders(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	seedRetiredRunUnrecorded(t, root, "tele", "amp-code", "chores")
	writeThread(t, root, "tele", "amp-code", "research", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"unrecorded body"}}`,
	})
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "tele/amp-code", "research"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "unrecorded body") {
		t.Fatalf("expected the retired run's transcript, got: %q", out.String())
	}
}

// TestMoeLog_UnknownStage: stage validation against the workflow's
// registered ladder; mirrors TestCatUnknownStage.
func TestMoeLog_UnknownStage(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "tele/fix-it", "bogus"}, &out, &errb)
	if code != 1 {
		t.Fatalf("expected exit=1 on unknown stage, got %d; stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "no such stage: bogus") {
		t.Fatalf("expected unknown-stage error, got: %q", errb.String())
	}
}

// TestMoeLog_SingleStageDefaults: single-stage workflows accept the
// two-arg form and route to the only registered stage — mirrors
// TestCatSingleStageDefaultsStage.
func TestMoeLog_SingleStageDefaults(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	trailerstest.SeedRun(t, root, "tele", "chat-1", "chat", run.StatusInProgress)
	writeThread(t, root, "tele", "chat-1", "chat", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"chat body"}}`,
	})
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"chat", "log", "tele/chat-1"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "chat body") {
		t.Fatalf("expected chat body, got %q", out.String())
	}
}

// TestMoeLog_LatestSentinel: `@latest` picks the run in (project,
// workflow) with the freshest journal activity — mirrors
// TestCatLatestSentinelResolvesMostRecent.
func TestMoeLog_LatestSentinel(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	trailerstest.SeedRun(t, root, "tele", "older", "sdlc", run.StatusInProgress)
	trailerstest.SeedRun(t, root, "tele", "newer", "sdlc", run.StatusInProgress)
	writeThread(t, root, "tele", "older", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"older transcript"}}`,
	})
	writeThread(t, root, "tele", "newer", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"newer transcript"}}`,
	})
	t0 := time.Now().UTC().Add(-2 * time.Hour)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "older", "sdlc", "design", t0)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "newer", "sdlc", "design", t0.Add(time.Hour))
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "log", "tele/@latest", "design"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "newer transcript") {
		t.Fatalf("expected @latest to resolve to newer, got: %q", out.String())
	}
	if strings.Contains(out.String(), "older transcript") {
		t.Fatalf("did not expect older content when @latest pinned newer, got: %q", out.String())
	}
}

func TestRegisteredWorkflowLogReturnsNextCursor(t *testing.T) {
	root := conversationContextFixture(t)
	writeThread(t, root, "tele", "work", "design", "claude", []string{
		`{"type":"user","timestamp":"2026-05-16T10:00:00Z","message":{"role":"user","content":"first message"}}`,
		`{"type":"assistant","timestamp":"2026-05-16T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"final message"}]}}`,
	})
	client, generation, _ := openRegisteredToolTurn(t, root, "Read the design transcript for tele/work.")
	args := map[string]any{"project": "tele", "run": "work", "stage": "design", "limit": 1}
	for i, expected := range []string{"first message", "final message"} {
		q := conversation.ReadToolRequest{Generation: generation, Name: "sdlc_log", Arguments: contextRequest(t, args)}
		var page workflowLogPage
		if err := client.Call(t.Context(), "read_tool", q, &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Events) != 1 || page.Events[0].Text != expected || page.Agent != "claude" {
			t.Fatalf("page %d: %+v", i, page)
		}
		if want := []int{1, 0}[i]; page.Next != want {
			t.Fatalf("page %d, next = %d, want %d", i, page.Next, want)
		}
		args["offset"] = page.Next
	}
}
