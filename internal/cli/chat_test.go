package cli

import (
	"bytes"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRetiredChatKeepsHistoryAndRefusesAllContinuation(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedRun(t, root, "tele", "ponder", chatWorkflow, run.StatusClosed)
	canvas := "# Historical chat\n\nOriginal operator-owned session log.\n"
	gittest.WriteAndCommit(t, root, run.ContentPath("tele", "ponder", chatDoc), canvas, "seed historical canvas")
	gittest.Run(t, root, "add", "bureaucracy.conf")
	gittest.Commit(t, root, "mark archive fixture")
	t.Setenv("MOE_HOME", root)
	head := gittest.HeadSHA(t, root)
	wf, err := LookupWorkflow(chatWorkflow)
	if err != nil || len(wf.Stages()) != 0 || !slices.Contains(wf.Docs(), chatDoc) || lookupCascadeDispatcher(chatWorkflow) != nil {
		t.Fatal("retired chat remains executable", err)
	}
	for _, args := range [][]string{{"chat", "new", "tele/new"}, {"chat", "new", "--from-idea=tele/no-idea"}, {"chat", "new", "--help"}, {"chat", "chat", "tele/ponder"}, {"chat", "chat", "--agent", "codex", "tele/ponder"}} {
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code != 2 || !strings.Contains(errb.String(), ":moe") || !strings.Contains(errb.String(), "/chat") {
			t.Fatalf("retired %v: %d %s", args, code, errb.String())
		}
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"chat", "cat", "tele/ponder"}, &out, &errb); code != 0 || out.String() != canvas {
		t.Fatalf("historical canvas: %d %q %s", code, out.String(), errb.String())
	}
	if gittest.HeadSHA(t, root) != head || gittest.Output(t, root, "status", "--porcelain") != "" {
		t.Fatal("retired invocation mutated history")
	}
	if md := loadRun(t, root, "tele", "ponder"); md.Status != run.StatusClosed {
		t.Fatal("closed chat reopened")
	}
}

func readChatCanvas(t *testing.T, root string, md *run.Metadata) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, run.ContentPath(md.Project, md.ID, chatDoc)))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
