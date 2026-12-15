package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/transcript"
)

func TestRegisteredWorkflowLogNamesEventKinds(t *testing.T) {
	root := conversationContextFixture(t)
	writeThread(t, root, "tele", "work", "design", "claude", []string{
		`{"type":"user","message":{"content":"check the transcript"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"reading"},{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":"/tmp/example"}}]}}`,
		`{"type":"user","timestamp":"2026-12-01T20:00:00Z","message":{"content":[{"type":"tool_result","tool_use_id":"call-1","content":"file missing","is_error":true}]}}`,
		`{"type":"system","content":"bridge connected"}`,
	})
	writeThread(t, root, "tele", "work", "design", "codex", []string{
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-2","output":[{"type":"input_text","text":"file contents"}]}}`,
	})
	client, generation, _ := openRegisteredToolTurn(t, root, "Read the design transcript for tele/work.")
	for _, tc := range []struct {
		agent string
		kinds []string
	}{
		{"claude", []string{"user_text", "assistant_text", "tool_call", "tool_result", "system"}},
		{"codex", []string{"tool_result"}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			args := map[string]any{"project": "tele", "run": "work", "stage": "design", "agent": tc.agent}
			q := conversation.ReadToolRequest{Generation: generation, Name: "sdlc_log", Arguments: contextRequest(t, args)}
			var raw json.RawMessage
			if err := client.Call(t.Context(), "read_tool", q, &raw); err != nil {
				t.Fatal(err)
			}
			var page struct {
				Events []map[string]json.RawMessage `json:"events"`
			}
			if err := json.Unmarshal(raw, &page); err != nil {
				t.Fatal(err)
			}
			if len(page.Events) != len(tc.kinds) {
				t.Fatalf("got %d events, want %d", len(page.Events), len(tc.kinds))
			}
			for i, want := range tc.kinds {
				if got := string(page.Events[i]["Kind"]); got != `"`+want+`"` {
					t.Errorf("event %d Kind = %s, want %q", i, got, want)
				}
			}
			if tc.agent == "claude" {
				result := page.Events[3]
				want := map[string]string{
					"Kind": `"tool_result"`, "Time": `"2026-12-01T20:00:00Z"`,
					"Text": `""`, "Tool": `""`, "Args": `""`, "CallID": `"call-1"`,
					"Output": `"file missing"`, "Error": "true", "Model": `""`,
				}
				if len(result) != len(want) {
					t.Fatalf("tool result fields = %v, want %v", result, want)
				}
				for field, value := range want {
					if got := string(result[field]); got != value {
						t.Errorf("tool result %s = %s, want %s", field, got, value)
					}
				}
			}
		})
	}
}

// claudeUserLine is one thread-claude.jsonl record whose prepared event is a
// user message carrying text.
func claudeUserLine(t *testing.T, text string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func callLogPage(t *testing.T, client conversation.Client, generation string, args map[string]any) workflowLogPage {
	t.Helper()
	var page workflowLogPage
	q := conversation.ReadToolRequest{Generation: generation, Name: "sdlc_log", Arguments: contextRequest(t, args)}
	if err := client.Call(t.Context(), "read_tool", q, &page); err != nil {
		t.Fatal(err)
	}
	return page
}

// readPointer follows an oversized pointer through read_context in 64 KiB
// chunks, the way chat is told to, and returns the record's bytes.
func readPointer(t *testing.T, client conversation.Client, generation string, p *oversizedLogEvent) string {
	t.Helper()
	var got strings.Builder
	for offset := p.Offset; offset < p.Offset+p.Length; {
		var chunk conversationContextChunk
		args := map[string]any{"project": "tele", "area": p.Area, "path": p.Path, "offset": offset, "limit": 64 << 10}
		q := conversation.ReadToolRequest{Generation: generation, Name: "read_context", Arguments: contextRequest(t, args)}
		if err := client.Call(t.Context(), "read_tool", q, &chunk); err != nil {
			t.Fatal(err)
		}
		if chunk.Next <= offset {
			t.Fatalf("read_context made no progress at %d", offset)
		}
		got.WriteString(chunk.Data)
		offset = chunk.Next
	}
	return got.String()[:p.Length]
}

// An event larger than the local reply frame used to fail every log page
// that held it with the endpoint's oversized error, even at limit=1. It now
// comes back as a pointer chat can read through read_context.
func TestRegisteredWorkflowLogPointsOversizedEventAtOriginal(t *testing.T) {
	root := conversationContextFixture(t)
	resultLine := func(callID, output string) string {
		return `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + callID +
			`","content":` + string(contextRequest(t, output)) + `}]}}`
	}
	huge := resultLine("large", strings.Repeat("λ世x", 200<<10)) // >1 MiB of mixed-width runes
	writeThread(t, root, "tele", "work", "design", "claude", []string{huge, resultLine("small", "after the big one")})
	client, generation, _ := openRegisteredToolTurn(t, root, "Read the design transcript for tele/work.")

	page := callLogPage(t, client, generation, map[string]any{"project": "tele", "run": "work", "stage": "design", "limit": 1})
	p := page.Oversized
	if len(page.Events) != 0 || p == nil || page.Next != 1 {
		t.Fatalf("first page = %+v", page)
	}
	if p.Kind != "tool_result" || p.Index != 0 || p.Area != "bureaucracy" || p.Path != "runs/work/documents/design/thread-claude.jsonl" || p.Offset != 0 || p.Length != int64(len(huge)) || p.Bytes <= logPageBudget {
		t.Fatalf("pointer = %+v", p)
	}
	if got := readPointer(t, client, generation, p); got != huge {
		t.Fatalf("reassembled record differs: %d bytes, want %d", len(got), len(huge))
	}

	page = callLogPage(t, client, generation, map[string]any{"project": "tele", "run": "work", "stage": "design", "offset": page.Next})
	if page.Oversized != nil || len(page.Events) != 1 || page.Events[0].Kind != p.Kind || page.Events[0].Output != "after the big one" || page.Next != 0 {
		t.Fatalf("second page = %+v", page)
	}
}

func TestLogPagePacksByBytes(t *testing.T) {
	root := conversationContextFixture(t)
	read := testCatalogRead(root, "sdlc_log")
	page := func(offset int) workflowLogPage {
		t.Helper()
		got, err := read(t.Context(), contextRequest(t, map[string]any{"project": "tele", "run": "work", "stage": "design", "offset": offset, "limit": 20}))
		if err != nil {
			t.Fatal(err)
		}
		return got.(workflowLogPage)
	}
	mid := claudeUserLine(t, strings.Repeat("m", 30<<10))
	writeThread(t, root, "tele", "work", "design", "claude", []string{mid, mid, mid})
	first := page(0)
	if len(first.Events) != 2 || first.Oversized != nil || first.Next != 2 {
		t.Fatalf("first page: %d events, next %d", len(first.Events), first.Next)
	}
	second := page(first.Next)
	if len(second.Events) != 1 || second.Next != 0 {
		t.Fatalf("second page: %d events, next %d", len(second.Events), second.Next)
	}

	// An oversized event mid-page ends the page before it; the next call
	// returns its pointer, and the one after carries on.
	big := claudeUserLine(t, strings.Repeat("b", 100<<10))
	small := claudeUserLine(t, "small")
	writeThread(t, root, "tele", "work", "design", "claude", []string{small, big, small})
	first = page(0)
	if len(first.Events) != 1 || first.Oversized != nil || first.Next != 1 {
		t.Fatalf("before oversized: %d events, oversized %+v, next %d", len(first.Events), first.Oversized, first.Next)
	}
	second = page(1)
	if len(second.Events) != 0 || second.Oversized == nil || second.Oversized.Index != 1 || second.Next != 2 {
		t.Fatalf("pointer page: %+v", second)
	}
	if second.Oversized.Offset != int64(len(small)+1) || second.Oversized.Length != int64(len(big)) {
		t.Fatalf("pointer range = %+v", second.Oversized)
	}
	third := page(2)
	if len(third.Events) != 1 || third.Next != 0 {
		t.Fatalf("after oversized: %+v", third)
	}

	// The last event oversized: its pointer page is the end of the log.
	writeThread(t, root, "tele", "work", "design", "claude", []string{small, big})
	last := page(1)
	if last.Oversized == nil || last.Next != 0 {
		t.Fatalf("final pointer page: %+v", last)
	}
}

func TestLogPageNamedByteBoundary(t *testing.T) {
	root := conversationContextFixture(t)
	read := testCatalogRead(root, "sdlc_log")
	const pageBytes = 65536
	const emptyEvent = `{"Kind":"user_text","Time":"0001-01-01T00:00:00Z","Text":"","Tool":"","Args":"","CallID":"","Output":"","Error":false,"Model":""}`
	const textBytes = pageBytes - 2 - len(emptyEvent)
	writeThread(t, root, "tele", "work", "design", "claude", []string{
		claudeUserLine(t, strings.Repeat("a", textBytes)),
		claudeUserLine(t, strings.Repeat("a", textBytes+1)),
	})
	for offset, name := range []string{"exactly fits", "one byte over"} {
		t.Run(name, func(t *testing.T) {
			got, err := read(t.Context(), contextRequest(t, map[string]any{"project": "tele", "run": "work", "stage": "design", "offset": offset}))
			if err != nil {
				t.Fatal(err)
			}
			var page struct {
				Events    json.RawMessage
				Oversized map[string]json.RawMessage
				Next      int
			}
			if err := json.Unmarshal(contextRequest(t, got), &page); err != nil {
				t.Fatal(err)
			}
			if offset == 0 {
				if len(page.Events) != pageBytes || page.Oversized != nil || page.Next != 1 {
					t.Fatalf("exact fit: %d inline bytes, pointer present %v, next %d", len(page.Events), page.Oversized != nil, page.Next)
				}
			} else if len(page.Events) != 0 || string(page.Oversized["kind"]) != `"user_text"` || string(page.Oversized["bytes"]) != "65535" || page.Next != 0 {
				t.Fatalf("one byte over: %d inline bytes, kind %s, bytes %s, next %d", len(page.Events), page.Oversized["kind"], page.Oversized["bytes"], page.Next)
			}
		})
	}
}

func TestLogPageRejectsUnknownEventKind(t *testing.T) {
	log := workflowLogResult{Events: []transcript.Event{{Kind: 123}}}
	_, err := packLogPage("", "", log, 0, 1)
	if err == nil || !strings.Contains(err.Error(), "unknown transcript event kind 123") {
		t.Fatalf("unknown event kind error = %v", err)
	}
}

// A failed stage's transcript lives under diagnostics/; its pointer must
// still be a path read_context accepts.
func TestLogOversizedDiagnosticTranscript(t *testing.T) {
	root := conversationContextFixture(t)
	big := claudeUserLine(t, "diagnostic "+strings.Repeat("d", 100<<10))
	diagnostic := filepath.Join(diagnosticStageDir("tele", "work", "build"), "attempt")
	failure, _ := json.Marshal(stageFailure{Stage: "build", Agent: "claude", CanvasRefusal: "missing", TranscriptAvailable: true})
	if err := os.MkdirAll(filepath.Join(root, diagnostic), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, diagnostic, "failure.json"), failure, 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", filepath.Join(diagnostic, "failure.json"))
	gittest.WriteAndCommit(t, root, filepath.Join(diagnostic, "thread-claude.jsonl"), big+"\n", "x\n\nMoE-Project: tele\nMoE-Run: work\nMoE-Kind: diagnostic\n")

	got, err := testCatalogRead(root, "sdlc_log")(t.Context(), contextRequest(t, map[string]any{"project": "tele", "run": "work", "stage": "build"}))
	if err != nil {
		t.Fatal(err)
	}
	page := got.(workflowLogPage)
	p := page.Oversized
	if page.Failure == nil || p == nil || p.Kind != "user_text" || p.Path != "runs/work/diagnostics/build/attempt/thread-claude.jsonl" {
		t.Fatalf("diagnostic page = %+v", page)
	}
	chunk, err := testCatalogRead(root, "read_context")(t.Context(), contextRequest(t, map[string]any{"project": "tele", "area": p.Area, "path": p.Path, "offset": p.Offset, "limit": 64}))
	if err != nil {
		t.Fatal(err)
	}
	if data := chunk.(conversationContextChunk).Data; !strings.HasPrefix(big, data) || data == "" {
		t.Fatalf("read_context chunk = %q", data)
	}
}
