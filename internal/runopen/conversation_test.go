package runopen

import (
	"errors"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

func TestConversationOpenExactlyOnceAndArgumentsStayBound(t *testing.T) {
	root := newIdeaBureaucracy(t, "alpha", "seed", "# seed\n")
	origin := &actionorigin.Origin{Conversation: "conversation", Turn: "turn", Message: "message", Action: "create"}
	opts := run.Options{IDBase: "requested", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Requested idea\n\nOriginal instructions.\n"}}
	first, err := OpenWithOrigin(root, "alpha", opts, origin)
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	retry, err := OpenWithOrigin(root, "alpha", opts, origin)
	if err != nil || retry.ID != first.ID || gittest.HeadSHA(t, root) != head {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if first.Status != run.StatusInProgress || len(first.Documents) != 0 {
		t.Fatal("open executed a stage")
	}
	message := gittest.Output(t, root, "log", "-1", "--format=%B")
	for _, want := range []string{"MoE-Conversation-Action: turn/create", "MoE-Run: requested", "MoE-Project: alpha", "MoE-Kind: open"} {
		if !strings.Contains(message, want) {
			t.Errorf("missing %s", want)
		}
	}
	opts.SeedDocs["idea"] = "# Different\n"
	if _, err := OpenWithOrigin(root, "alpha", opts, origin); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed body: %v", err)
	}
	opts.SeedDocs["idea"] = "# Requested idea\n\nOriginal instructions.\n"
	opts.Workflow = "sdlc"
	if _, err := OpenWithOrigin(root, "alpha", opts, origin); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed workflow: %v", err)
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty: %s", status)
	}
}

func TestConversationOpenLostAcknowledgmentPreservesCommittedRun(t *testing.T) {
	root := newIdeaBureaucracy(t, "alpha", "seed", "# seed\n")
	origin := &actionorigin.Origin{Conversation: "conversation", Turn: "turn", Message: "message", Action: "create"}
	opts := run.Options{IDBase: "requested", Workflow: "sdlc", SeedDocs: map[string]string{"design": "# Original brief\n"}}
	before := gittest.HeadSHA(t, root)
	if md, found, err := FindOpenOrigin(root, "alpha", opts, origin); err != nil || found || md != nil {
		t.Fatalf("missing receipt lookup: %+v %v %v", md, found, err)
	}
	if gittest.HeadSHA(t, root) != before {
		t.Fatal("missing receipt allocated a run")
	}
	gittest.LoseCommitAcknowledgment(t)
	// HEAD decides: a landed open is the outcome (journal condition 2).
	if _, err := OpenWithOrigin(root, "alpha", opts, origin); err != nil {
		t.Fatalf("landed open reported as failure: %v", err)
	}
	if gittest.HeadSHA(t, root) == before {
		t.Fatal("test missed committed creation")
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("committed run removed: %s", status)
	}
	head := gittest.HeadSHA(t, root)
	md, found, err := FindOpenOrigin(root, "alpha", opts, origin)
	if err != nil || !found || md.ID != "requested" || len(md.Documents) != 0 {
		t.Fatalf("creation recovery: %+v %v %v", md, found, err)
	}
	if retry, err := OpenWithOrigin(root, "alpha", opts, origin); err != nil || retry.ID != md.ID {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("recovery/retry made a second creation")
	}
	opts.SeedDocs["design"] = "changed body"
	if _, _, err := FindOpenOrigin(root, "alpha", opts, origin); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed lookup accepted: %v", err)
	}
}
