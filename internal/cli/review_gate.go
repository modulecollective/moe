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

// reviewGateExtras is the review gate's optional payload. An omitted
// field has its zero value. A present field must have the declared shape.
type reviewGateExtras struct {
	Serves reviewGateString `json:"serves"`
	Chores reviewGateChores `json:"chores"`
}

type reviewGateString string

func (s *reviewGateString) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value == nil {
		return errors.New("review gate string cannot be null")
	}
	*s = reviewGateString(*value)
	return nil
}

type reviewGateChores []reviewGateString

func (c *reviewGateChores) UnmarshalJSON(data []byte) error {
	var values []reviewGateString
	if err := json.Unmarshal(data, &values); err != nil {
		return err
	}
	if values == nil {
		return errors.New("review gate chores cannot be null")
	}
	*c = values
	return nil
}

func readReviewGateExtras(canvas string) (reviewGateExtras, error) {
	var extras reviewGateExtras
	if payload, ok := stageGateJSON(canvas); ok {
		if err := json.Unmarshal(payload, &extras); err != nil {
			return reviewGateExtras{}, err
		}
	}
	return extras, nil
}

// qualifyIntentRef qualifies a bare intent slug with the run's project.
func qualifyIntentRef(projectID, ref string) string {
	if ref == "" || strings.Contains(ref, "/") {
		return ref
	}
	return projectID + "/" + ref
}

// validatedReviewExtras checks the fields shared by the stage and its effects.
func validatedReviewExtras(root string, md *run.Metadata, canvas string) (reviewGateExtras, string) {
	extras, err := readReviewGateExtras(canvas)
	if err != nil {
		return extras, "invalid review gate: " + err.Error()
	}
	serves := strings.TrimSpace(string(extras.Serves))
	if serves == "" {
		return extras, ""
	}
	ref := qualifyIntentRef(md.Project, serves)
	if _, _, err := splitProjectRun(ref); err != nil {
		return extras, fmt.Sprintf("serves %q: %v", serves, err)
	}
	if err := requireOpenIntent(root, ref); err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return extras, fmt.Sprintf("serves %s: no such intent", ref)
		}
		return extras, "serves " + ref + ": " + err.Error()
	}
	return extras, ""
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
	if s, ok := stageGateStatus(canvas); !ok || s != "ready" {
		return paths, nil
	}
	extras, problem := validatedReviewExtras(workRoot, md, canvas)
	if problem != "" {
		return paths, nil
	}
	ref := qualifyIntentRef(md.Project, strings.TrimSpace(string(extras.Serves)))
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
