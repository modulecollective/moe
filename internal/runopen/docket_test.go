package runopen

import (
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// requireFlipCarriesDocket checks the commit holding a capture's status
// flip: its files include docket.md and the docket reads want after it.
func requireFlipCarriesDocket(t *testing.T, root, commit, slug, want string, trailers ...string) {
	t.Helper()
	files := strings.Fields(gittest.Output(t, root, "show", "--name-only", "--format=", commit))
	if !slices.Contains(files, run.Dir("alpha", slug)+"/run.json") || !slices.Contains(files, docket.FileName) {
		t.Fatalf("commit %s changes %v, want run.json and %s together", commit, files, docket.FileName)
	}
	body := gittest.Output(t, root, "log", "-1", "--format=%B", commit) + "\n"
	for _, tr := range trailers {
		if !strings.Contains(body, tr+"\n") {
			t.Errorf("commit lacks %q:\n%s", tr, body)
		}
	}
	if d, err := docket.Read(root); err != nil || string(d.Body) != want {
		t.Fatalf("docket = %q (%v), want %q", d.Body, err, want)
	}
}

func docketHead(t *testing.T, root string) string {
	t.Helper()
	return gittest.Output(t, root, "log", "-1", "--format=%H", "--", docket.FileName)
}

// Closing a docketed intent drops its entry in the close commit; closing
// one off the docket writes the commit it always did.
func TestCloseCaptureSettlesDocket(t *testing.T) {
	root := newCaptureBureaucracy(t, dash.IntentWorkflow, "alpha", "mine", "# mine\n")
	gittest.WriteAndCommit(t, root, docket.FileName, "- alpha/before\n- alpha/mine\n- alpha/after\n", "docket")
	if err := CloseCapture(root, "alpha", "mine"); err != nil {
		t.Fatal(err)
	}
	requireFlipCarriesDocket(t, root, "HEAD", "mine", "- alpha/before\n- alpha/after\n", "MoE-Docket-Removed: alpha/mine")

	root = newCaptureBureaucracy(t, dash.IntentWorkflow, "alpha", "free", "# free\n")
	gittest.WriteAndCommit(t, root, docket.FileName, "- alpha/other\n", "docket")
	before := docketHead(t, root)
	if err := CloseCapture(root, "alpha", "free"); err != nil {
		t.Fatal(err)
	}
	if docketHead(t, root) != before {
		t.Fatal("an undocketed close rewrote the docket")
	}
	if got, want := gittest.Output(t, root, "log", "-1", "--format=%B"),
		"Close intent alpha/free\n\nMoE-Run: free\nMoE-Project: alpha\nMoE-Workflow: intent"; got != want {
		t.Fatalf("undocketed close commit changed:\n%s\nwant:\n%s", got, want)
	}
}
