package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/journal"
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

// readReviewGateExtras parses the review canvas's gate fence. A missing or
// malformed fence reads as no extras: the status check owns that failure.
func readReviewGateExtras(canvas string) reviewGateExtras {
	var x reviewGateExtras
	if payload, ok := stageGateJSON(canvas); ok {
		_ = json.Unmarshal(payload, &x)
	}
	x.Serves = strings.TrimSpace(x.Serves)
	return x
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
	x := readReviewGateExtras(canvas)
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
	ref := qualifyIntentRef(md.Project, readReviewGateExtras(canvas).Serves)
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

// applyReviewChores opens the chores a passing review gate names and
// appends their runs to the docket. Warn-only: a mechanical or cooling
// chore is refused with a line and the rest still open.
//
// The agent chose these chores, so both commits carry MoE-Consent whoever
// started the review: the ride's level under a docket ride, and "none" (a
// machine turn with no ride in flight) under a hand-typed review.
func applyReviewChores(root string, md *run.Metadata, stderr io.Writer) {
	if passed, err := reviewStageGate(root, md); err != nil || !passed {
		return
	}
	body, exists, err := journal.Read(root, run.ContentPath(md.Project, md.ID, "review"))
	if err != nil || !exists {
		return
	}
	canvas := string(body)
	if !rideWalkActive {
		defer withRideMode(rideNone)()
	}
	var opened []docket.Entry
	for _, name := range readReviewGateExtras(canvas).Chores {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		res, err := openChoreInProcess(root, md.Project, name, choreOpenNominated)
		if err != nil {
			moePrintf(stderr, "review: chore %s/%s not opened: %v\n", md.Project, name, err)
			continue
		}
		moePrintf(stderr, "review: opened judged chore %s/%s as %s/%s\n", md.Project, name, md.Project, res.Metadata.ID)
		opened = append(opened, docket.Entry{Project: md.Project, Slug: res.Metadata.ID})
	}
	if len(opened) > 0 {
		appendDocketEntries(root, "Docket: append chore runs review nominated", opened, stderr)
	}
}

// reviewChoresSection lists the project's judged chores review may
// nominate: no open run, not cooling down. "" when there are none.
func reviewChoresSection(root string, md *run.Metadata) string {
	states, err := gatherChoreStates(root, md.Project)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, st := range states {
		d := st.Definition
		if !d.Judged() || st.OpenRun != "" || st.CooldownBlocking {
			continue
		}
		fmt.Fprintf(&b, "- `%s` — when %s\n", d.Name, d.When)
	}
	if b.Len() == 0 {
		return ""
	}
	return "## Judged chores\n\n" +
		"These chores of this project open when a landed change satisfies their\n" +
		"`when`. If this run's change does, name the chore in the gate's\n" +
		"`chores` list; the harness opens it when the gate passes and appends\n" +
		"its run to the docket.\n\n" + b.String()
}
