package runopen

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// requireFlipCarriesDocket checks the commit holding a capture's status
// flip: its files include docket.txt and the docket reads want after it.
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

// Closing a docketed capture drops its entry in the close commit; closing
// one off the docket writes the commit it always did.
func TestCloseCaptureSettlesDocket(t *testing.T) {
	for _, wf := range []string{dash.IdeaWorkflow, dash.IntentWorkflow} {
		t.Run(wf, func(t *testing.T) {
			root := newCaptureBureaucracy(t, wf, "alpha", "mine", "# mine\n")
			gittest.WriteAndCommit(t, root, docket.FileName, "alpha/before\nalpha/mine\nalpha/after\n", "docket")
			if err := CloseCapture(root, "alpha", "mine"); err != nil {
				t.Fatal(err)
			}
			requireFlipCarriesDocket(t, root, "HEAD", "mine", "alpha/before\nalpha/after\n", "MoE-Docket-Removed: alpha/mine")
		})
	}

	root := newIdeaBureaucracy(t, "alpha", "free", "# free\n")
	gittest.WriteAndCommit(t, root, docket.FileName, "alpha/other\n", "docket")
	before := docketHead(t, root)
	if err := CloseCapture(root, "alpha", "free"); err != nil {
		t.Fatal(err)
	}
	if docketHead(t, root) != before {
		t.Fatal("an undocketed close rewrote the docket")
	}
	if got, want := gittest.Output(t, root, "log", "-1", "--format=%B"),
		"Close idea alpha/free\n\nMoE-Run: free\nMoE-Project: alpha\nMoE-Workflow: idea"; got != want {
		t.Fatalf("undocketed close commit changed:\n%s\nwant:\n%s", got, want)
	}
}

// A promote hands a docketed idea's entry to the destination in place, in
// the mark commit, through both promote routes; into a workflow the docket
// does not ride, the entry is dropped and none is added.
func TestPromoteSettlesDocket(t *testing.T) {
	opts := PromoteOptions{Workflow: "sdlc", FirstStage: "design", DocketRides: true}
	for name, promote := range map[string]func(root string, o PromoteOptions) (Promoted, error){
		"plain": func(root string, o PromoteOptions) (Promoted, error) {
			return Promote(root, "alpha", "my-idea", o, io.Discard, io.Discard)
		},
		"conversation": func(root string, o PromoteOptions) (Promoted, error) {
			return PromoteWithOrigin(root, "alpha", "my-idea", o, io.Discard, io.Discard, promotionOrigin())
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := newIdeaBureaucracy(t, "alpha", "my-idea", "# my idea\n")
			gittest.WriteAndCommit(t, root, docket.FileName, "alpha/before\nalpha/my-idea\nalpha/after\n", "docket")
			p, err := promote(root, opts)
			if err != nil || p.MarkErr != nil {
				t.Fatalf("promote: %+v %v", p, err)
			}
			mark := gittest.Output(t, root, "log", "-1", "--format=%H", "--grep=^Promote idea alpha/my-idea")
			dest := "alpha/" + p.Run.ID
			requireFlipCarriesDocket(t, root, mark, "my-idea", "alpha/before\n"+dest+"\nalpha/after\n",
				"MoE-Promoted-To: "+dest, "MoE-Docket-Added: "+dest, "MoE-Docket-Removed: alpha/my-idea")
		})
	}

	t.Run("unridden workflow", func(t *testing.T) {
		root := newIdeaBureaucracy(t, "alpha", "my-idea", "# my idea\n")
		gittest.WriteAndCommit(t, root, docket.FileName, "alpha/before\nalpha/my-idea\n", "docket")
		o := opts
		o.DocketRides = false
		p, err := Promote(root, "alpha", "my-idea", o, io.Discard, io.Discard)
		if err != nil || p.MarkErr != nil {
			t.Fatalf("promote: %+v %v", p, err)
		}
		mark := gittest.Output(t, root, "log", "-1", "--format=%H", "--grep=^Promote idea alpha/my-idea")
		requireFlipCarriesDocket(t, root, mark, "my-idea", "alpha/before\n", "MoE-Docket-Removed: alpha/my-idea")
		if body := gittest.Output(t, root, "log", "-1", "--format=%B", mark); strings.Contains(body, "MoE-Docket-Added") {
			t.Fatalf("an unridden destination joined the docket:\n%s", body)
		}
	})

	t.Run("undocketed", func(t *testing.T) {
		root := newIdeaBureaucracy(t, "alpha", "my-idea", "# my idea\n")
		gittest.WriteAndCommit(t, root, docket.FileName, "alpha/other\n", "docket")
		before := docketHead(t, root)
		if p, err := Promote(root, "alpha", "my-idea", opts, io.Discard, io.Discard); err != nil || p.MarkErr != nil {
			t.Fatalf("promote: %+v %v", p, err)
		}
		if docketHead(t, root) != before {
			t.Fatal("an undocketed promote rewrote the docket")
		}
	})
}
