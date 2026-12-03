package cli

import (
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/stylesheet"
)

func TestConversationSelectorIsNotAWorkflowOrLegacyAlias(t *testing.T) {
	for _, src := range []string{
		"conversation.turn { agent:codex; model-codex:conversation-model; }",
		"* { agent:codex; } sdlc.design {agent:claude;}",
	} {
		sheet, err := stylesheet.Parse([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		if err := sheet.Validate(stylesheetVocab()); err != nil {
			t.Fatal(err)
		}
		if got := sheet.Agent("conversation", "turn"); got != "codex" {
			t.Fatalf("selection: %s", got)
		}
	}
	if _, registered := workflows["conversation"]; registered {
		t.Fatal("conversation registered as runnable workflow")
	}
	for _, src := range []string{"conversation {agent:claude;}", "conversation.misspelled {agent:claude;}", "chat.chat {agent:claude;}", ".chat {agent:claude;}"} {
		sheet, err := stylesheet.Parse([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		if err := sheet.Validate(stylesheetVocab()); err == nil {
			t.Fatalf("unsupported selector accepted: %s", src)
		}
	}
}

func TestConversationSelectionRereadsCanonicalPolicyAtEachBoundary(t *testing.T) {
	root := gittest.InitSeeded(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, `* {agent:codex;model-codex:x;model-claude:c;} sdlc.design {agent:claude;} conversation.turn {model-codex:conversation-x;}`, "policy")
	name, model, err := conversationSelection(root)
	if err != nil || name != "codex" || model != "conversation-x" {
		t.Fatalf("first: %s %s %v", name, model, err)
	}
	if _, err := overrides.SetAgent(root, "claude", nil); err != nil {
		t.Fatal(err)
	}
	name, model, err = conversationSelection(root)
	if err != nil || name != "claude" || model != "c" {
		t.Fatalf("global default: %s %s %v", name, model, err)
	}
	t.Setenv("MOE_FORCE_AGENT", "codex")
	name, model, err = conversationSelection(root)
	if err != nil || name != "codex" || model != "conversation-x" {
		t.Fatalf("emergency: %s %s %v", name, model, err)
	}
	t.Setenv("MOE_FORCE_AGENT", "")
	if _, err := overrides.SetAgent(root, "", nil); err != nil {
		t.Fatal(err)
	}
	name, model, err = conversationSelection(root)
	if err != nil || name != "codex" || model != "conversation-x" {
		t.Fatalf("reset: %s %s %v", name, model, err)
	}
	gittest.WriteAndCommit(t, root, stylesheet.FileName, `* {agent:codex;model-codex:next-x;}`, "changed effective model")
	name, model, err = conversationSelection(root)
	if err != nil || name != "codex" || model != "next-x" {
		t.Fatalf("reload: %s %s %v", name, model, err)
	}
}
