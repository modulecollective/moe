package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// The scanner's own tests live in internal/contextuse. What stays here
// is the verb: flag handling and the empty window.

func TestContextUseCommandEmptyBureaucracy(t *testing.T) {
	newMoeHome(t)
	t.Setenv("NO_COLOR", "1")
	var out, errb bytes.Buffer
	if code := Run([]string{"context-use"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "No stage transcripts in the window.") {
		t.Errorf("stdout = %q, want the empty case named", out.String())
	}
}

func TestContextUseCommandRejectsBadFlags(t *testing.T) {
	root := newTestBureaucracy(t)
	t.Setenv("MOE_HOME", root)
	for _, args := range [][]string{
		{"context-use", "--since", "banana"},
		{"context-use", "--since", "-200000d"},
		{"context-use", "--since", "300000d"},
		{"context-use", "--by-backend", "--sessions"},
		{"context-use", "stray"},
	} {
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code != 2 {
			t.Errorf("%v: exit=%d, want 2", args, code)
		}
		if len(args) == 3 && args[1] == "--since" {
			if !strings.Contains(errb.String(), args[2]) || (args[2] != "banana" && !strings.Contains(errb.String(), "overflows time.Duration")) {
				t.Errorf("%v: uninformative error %q", args, errb.String())
			}
		}
	}
}

func TestRegisteredContextUseReportsBackendRowsAndMisses(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	const miss = "/scratch/projects/tele/knowledge/index.md"
	for _, item := range []struct{ backend, transcript string }{
		{"claude", "{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"tool_use\",\"id\":\"r\",\"name\":\"Read\",\"input\":{\"file_path\":\"" + miss + "\"}}]}}\n" +
			"{\"type\":\"user\",\"message\":{\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"r\",\"content\":\"File does not exist.\",\"is_error\":true}]}}\n"},
		{"codex", "{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call\",\"call_id\":\"r\",\"name\":\"exec_command\",\"arguments\":\"{\\\"cmd\\\":\\\"cat " + root + "/projects/tele/digital-twin/vision.md\\\"}\"}}\n" +
			"{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call_output\",\"call_id\":\"r\",\"output\":\"Vision\"}}\n"},
	} {
		rel := run.ThreadPathFor(item.backend, "tele", "work", "design")
		gittest.WriteAndCommit(t, root, rel, item.transcript, "Update design for tele/work\n\nMoE-Run: work\nMoE-Project: tele\nMoE-Document: design\nMoE-Kind: turn")
	}
	head := gittest.HeadSHA(t, root)
	read := testCatalogRead(root, "context_use")
	result, err := read(t.Context(), contextRequest(t, contextUseRequest{Project: "tele", View: "by-backend"}))
	report, ok := result.(contextUseReport)
	if err != nil || !ok || report.Backend == nil || len(report.Backend.Rows) != 2 || len(report.Sessions) != 0 {
		t.Fatalf("backend report: %+v %v", result, err)
	}
	a, b := report.Backend.Rows[0], report.Backend.Rows[1]
	if a.Agent != "claude" || b.Agent != "codex" || a.Period != time.Now().Local().Format("2006-01") || a.Period != b.Period ||
		a.Sessions != 1 || b.Sessions != 1 || a.Miss != 1 || b.Twin != 1 {
		t.Fatalf("unexpected adoption rows: %+v %+v", a, b)
	}
	if records := report.Backend.Misses; len(records) != 1 || records[0].Path != miss || records[0].Count != 1 {
		t.Fatalf("named misses: %+v", records)
	}
	var out, stderr bytes.Buffer
	if code := Run([]string{"context-use", "--by-backend", "--project", "tele"}, &out, &stderr); code != 0 ||
		!strings.Contains(out.String(), a.Period) || !strings.Contains(out.String(), miss) || !strings.Contains(out.String(), "100.0%") {
		t.Fatalf("CLI report: %d %s %s", code, &out, &stderr)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("context-use wrote journal state")
	}
}
