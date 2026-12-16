package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sync"
	"github.com/modulecollective/moe/internal/trailers"
)

// A red default branch puts its own fix at the top of the docket. Each tick
// the heartbeat reads, for every project with a docket entry or a run merged
// in the last day, the CI verdict on the default branch's head commit. A
// failed workflow files one fix run and places it first on the single
// docket, so every later live entry, in any project, waits behind it while it
// is the head, even when the fix itself is held. The order governs automatic
// rides and CI repairs only; PR polling, merges of green docketed PRs and
// explicit work keep their own conditions. A branch that turns green before
// the fix is started takes the entry off and closes it.

// redFixBase is the slug base of a red-branch fix run.
const redFixBase = "fix-red-default-branch"

// redWatchAfterMerge is how long a project stays watched after one of its
// runs merges, on the docket or not: the merge that takes a project's last
// entry off the docket is the one whose CI has yet to run on the branch.
const redWatchAfterMerge = 24 * time.Hour

// ghRunLimit bounds the default-branch run list: enough rows to cover the
// branch's active workflows on its newest commit.
const ghRunLimit = 25

// ghCIRun is the projection of `gh run list --branch <default>`.
type ghCIRun struct {
	WorkflowName string `json:"workflowName"`
	Conclusion   string `json:"conclusion"`
	Status       string `json:"status"`
	URL          string `json:"url"`
	HeadSha      string `json:"headSha"`
}

// runGH is the bounded `gh` runner, sync.GH. It is a var so tests can
// drive the gather without a real GitHub (or a fake gh on PATH).
var runGH = sync.GH

// branchVerdict is the CI verdict on a branch's newest commit.
type branchVerdict struct {
	// Head is the newest commit any run was recorded for; "" when the
	// branch has no runs.
	Head string
	// Failed lists the head's failed workflows, one row each.
	Failed []ghCIRun
	// Pending says a workflow on the head has not finished.
	Pending bool
}

// Red reports a failure on the head. Green needs every workflow finished
// and none failed; a head still running and not yet failed has no verdict.
func (v branchVerdict) Red() bool   { return len(v.Failed) > 0 }
func (v branchVerdict) Green() bool { return v.Head != "" && !v.Pending && len(v.Failed) == 0 }

// gatherBranchVerdict reads the latest run per workflow on branch's newest
// commit. gh returns runs newest-first, so the first row's head is the
// branch's, and the first row seen per workflow on it is that workflow's
// verdict.
func gatherBranchVerdict(repo, branch string) (branchVerdict, error) {
	raw, err := runGH("run", "list", "--repo", repo,
		"--branch", branch, "--limit", fmt.Sprint(ghRunLimit),
		"--json", "workflowName,conclusion,status,url,headSha")
	if err != nil {
		return branchVerdict{}, err
	}
	var runs []ghCIRun
	if err := json.Unmarshal(raw, &runs); err != nil {
		return branchVerdict{}, fmt.Errorf("parse gh run list output: %w", err)
	}
	var v branchVerdict
	if len(runs) == 0 {
		return v, nil
	}
	v.Head = runs[0].HeadSha
	seen := map[string]bool{}
	for _, r := range runs {
		if r.HeadSha != v.Head || seen[r.WorkflowName] {
			continue
		}
		seen[r.WorkflowName] = true
		switch {
		case r.Status != "completed":
			v.Pending = true
		case ciRunFailed(r.Conclusion):
			v.Failed = append(v.Failed, r)
		}
	}
	slices.SortFunc(v.Failed, func(a, b ghCIRun) int { return strings.Compare(a.WorkflowName, b.WorkflowName) })
	return v, nil
}

// ciRunFailed is a completed run's conclusion that makes the branch red.
func ciRunFailed(conclusion string) bool {
	switch conclusion {
	case "failure", "timed_out", "startup_failure":
		return true
	}
	return false
}

// watchDefaultBranches reads default-branch CI for every project with a
// docket entry or a run merged within redWatchAfterMerge, and files or
// clears its red-branch fix. Any other project is not read.
func (g *heartbeatGate) watchDefaultBranches(sc *boardScan, projects []*project.Metadata, now time.Time, log io.Writer) {
	doc, err := docket.Read(g.root)
	if err != nil {
		return
	}
	watched := map[string]bool{}
	for _, e := range doc.Entries {
		watched[e.Project] = true
	}
	for _, md := range sc.mds {
		if md.Status == run.StatusMerged && sc.idx != nil &&
			now.Sub(sc.idx.LastActivity[md.Project+"/"+md.ID]) < redWatchAfterMerge {
			watched[md.Project] = true
		}
	}
	for _, pj := range projects {
		if !watched[pj.ID] || pj.DefaultBranch == "" {
			continue
		}
		repo, err := push.GHRepoSpec(pj)
		if err != nil {
			continue
		}
		v, err := gatherBranchVerdict(repo, pj.DefaultBranch)
		if err != nil {
			fmt.Fprintf(log, "heartbeat: read %s CI on %s: %v\n", pj.ID, pj.DefaultBranch, err)
			continue
		}
		switch {
		case v.Red():
			g.fileRedFix(sc, pj, v, log)
		case v.Green():
			g.clearRedFix(sc, doc, pj.ID, log)
		}
	}
}

// fileRedFix files one fix run for a red head, parked with the failure as
// its design brief, and places it at the top of the docket. Nothing is
// filed while a run with the slug base is open in the project — a parked
// fix holds its project until the operator acts — and nothing is filed
// for a head an earlier fix already named.
func (g *heartbeatGate) fileRedFix(sc *boardScan, pj *project.Metadata, v branchVerdict, log io.Writer) {
	for _, md := range sc.mds {
		if md.Project != pj.ID || !slugBaseMatches([]string{md.ID}, redFixBase) {
			continue
		}
		if md.Status == run.StatusInProgress || md.Status == run.StatusPushed {
			return
		}
		if redFixNamesHead(g.root, md, v.Head) {
			return
		}
	}
	body := redFixBody(pj, v)
	var filed string
	err := g.withRepo(repolock.Options{Purpose: "red-branch-fix", Run: pj.ID + "/" + redFixBase}, func() error {
		md, err := run.New(g.root, pj.ID, run.Options{
			IDBase:     redFixBase,
			Workflow:   sdlcWorkflow,
			SeedDocs:   map[string]string{"design": body},
			Trailers:   trailers.Block{Consent: rideDynamic.String()},
			AllowDirty: true,
		})
		if err != nil {
			return err
		}
		filed = md.ID
		e := docket.Entry{Project: pj.ID, Slug: md.ID}
		_, err = docket.UpdateLocked(g.root, docket.Change{
			Edit: func(cur []docket.Entry) ([]docket.Entry, error) {
				return append([]docket.Entry{e}, cur...), nil
			},
			Subject:  "Docket: place " + e.Key() + " first — " + pj.DefaultBranch + " is red",
			Trailers: trailers.Block{Consent: rideDynamic.String()},
		})
		return err
	})
	if err != nil {
		fmt.Fprintf(log, "heartbeat: file red-branch fix for %s: %v\n", pj.ID, err)
		return
	}
	fmt.Fprintf(log, "heartbeat: %s is red at %s — filed %s/%s first on the docket\n",
		pj.DefaultBranch, git.ShortSHA(v.Head), pj.ID, filed)
}

// clearRedFix takes a green branch's docketed fix runs that nothing has
// started off the docket and closes them through the sdlc close path. A
// fix whose design has a turn or an open session stays; a fix the
// operator took off the docket is theirs, and stays open.
func (g *heartbeatGate) clearRedFix(sc *boardScan, doc docket.Doc, projectID string, log io.Writer) {
	for _, e := range doc.Entries {
		md := sc.byKey[e.Key()]
		if e.Project != projectID || md == nil || md.Workflow != sdlcWorkflow ||
			md.Status != run.StatusInProgress || !slugBaseMatches([]string{md.ID}, redFixBase) {
			continue
		}
		if sha, _, err := run.LatestWorkTurnSHA(g.root, md.Project, md.ID, "design"); err != nil || sha != "" || openSessionStage(g.root, md) != "" {
			continue
		}
		key := e.Key()
		if err := g.docketWrite("Docket: drop "+key+" — the default branch is green", func(cur []docket.Entry) []docket.Entry {
			return slices.DeleteFunc(cur, func(x docket.Entry) bool { return x.Key() == key })
		}); err != nil {
			fmt.Fprintf(log, "heartbeat: drop %s: %v\n", key, err)
			continue
		}
		err := g.gated(func() error {
			return closeRunInProcess(g.root, sdlcWorkflow, sdlcCloseSubject+"\n\nThe default branch turned green before the fix was picked.",
				releaseWorkspaceCleanup, md.Project, md.ID, io.Discard, log, trailers.Block{Consent: rideDynamic.String()})
		})
		if err != nil {
			fmt.Fprintf(log, "heartbeat: close %s: %v\n", key, err)
			continue
		}
		fmt.Fprintf(log, "heartbeat: the default branch is green — dropped and closed %s\n", key)
	}
}

// redFixNamesHead reports whether a fix's brief names head: the record
// that keeps a head from being filed twice, across restarts. A fix filed
// before fixes were runs kept its brief in the idea document.
func redFixNamesHead(root string, md *run.Metadata, head string) bool {
	doc := "design"
	if md.Workflow == dash.IdeaWorkflow {
		doc = dash.IdeaDocID
	}
	body, err := os.ReadFile(root + "/" + run.ContentPath(md.Project, md.ID, doc))
	return err == nil && strings.Contains(string(body), head)
}

// redFixBody is the fix run's brief: what failed, where, on which head.
func redFixBody(pj *project.Metadata, v branchVerdict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Fix the red %s branch\n\n", pj.DefaultBranch)
	fmt.Fprintf(&b, "CI failed on %s's head commit `%s`:\n\n", pj.DefaultBranch, v.Head)
	for _, r := range v.Failed {
		fmt.Fprintf(&b, "- %s (%s): %s\n", r.WorkflowName, r.Conclusion, r.URL)
	}
	b.WriteString("\nThe heartbeat placed this fix first on the shared docket. While it\n" +
		"stays first, later entries across all projects wait for automatic\n" +
		"rides and CI repairs. Eligible docketed PRs can still merge. When the\n" +
		"default branch turns green, the heartbeat drops and closes this fix\n" +
		"only if it is still on the docket and work has yet to start.\n")
	return b.String()
}
