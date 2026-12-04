package cli

import (
	"encoding/json"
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

// reviewGateExtras is the review gate's optional payload.
type reviewGateExtras struct {
	Serves string   `json:"serves"`
	Chores []string `json:"chores"`
}

func readReviewGateExtras(canvas string) (reviewGateExtras, error) {
	var x reviewGateExtras
	payload, ok := stageGateJSON(canvas)
	if ok {
		if err := json.Unmarshal(payload, &x); err != nil {
			return x, err
		}
	}
	x.Serves = strings.TrimSpace(x.Serves)
	return x, nil
}

// qualifyIntentRef qualifies a bare intent slug with the run's project.
func qualifyIntentRef(projectID, ref string) string {
	if ref == "" || strings.Contains(ref, "/") {
		return ref
	}
	return projectID + "/" + ref
}

// reviewServesProblem is why the gate's `serves` cannot stand, or "".
func reviewServesProblem(root string, md *run.Metadata, canvas string) string {
	x, err := readReviewGateExtras(canvas)
	if err != nil {
		return "invalid review gate: " + err.Error()
	}
	if x.Serves == "" {
		return ""
	}
	ref := qualifyIntentRef(md.Project, x.Serves)
	if _, _, err := splitProjectRun(ref); err != nil {
		return fmt.Sprintf("serves %q: %v", x.Serves, err)
	}
	if err := requireOpenIntent(root, ref); err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return fmt.Sprintf("serves %s: no such intent", ref)
		}
		return "serves " + ref + ": " + err.Error()
	}
	return ""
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
	canvas := string(body)
	if s, ok := stageGateStatus(canvas); !ok || s != "ready" || reviewServesProblem(workRoot, md, canvas) != "" {
		return paths, nil
	}
	extras, _ := readReviewGateExtras(canvas) // checked by reviewServesProblem
	ref := qualifyIntentRef(md.Project, extras.Serves)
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
