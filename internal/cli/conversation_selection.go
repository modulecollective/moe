package cli

import (
	"time"

	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/stylesheet"
)

// Conversation selection uses the existing precedence with no explicit backend
// or run binding. The non-workflow selector never becomes a runnable workflow.
// Re-read the canonical root before each actual admission, including after wait.
func conversationSelection(root string, now time.Time) (string, string, time.Time, error) {
	sheet, err := stylesheet.Load(root)
	if err == nil {
		err = sheet.Validate(stylesheetVocab())
	}
	if err != nil {
		return "", "", time.Time{}, err
	}
	return selectStageAgent(root, sheet, stageSessionOpts{}, &run.Metadata{Workflow: "conversation"}, "turn", "", now)
}
