package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/run"
)

// Review is the turn that knows what a run landed, so its gate carries the
// two judgements that need that knowledge: the open intent the run serves,
// and the judged chores whose `when` the change satisfies.
//
//	{"status":"ready","serves":"moe/level-up","chores":["readme-sync"]}
//
// `serves` must name an open intent or the gate does not pass; the link is
// written into the run's run.json in the review turn's own commit, beside
// any edit to that intent's status.md. `chores` are opened after the turn
// closes, through the ordinary nominated-chore path, and appended to the
// docket; a chore that cannot be opened is warned about and the gate
// still passes.

// qualifyIntentRef qualifies a bare intent slug with the run's project.
func qualifyIntentRef(projectID, ref string) string {
	if ref == "" || strings.Contains(ref, "/") {
		return ref
	}
	return projectID + "/" + ref
}

// validateReviewIntent checks the parsed intent before review links or advances.
func validateReviewIntent(root string, md *run.Metadata, serves string) error {
	serves = strings.TrimSpace(serves)
	if serves == "" {
		return nil
	}
	ref := qualifyIntentRef(md.Project, serves)
	if _, _, err := splitProjectRun(ref); err != nil {
		return fmt.Errorf("serves %q: %w", serves, err)
	}
	if err := requireOpenIntent(root, ref); err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return fmt.Errorf("serves %s: no such intent", ref)
		}
		return fmt.Errorf("serves %s: %w", ref, err)
	}
	return nil
}

// reviewStagePaths is review's ExtraStagePaths: the sdlc paths, the status.md
// of every open intent, and — when the gate names one — run.json carrying
// the run's intent link, written here so it lands in the turn's commit.
func reviewStagePaths(workRoot string, md *run.Metadata) ([]string, error) {
	paths, err := stageCommitPathsPresent(workRoot, md)
	if err != nil {
		return nil, err
	}
	status, err := openIntentStatusPaths(workRoot, md)
	if err != nil {
		return nil, err
	}
	paths = append(paths, status...)
	// The turn's canvas is on disk in the worktree, not yet committed.
	body, err := os.ReadFile(filepath.Join(workRoot, run.ContentPath(md.Project, md.ID, "review")))
	if err != nil {
		return paths, nil
	}
	gate, err := parseStageGate(string(body), "review", "")
	if err != nil || gate.Status != "ready" || validateReviewIntent(workRoot, md, gate.Serves) != nil {
		return paths, nil
	}
	ref := qualifyIntentRef(md.Project, strings.TrimSpace(gate.Serves))
	if ref == "" || ref == md.Intent {
		return paths, nil
	}
	fresh, err := run.Load(workRoot, md.Project, md.ID)
	if err != nil {
		return nil, err
	}
	fresh.Intent = ref
	if err := run.Save(workRoot, fresh); err != nil {
		return nil, err
	}
	md.Intent = ref
	return append(paths, filepath.Join(run.Dir(md.Project, md.ID), "run.json")), nil
}
