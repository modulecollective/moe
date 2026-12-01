package transcript

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestParseClaude_TestdataFixture(t *testing.T) {
	f, err := os.Open("testdata/claude.jsonl")
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	events, err := parseClaude(f)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// Expected events, in order, after dropping bookkeeping
	// (permission-mode, file-history-snapshot, queue-operation) and
	// the assistant `thinking` block.
	want := []Event{
		{Kind: KindUserText, Text: "please look at the canvas"},
		{Kind: KindToolCall, Tool: "Read", Args: "/abs/path/canvas.md", CallID: "tu-1", Model: "claude-opus-4-8"},
		{Kind: KindToolResult, CallID: "tu-1", Output: "line1\nline2\nline3"},
		{Kind: KindToolCall, Tool: "Bash", Args: "npm test", CallID: "tu-2", Model: "claude-opus-4-8"},
		{Kind: KindToolResult, CallID: "tu-2", Output: "exit code 1\noops", Error: true},
		{Kind: KindAssistantText, Text: "All set.", Model: "claude-opus-4-8"},
		{Kind: KindSystem, Text: "/remote-control is active"},
	}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d", len(events), len(want))
		for i, e := range events {
			t.Logf("[%d] kind=%v text=%q tool=%q", i, e.Kind, e.Text, e.Tool)
		}
	}
	for i, w := range want {
		got := events[i]
		if got.Kind != w.Kind || got.Text != w.Text || got.Tool != w.Tool ||
			got.Args != w.Args || got.CallID != w.CallID || got.Output != w.Output ||
			got.Error != w.Error || got.Model != w.Model {
			t.Errorf("event[%d] = %+v, want %+v", i, got, w)
		}
		if got.Time.IsZero() {
			t.Errorf("event[%d] missing timestamp", i)
		}
	}

	// Spot-check the first event's timestamp parsed correctly.
	wantTime, _ := time.Parse(time.RFC3339Nano, "2026-05-16T21:17:27.689Z")
	if !events[0].Time.Equal(wantTime) {
		t.Errorf("event[0].Time = %v, want %v", events[0].Time, wantTime)
	}
}

// TestParseClaudeSkipsSyntheticModel: the SDK stamps some assistant
// messages with model "<synthetic>" (queued-input echoes and the like).
// Those must parse to events with an empty Model so the placeholder
// never surfaces as a model chip.
func TestParseClaudeSkipsSyntheticModel(t *testing.T) {
	line := `{"type":"assistant","timestamp":"2026-05-16T21:17:34.000Z","message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"queued"}]}}`
	events, err := parseClaude(strings.NewReader(line))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].Model != "" {
		t.Errorf("synthetic model leaked: got %q, want empty", events[0].Model)
	}
}

func TestSummariseClaudeInput(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]any
		want string
	}{
		{"Read", map[string]any{"file_path": "/x/y"}, "/x/y"},
		{"Bash", map[string]any{"command": "echo  hi\nthere"}, "echo hi there"},
		{"Grep", map[string]any{"pattern": "foo.*bar"}, "foo.*bar"},
		{"WebSearch", map[string]any{"query": "anthropic api"}, "anthropic api"},
		{"Unknown", map[string]any{"file_path": "/x"}, ""},
	}
	for _, c := range cases {
		got := summariseClaudeInput(c.name, c.in)
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDecodeClaudeResultContent_StringAndBlocks(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"string", `"hello"`, "hello"},
		{"blocks", `[{"type":"text","text":"a"},{"type":"text","text":"b"}]`, "a\nb"},
		{"empty", ``, ""},
		{"garbage", `{"weird":true}`, ""},
	}
	for _, c := range cases {
		got := decodeClaudeResultContent([]byte(c.raw))
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// claudePadding is one byte past the 8 MiB line cap the Claude parsers
// used to scan with; a record carrying it is longer than any cap.
var claudePadding = strings.Repeat("x", 8*1024*1024+1)

// TestParseClaudeOversizedRecord: a record past 8 MiB neither fails the
// read nor hides what follows it, whether it renders or is bookkeeping,
// and whether it is mid-file or last with no newline.
func TestParseClaudeOversizedRecord(t *testing.T) {
	user := `{"type":"user","message":{"role":"user","content":"` + claudePadding + `"}}`
	snapshot := `{"type":"file-history-snapshot","padding":"` + claudePadding + `"}`
	after := `{"type":"system","content":"after"}`
	for _, tc := range []struct {
		name    string
		records []string
		want    []string // the records that produce an event, in order
	}{
		{"rendered then ordinary", []string{user, after}, []string{user, after}},
		{"bookkeeping then ordinary", []string{snapshot, after}, []string{after}},
		{"rendered last without newline", []string{after, user}, []string{after, user}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Join(tc.records, "\n")
			events, err := Parse("claude", strings.NewReader(input))
			if err != nil {
				t.Fatal(err)
			}
			assertSourceRanges(t, input, events, tc.want)
			for i, ev := range events {
				if tc.want[i] == user && (ev.Kind != KindUserText || ev.Text != claudePadding) {
					t.Errorf("event %d: kind=%v text bytes=%d, want the oversized user text", i, ev.Kind, len(ev.Text))
				}
			}
		})
	}
}

// TestParseClaudeUsageOversizedRecord: token counts survive a record past
// 8 MiB before them, and a usage-bearing record that is itself past
// 8 MiB and last in the file with no newline still counts.
func TestParseClaudeUsageOversizedRecord(t *testing.T) {
	big := `{"type":"user","message":{"role":"user","content":"` + claudePadding + `"}}`
	usage := `{"type":"assistant","message":{"id":"msg_a","model":"m","content":[],"usage":{"input_tokens":1,"output_tokens":2}}}`
	paddedUsage := `{"type":"assistant","message":{"id":"msg_b","model":"m","content":[{"type":"text","text":"` + claudePadding + `"}],"usage":{"input_tokens":10,"output_tokens":20}}}`
	for _, tc := range []struct {
		name  string
		input string
		want  ModelUsage
	}{
		{"usage after oversized record", big + "\n" + usage + "\n", ModelUsage{Input: 1, Output: 2, Steps: 1}},
		{"oversized usage last without newline", usage + "\n" + big + "\n" + paddedUsage, ModelUsage{Input: 11, Output: 22, Steps: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := ParseUsage("claude", strings.NewReader(tc.input))
			if err != nil {
				t.Fatal(err)
			}
			if got := u["m"]; got != tc.want {
				t.Errorf("usage = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestParseClaudeReadError: a reader that fails after delivering bytes
// yields what was read, including a final record cut off by the error,
// plus the wrapped error.
func TestParseClaudeReadError(t *testing.T) {
	readErr := errors.New("interrupted read")
	first := `{"type":"assistant","message":{"id":"msg_a","model":"m","content":[{"type":"text","text":"one"}],"usage":{"output_tokens":1}}}`
	last := `{"type":"assistant","message":{"id":"msg_b","model":"m","content":[{"type":"text","text":"two"}],"usage":{"output_tokens":2}}}`
	input := first + "\n" + last

	events, err := Parse("claude", &codexTerminalReader{data: input, err: readErr})
	if !errors.Is(err, readErr) {
		t.Fatalf("Parse error = %v, want %v", err, readErr)
	}
	assertSourceRanges(t, input, events, []string{first, last})

	u, err := ParseUsage("claude", &codexTerminalReader{data: input, err: readErr})
	if !errors.Is(err, readErr) {
		t.Fatalf("ParseUsage error = %v, want %v", err, readErr)
	}
	if got, want := u["m"], (ModelUsage{Output: 3, Steps: 2}); got != want {
		t.Errorf("usage = %+v, want %+v", got, want)
	}
}
