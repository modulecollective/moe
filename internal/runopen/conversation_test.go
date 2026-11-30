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
