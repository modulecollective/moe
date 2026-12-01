package transcript

import (
	"strings"
	"testing"
)

// assertSourceRanges slices input at each event's recorded source range and
// checks it is exactly the record that produced the event.
func assertSourceRanges(t *testing.T, input string, events []Event, records []string) {
	t.Helper()
	if len(events) != len(records) {
		t.Fatalf("got %d events, want %d: %+v", len(events), len(records), events)
	}
	for i, ev := range events {
		end := ev.SourceOffset + ev.SourceLength
		if ev.SourceOffset < 0 || end > int64(len(input)) {
			t.Fatalf("event %d range [%d,%d) outside input of %d bytes", i, ev.SourceOffset, end, len(input))
		}
		if got := input[ev.SourceOffset:end]; got != records[i] {
			t.Errorf("event %d source = %q, want %q", i, got, records[i])
		}
	}
}

func TestParseClaudeSourceRanges(t *testing.T) {
	user := `{"type":"user","message":{"role":"user","content":"héllo — 世界"}}`
	fanout := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"één"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}`
	system := `{"type":"system","content":"last ✓"}`
	for _, tail := range []string{"", "\n", "\r\n"} {
		input := "not json\n" + `{"type":"file-history-snapshot"}` + "\n" + user + "\r\n" + fanout + "\n" + system + tail
		events, err := Parse("claude", strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		assertSourceRanges(t, input, events, []string{user, fanout, fanout, system})
	}
}

func TestParseCodexSourceRanges(t *testing.T) {
	user := `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"héllo — 世界"}]}}`
	call := `{"type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":[\"ls\"]}","call_id":"c1"}}`
	last := `{"type":"event_msg","payload":{"type":"turn_aborted","reason":"done ✓"}}`
	for _, tail := range []string{"", "\n", "\r\n"} {
		input := "not json\n" + `{"type":"turn_context","payload":{"model":"m"}}` + "\n" + user + "\r\n" + call + "\n" + last + tail
		events, err := Parse("codex", strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		assertSourceRanges(t, input, events, []string{user, call, last})
	}
}
