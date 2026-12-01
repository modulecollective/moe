package transcript

import (
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestParseCodexToolResultShapes(t *testing.T) {
	lines := []string{
		`{"type":"turn_context","payload":{"model":"codex-fixture"}}`,
		`{"type":"response_item","payload":{"type":"function_call","call_id":"fn-array","name":"exec_command","arguments":"{\"cmd\":\"first\"}"}}`,
		`{"timestamp":"2026-12-01T12:00:00Z","type":"response_item","payload":{"type":"function_call_output","call_id":"fn-array","output": [{"type":"input_text","text":"first block"},{"type":"input_image","text":"ignored image"},{"type":"text","text":""},{"type":"output_text","text":"Process exited with code 9\nOutput:\nsecond block"}]}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"custom-array","name":"exec","input":"second"}}`,
		`{"timestamp":"2026-12-01T12:00:00Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"custom-array","output":[{"type":"input_text","text":"{\"output\":\"nested\","},{"type":"text","text":"\"metadata\":{\"exit_code\":9}}"}]}}`,
		`{"type":"response_item","payload":{"type":"function_call","call_id":"fn-string","name":"exec_command","arguments":"{\"cmd\":\"third\"}"}}`,
		`{"timestamp":"2026-12-01T12:00:00Z","type":"response_item","payload":{"type":"function_call_output","call_id":"fn-string","output":"Chunk ID: legacy\nProcess exited with code 2\nOutput:\nlegacy shell"}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"custom-string","name":"apply_patch","input":"*** Update File: file.go"}}`,
		`{"timestamp":"2026-12-01T12:00:00Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"custom-string","output":"{\"output\":\"legacy patch\",\"metadata\":{\"exit_code\":1}}"}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"unsupported","output":{"text":"ignored object"}}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Still here."}]}}`,
	}
	input := strings.Join(lines, "\n")
	events, err := Parse("codex", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	wantResults := []Event{
		{Kind: KindToolResult, CallID: "fn-array", Output: "first block\nProcess exited with code 9\nOutput:\nsecond block"},
		{Kind: KindToolResult, CallID: "custom-array", Output: "{\"output\":\"nested\",\n\"metadata\":{\"exit_code\":9}}"},
		{Kind: KindToolResult, CallID: "fn-string", Output: "legacy shell", Error: true},
		{Kind: KindToolResult, CallID: "custom-string", Output: "legacy patch", Error: true},
	}
	for i, line := range []int{2, 4, 6, 8} {
		wantResults[i].Time = ts
		wantResults[i].Model = "codex-fixture"
		wantResults[i].SourceOffset = int64(strings.Index(input, lines[line]))
		wantResults[i].SourceLength = int64(len(lines[line]))
	}
	var results []Event
	for _, event := range events {
		if event.Kind == KindToolResult {
			results = append(results, event)
		}
	}
	if !reflect.DeepEqual(results, wantResults) {
		t.Errorf("tool results = %+v, want %+v", results, wantResults)
	}

	var rendered strings.Builder
	if err := Render(&rendered, events, RenderOptions{}); err != nil {
		t.Fatal(err)
	}
	const wantRender = `model: codex-fixture

tool: exec_command(first)
    first block
    Process exited with code 9
    Output:
    second block

tool: exec(second)
    {"output":"nested",
    "metadata":{"exit_code":9}}

tool: exec_command(third)
  ✗ failed
    legacy shell

tool: apply_patch(file.go)
  ✗ failed
    legacy patch

assistant
  Still here.
`
	if got := rendered.String(); got != wantRender {
		t.Errorf("rendered:\n%s\nwant:\n%s", got, wantRender)
	}
}

func TestParseCodexEmptyToolResults(t *testing.T) {
	for _, kind := range []string{"function_call_output", "custom_tool_call_output"} {
		for _, field := range []string{"", `,"output":null`, `,"output":""`, `,"output":[]`, `,"output":[{"type":"input_image","text":"ignored"}]`} {
			line := `{"type":"response_item","payload":{"type":"` + kind + `","call_id":"empty"` + field + `}}`
			events, err := Parse("codex", strings.NewReader(line))
			want := []Event{{Kind: KindToolResult, CallID: "empty", SourceLength: int64(len(line))}}
			if err != nil || !reflect.DeepEqual(events, want) {
				t.Errorf("%s: events = %+v, error = %v, want %+v", line, events, err, want)
			}
		}
	}
}

func TestParseCodexOversizedContinuation(t *testing.T) {
	padding := strings.Repeat("x", 9*1024*1024)
	bookkeeping := `{"type":"event_msg","payload":{"type":"item_completed","padding":"` + padding + `"}}`
	message := `{"timestamp":"2026-11-18T12:00:00Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"visible"}]}}`
	lines := []string{
		`{"type":"turn_context","payload":{"model":"model-a"}}`, message,
		bookkeeping, bookkeeping,
		`{"type":"turn_context","payload":{"model":"model-b"}}`, message,
		`{"timestamp":"2026-11-18T12:00:01Z","type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted"}}`,
	}
	input := strings.Join(lines, "\n")
	at := func(i int) int64 { return int64(len(strings.Join(lines[:i], "\n")) + 1) }
	events, err := Parse("codex", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	want := []Event{
		{Kind: KindAssistantText, Text: "visible", Model: "model-a", Time: ts, SourceOffset: at(1), SourceLength: int64(len(lines[1]))},
		{Kind: KindAssistantText, Text: "visible", Model: "model-b", Time: ts, SourceOffset: at(5), SourceLength: int64(len(lines[5]))},
		{Kind: KindSystem, Text: "codex turn aborted: interrupted", Model: "model-b", Time: ts.Add(time.Second), SourceOffset: at(6), SourceLength: int64(len(lines[6]))},
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %+v, want %+v", events, want)
	}
}

func TestParseCodexOversizedRetention(t *testing.T) {
	padding := strings.Repeat("x", 9*1024*1024)
	input := strings.Join([]string{
		`{"type":"turn_context","payload":{"model":"large-context","padding":"` + padding + `"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"large-call","output":"Process exited with code 2\nOutput:\n` + padding + `"}}`,
		`{"type":"event_msg","payload":{"type":"turn_aborted","reason":"sentinel"}}`,
		// A visible oversized final record must also survive without a newline.
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + padding + `"}]}}`,
	}, "\n")
	events, err := Parse("codex", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}
	result := events[0]
	if result.Kind != KindToolResult || result.Output != padding || result.CallID != "large-call" || !result.Error {
		t.Fatalf("tool result: kind=%v output bytes=%d call=%q error=%v", result.Kind, len(result.Output), result.CallID, result.Error)
	}
	if events[1].Kind != KindSystem || events[1].Text != "codex turn aborted: sentinel" {
		t.Fatalf("sentinel = %+v", events[1])
	}
	if events[2].Kind != KindAssistantText || events[2].Text != padding {
		t.Fatalf("final event: kind=%v text bytes=%d", events[2].Kind, len(events[2].Text))
	}
	for i, ev := range events {
		if ev.Model != "large-context" {
			t.Errorf("event %d model = %q", i, ev.Model)
		}
	}
}

func TestParseCodexLineRecovery(t *testing.T) {
	visible := `{"type":"event_msg","payload":{"type":"turn_aborted"}}`
	for _, tail := range []string{"", "\n", "\r\n", "{broken", "   ", "\n\n"} {
		t.Run("tail="+tail, func(t *testing.T) {
			input := "\nnot json\n" + " " + visible + "\n{broken\n" +
				`{"type":"event_msg","payload":[]}` + "\n" +
				`{"type":"event_msg","payload":{"type":123}}` + "\n" +
				`{"type":"turn_context","payload":{"model":"old"}}` + "\n" +
				`{"type":"turn_context","payload":{"model":""}}` + "\r\n" +
				visible + "\r\n" + tail
			events, err := Parse("codex", strings.NewReader(input))
			want := []Event{{Kind: KindSystem, Text: "codex turn aborted", SourceOffset: int64(strings.LastIndex(input, visible)), SourceLength: int64(len(visible))}}
			if err != nil || !reflect.DeepEqual(events, want) {
				t.Fatalf("events=%+v error=%v", events, err)
			}
		})
	}
	for _, input := range []string{"", "\n", "{broken", "   "} {
		if events, err := Parse("codex", strings.NewReader(input)); err != nil || len(events) != 0 {
			t.Fatalf("empty/malformed input: %d events, error=%v", len(events), err)
		}
	}
	input := `{"broken":"` + strings.Repeat("x", 9*1024*1024) + "\n" + visible
	if events, err := Parse("codex", strings.NewReader(input)); err != nil || len(events) != 1 || events[0].Text != "codex turn aborted" {
		t.Fatalf("oversized malformed recovery: %d events, error=%v", len(events), err)
	}
}

// Return the terminal bytes and error together, rather than relying on a
// reader that reports its error only on a subsequent call.
type codexTerminalReader struct {
	data string
	err  error
}

func (r *codexTerminalReader) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

func TestParseCodexReaderBoundary(t *testing.T) {
	visible := `{"type":"event_msg","payload":{"type":"turn_aborted"}}`
	readErr := errors.New("interrupted read")
	for _, terminalErr := range []error{io.EOF, readErr} {
		for _, tail := range []string{visible, visible + "\n", "{broken", "{broken\n", " ", "\n"} {
			for _, shortChunks := range []bool{false, true} {
				t.Run(fmt.Sprintf("error=%v/tail=%q/short=%v", terminalErr, tail, shortChunks), func(t *testing.T) {
					var r io.Reader = &codexTerminalReader{data: visible + "\n" + tail, err: terminalErr}
					if shortChunks {
						r = iotest.OneByteReader(r)
					}
					events, err := Parse("codex", r)
					if terminalErr == io.EOF && err != nil || terminalErr != io.EOF && !errors.Is(err, readErr) {
						t.Fatalf("error=%v, terminal=%v", err, terminalErr)
					}
					wantCount := 1
					if strings.HasPrefix(tail, visible) {
						wantCount++
					}
					if len(events) != wantCount {
						t.Fatalf("got %d events, want %d", len(events), wantCount)
					}
					for _, ev := range events {
						if ev.Kind != KindSystem || ev.Text != "codex turn aborted" {
							t.Fatalf("event=%+v", ev)
						}
					}
				})
			}
		}
	}
}

func TestParseCodex_TestdataFixture(t *testing.T) {
	f, err := os.Open("testdata/codex.jsonl")
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	events, err := parseCodex(f)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// Dropped: session_meta, task_started, token_count, reasoning,
	// the developer-role message (codex system prompt). turn_aborted
	// surfaces as KindSystem; the agent_message duplicate of the
	// assistant message isn't in the fixture (production already has
	// the response_item, so we only need to verify we don't
	// double-render — the fixture's single assistant message
	// produces a single event).
	// Every event carries the turn_context model — codex stamps it once
	// per turn and it applies to the whole turn.
	want := []Event{
		{Kind: KindUserText, Text: "start the session", Model: "gpt-5-codex"},
		{Kind: KindAssistantText, Text: "On it.", Model: "gpt-5-codex"},
		{Kind: KindToolCall, Tool: "exec_command", Args: "sed -n '1,10p' canvas.md", CallID: "call_1", Model: "gpt-5-codex"},
		{Kind: KindToolResult, CallID: "call_1", Output: "sed: can't read canvas.md: No such file or directory\n", Error: true, Model: "gpt-5-codex"},
		{Kind: KindToolCall, Tool: "apply_patch", Args: "internal/foo.go", CallID: "call_2", Model: "gpt-5-codex"},
		{Kind: KindToolResult, CallID: "call_2", Output: "Success. Updated the following files:\nM internal/foo.go\n", Error: false, Model: "gpt-5-codex"},
		{Kind: KindSystem, Text: "codex turn aborted: interrupted", Model: "gpt-5-codex"},
	}
	if len(events) != len(want) {
		for i, e := range events {
			t.Logf("[%d] kind=%v text=%q tool=%q args=%q output=%q err=%v", i, e.Kind, e.Text, e.Tool, e.Args, e.Output, e.Error)
		}
		t.Fatalf("got %d events, want %d", len(events), len(want))
	}
	for i, w := range want {
		got := events[i]
		if got.Kind != w.Kind || got.Text != w.Text || got.Tool != w.Tool ||
			got.Args != w.Args || got.CallID != w.CallID || got.Output != w.Output ||
			got.Error != w.Error || got.Model != w.Model {
			t.Errorf("event[%d] = %+v, want %+v", i, got, w)
		}
	}
}

func TestParseCodexFunctionOutput(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantOut   string
		wantError bool
	}{
		{
			"exit-zero",
			"Chunk ID: x\nProcess exited with code 0\nOutput:\nhello\n",
			"hello\n",
			false,
		},
		{
			"exit-nonzero",
			"Chunk ID: x\nProcess exited with code 2\nOutput:\nboom\n",
			"boom\n",
			true,
		},
		{
			"no-envelope",
			"just text",
			"just text",
			false,
		},
	}
	for _, c := range cases {
		out, isErr := parseCodexFunctionOutput(c.in)
		if out != c.wantOut || isErr != c.wantError {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.name, out, isErr, c.wantOut, c.wantError)
		}
	}
}

func TestParseCodexCustomOutput(t *testing.T) {
	out, isErr := parseCodexCustomOutput(`{"output":"ok\n","metadata":{"exit_code":0}}`)
	if out != "ok\n" || isErr {
		t.Errorf("got (%q, %v), want (\"ok\\n\", false)", out, isErr)
	}
	out, isErr = parseCodexCustomOutput(`{"output":"fail","metadata":{"exit_code":127}}`)
	if out != "fail" || !isErr {
		t.Errorf("got (%q, %v), want (\"fail\", true)", out, isErr)
	}
	out, isErr = parseCodexCustomOutput(`not json`)
	if out != "not json" || isErr {
		t.Errorf("bad-json fallback: got (%q, %v), want (\"not json\", false)", out, isErr)
	}
}

func TestSummariseCustomToolInput(t *testing.T) {
	in := "*** Begin Patch\n*** Update File: a/b/c.go\n@@\n-x\n+y\n"
	if got := summariseCustomToolInput(in); got != "a/b/c.go" {
		t.Errorf("got %q, want a/b/c.go", got)
	}
	in = "*** Add File: new.txt\nhello\n"
	if got := summariseCustomToolInput(in); got != "new.txt" {
		t.Errorf("got %q, want new.txt", got)
	}
}

func TestParseCodexTaskCompleteError(t *testing.T) {
	cases := []struct {
		name string
		line string
		want []string
	}{
		{
			// Verbatim shape from the 2026-09-29 update-sol incident.
			"json-envelope",
			`{"timestamp":"2026-09-29T11:23:52.000Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":null,"error":{"message":"{\"type\":\"error\",\"status\":400,\"error\":{\"type\":\"invalid_request_error\",\"message\":\"The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account.\"}}","codex_error_info":"other"}}}`,
			[]string{"codex turn failed (400 invalid_request_error): The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account."},
		},
		{
			"plain-text",
			`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":null,"error":{"message":"This content was flagged for possible cybersecurity risk.","codex_error_info":"other"}}}`,
			[]string{"codex turn failed: This content was flagged for possible cybersecurity risk."},
		},
		{
			// Every successful turn ends like this; it must stay silent.
			"no-error",
			`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"done","error":null}}`,
			nil,
		},
		{
			"no-error-field",
			`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"done"}}`,
			nil,
		},
	}
	for _, c := range cases {
		events, err := parseCodex(strings.NewReader(c.line + "\n"))
		if err != nil {
			t.Fatalf("%s: parse: %v", c.name, err)
		}
		var got []string
		for _, e := range events {
			if e.Kind != KindSystem {
				t.Errorf("%s: event kind = %v, want KindSystem", c.name, e.Kind)
			}
			got = append(got, e.Text)
		}
		if strings.Join(got, "\n") != strings.Join(c.want, "\n") || len(got) != len(c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
