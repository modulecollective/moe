package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
)

// requireOpenIntent refuses anything but an in-progress intent.
func requireOpenIntent(root, ref string) error {
	projectID, slug, _ := splitProjectRun(ref)
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		return err
	}
	if md.Workflow != dash.IntentWorkflow {
		return fmt.Errorf("%s is a %s run, not an intent", ref, md.Workflow)
	}
	if md.Status != run.StatusInProgress {
		return fmt.Errorf("intent %s is %s", ref, md.Status)
	}
	return nil
}

// openIntentStatusPaths is the review turn's ExtraStagePaths: the
// status.md of every open intent in the session worktree, relative to
// it. Intent canvases are the operator's and stay off the list; a
// status.md missing on disk is left out so `git add` never fails on it.
func openIntentStatusPaths(workRoot string, _ *run.Metadata) ([]string, error) {
	mds, err := run.Scan(workRoot)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, md := range mds {
		if md.Workflow != dash.IntentWorkflow || md.Status != run.StatusInProgress {
			continue
		}
		rel := run.StatusPath(md.Project, md.ID)
		if _, err := os.Stat(filepath.Join(workRoot, rel)); err == nil {
			out = append(out, rel)
		}
	}
	return out, nil
}
