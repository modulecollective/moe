package cli

import (
	"strings"
	"testing"

	moe "github.com/modulecollective/moe"
	"github.com/modulecollective/moe/internal/run"
)

// TestStagePromptsTeachEveryParsedToken is the contract-coverage check
// behind the what-not-how cut: every token the harness parses from an
// sdlc stage's canvas is taught in that stage's always-on prompt, for
// both backends, interactive and headless. The fragments are free to
// lose technique; they are not free to lose a contract.
//
// The token lists come from the parsers: parseStageGate and reviewStageGate's Followups filed
// check, writePRBodyFile's `## PR body` slice, the push skeleton, and
// the paths commitFilings and the hygiene gate read: new run canvases
// and lore entries.
func TestStagePromptsTeachEveryParsedToken(t *testing.T) {
	followupGrammar := []string{"/projects/tele/runs/<slug>/documents/design/content.md", "`lore/<slug>.md`", "`## Gate`"}
	gate := []string{"## Gate", "```json", `{"status":"blocked"}`, `"review_files":[{"path":`}
	stages := map[string][]string{
		"design": {`"status"`, "**blocked:**", "**ready:**", "**close:**", "## Design review"},
		"build": {"code.md", "test.md", `{"status":"close"}`, `{"status":"ready","ship":"none"}`,
			"`ready`", "(agent fills: …)", "What wasn't verified"},
		"review": {`{"status":"ready"}`, `{"status":"blocked","escalate":true,"reason":"Retrying a timed-out publish can send the same invoice twice."}`,
			`{"status":"close"}`, `"serves":"<project>/<intent>"`, `"chores":["<name>"]`,
			"## Findings", "## Rounds", "## Evidence Reviewed", "## Fixes applied", "## Followups filed"},
		"push": {"## PR body", "## Ship readiness", "## Conflicts surfaced"},
	}
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}
	for stage, tokens := range stages {
		want := append(append(append([]string{}, gate...), followupGrammar...), tokens...)
		if stage == "push" {
			// Push's canvas has no gate of its own to teach.
			want = append(append([]string{}, followupGrammar...), tokens...)
		}
		for _, agent := range []string{"claude", "codex"} {
			for _, headless := range []bool{false, true} {
				p, _, err := buildSystemPrompt(root, md, stage, "/sandbox/clone", stage == "design", agent)
				if err != nil {
					t.Fatal(err)
				}
				if headless {
					p += oneShotPromptDelimiter + moe.OneShot("sdlc")
				}
				for _, tok := range want {
					if !strings.Contains(p, tok) {
						t.Errorf("%s/%s headless=%v: prompt does not teach %q", stage, agent, headless, tok)
					}
				}
			}
		}
	}
}
