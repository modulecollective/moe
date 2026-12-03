package runopen

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

func promotionOrigin() *actionorigin.Origin {
	return &actionorigin.Origin{Conversation: "conversation", Turn: "turn", Message: "message", Action: strings.Repeat("a", 128)}
}

func TestConversationPromotionSubstepsAreIndependentlyIdempotent(t *testing.T) {
	root := newIdeaBureaucracy(t, "alpha", "my-idea", "# Original seed\n")
	if _, err := input.Add(root, "alpha", "my-idea", "First pending note"); err != nil {
		t.Fatal(err)
	}
	ping, err := input.Ask(root, "alpha", "my-idea", "alpha/my-idea", "Which API?", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := input.Answer(root, "alpha", "my-idea", ping.ID, "Original answer"); err != nil {
		t.Fatal(err)
	}
	before := gittest.HeadSHA(t, root)
	opts := PromoteOptions{Workflow: "sdlc", FirstStage: "design", Agent: "claude"}
	origin := promotionOrigin()
	promoted, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin)
	if err != nil || promoted.MarkErr != nil {
		t.Fatalf("promote: %+v %v", promoted, err)
	}
	if promoted.Run.ID == "my-idea" || promoted.Run.Agent != "claude" || len(promoted.Run.Documents) != 0 {
		t.Fatalf("wrong creation: %+v", promoted.Run)
	}
	if count := gittest.Output(t, root, "rev-list", "--count", before+"..HEAD"); count != "3" {
		t.Fatalf("promotion must remain three events: %s", count)
	}
	evidence, found, err := FindPromotionOrigin(root, "alpha", "my-idea", opts, origin)
	if err != nil || !found || !evidence.Marked || !evidence.CarryComplete || evidence.Carried != 2 || evidence.Run.ID != promoted.Run.ID {
		t.Fatalf("incomplete evidence: %+v %v %v", evidence, found, err)
	}
	file, err := input.Load(root, "alpha", promoted.Run.ID)
	if err != nil || len(file.Notes) != 2 || file.Notes[0].Text != "First pending note" || file.Notes[1].Question != "Which API?" || file.Notes[1].Text != "Original answer" {
		t.Fatalf("carry lost original input: %+v %v", file, err)
	}
	seed, err := os.ReadFile(filepath.Join(root, run.ContentPath("alpha", promoted.Run.ID, "design")))
	if err != nil || string(seed) != "# Original seed\n" {
		t.Fatalf("seed: %q %v", seed, err)
	}
	// The source is now terminal and its canvas may evolve independently. A
	// retransmission recovers creation before trying to validate or re-seed it.
	gittest.WriteAndCommit(t, root, run.ContentPath("alpha", "my-idea", "idea"), "# Later source bytes\n", "Later operator evidence")
	head := gittest.HeadSHA(t, root)
	retry, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin)
	if err != nil || retry.MarkErr != nil || retry.Run.ID != promoted.Run.ID || gittest.HeadSHA(t, root) != head {
		t.Fatalf("duplicate promotion: %+v %v", retry, err)
	}
	opts.Agent = "codex"
	if _, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed scope rebound: %v", err)
	}
	if _, _, err := FindPromotionOrigin(root, "alpha", "my-idea", opts, origin); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed recovery scope accepted: %v", err)
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty: %s", status)
	}
}

func TestConversationPromotionPartialSubstepsAndLostAcknowledgments(t *testing.T) {
	for _, failed := range []string{"Promote idea", "Carry "} {
		t.Run(failed, func(t *testing.T) {
			root := newIdeaBureaucracy(t, "alpha", "my-idea", "# Original seed\n")
			if _, err := input.Add(root, "alpha", "my-idea", "Only one copy"); err != nil {
				t.Fatal(err)
			}
			opts := PromoteOptions{Workflow: "sdlc", FirstStage: "design"}
			origin := promotionOrigin()
			hooks := t.TempDir()
			script := "#!/bin/sh\nIFS= read -r subject < \"$1\"\ncase \"$subject\" in '" + failed + "'*) exit 1;; esac\n"
			if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "config", "core.hooksPath", hooks)
			partial, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin)
			if err != nil || partial.Run == nil || partial.MarkErr == nil {
				t.Fatalf("partial failure hidden: %+v %v", partial, err)
			}
			if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("failed substep left uncommitted files: %s", status)
			}
			head := gittest.HeadSHA(t, root)
			evidence, found, err := FindPromotionOrigin(root, "alpha", "my-idea", opts, origin)
			if err != nil || !found || evidence.Run.ID != partial.Run.ID || evidence.Marked != (failed == "Carry ") || evidence.CarryComplete {
				t.Fatalf("partial receipts: %+v %v %v", evidence, found, err)
			}
			if gittest.HeadSHA(t, root) != head {
				t.Fatal("recovery performed missing substep")
			}
			gittest.Run(t, root, "config", "--unset", "core.hooksPath")
			gittest.LoseCommitAcknowledgment(t)
			uncertain, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin)
			// Landed substeps are outcomes, whatever Git reported (journal
			// condition 2), so the retransmission completes the promotion.
			if err != nil || uncertain.Run.ID != partial.Run.ID || uncertain.MarkErr != nil {
				t.Fatalf("lost substep acknowledgment: %+v %v", uncertain, err)
			}
			if gittest.HeadSHA(t, root) == head {
				t.Fatal("test missed committed substep window")
			}
			if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("committed substep rolled back: %s", status)
			}
			evidence, found, err = FindPromotionOrigin(root, "alpha", "my-idea", opts, origin)
			if err != nil || !found || !evidence.Marked || !evidence.CarryComplete {
				t.Fatalf("lost-ACK receipt recovery: %+v %v %v", evidence, found, err)
			}
			complete, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin)
			if err != nil || complete.MarkErr != nil || complete.Run.ID != partial.Run.ID {
				t.Fatalf("retry: %+v %v", complete, err)
			}
			file, err := input.Load(root, "alpha", complete.Run.ID)
			if err != nil || len(file.Notes) != 1 || file.Notes[0].Text != "Only one copy" {
				t.Fatalf("duplicate carry: %+v %v", file, err)
			}
			head = gittest.HeadSHA(t, root)
			if _, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin); err != nil {
				t.Fatal(err)
			}
			if gittest.HeadSHA(t, root) != head {
				t.Fatal("completed retransmission committed again")
			}
		})
	}
}

func TestConversationPromotionEmptyCarryIsNoOpAndReopenedSourceRefuses(t *testing.T) {
	root := newIdeaBureaucracy(t, "alpha", "my-idea", "# Original seed\n")
	opts := PromoteOptions{Workflow: "sdlc", FirstStage: "design"}
	origin := promotionOrigin()
	before := gittest.HeadSHA(t, root)
	promoted, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin)
	if err != nil || promoted.MarkErr != nil {
		t.Fatalf("promote: %+v %v", promoted, err)
	}
	if count := gittest.Output(t, root, "rev-list", "--count", before+"..HEAD"); count != "2" {
		t.Fatalf("empty carry invented an event: %s", count)
	}
	if _, err := os.Stat(filepath.Join(root, input.Path("alpha", promoted.Run.ID))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty destination input materialized: %v", err)
	}
	evidence, found, err := FindPromotionOrigin(root, "alpha", "my-idea", opts, origin)
	if err != nil || !found || !evidence.Marked || !evidence.CarryComplete || evidence.Carried != 0 {
		t.Fatalf("empty carry evidence: %+v %v %v", evidence, found, err)
	}
	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusInProgress
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Commit(t, root, "Reopened source fixture")
	if _, err := input.Add(root, "alpha", "my-idea", "Later request belongs to a different promotion"); err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	retry, err := PromoteWithOrigin(root, "alpha", "my-idea", opts, io.Discard, io.Discard, origin)
	if err != nil || retry.MarkErr == nil || gittest.HeadSHA(t, root) != head {
		t.Fatalf("old action consumed reopened source: %+v %v", retry, err)
	}
}
