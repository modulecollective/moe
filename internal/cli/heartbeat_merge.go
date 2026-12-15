package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/clonereclaim"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/runowner"
)

// mergeRetryInterval spaces attempts at a head GitHub refused, so a
// persistent refusal (branch protection, a merge queue) costs one call
// per interval rather than one per tick, and a transient one still heals
// without a restart.
const mergeRetryInterval = 30 * time.Minute

// mergeGreen merges the green PRs of docketed runs in projects on the pr
// route: the clock's half of "merge when CI is good". It runs in serve's
// tick with no agent turn, and not while rides are paused. It updates
// this tick's observation in place — a merged PR reads MERGED, a held or
// refused one carries its MergeHold — so the docket walk that follows
// reads the reason a green entry is still waiting.
//
// The local checks only decide whether to ask. What guarantees MoE never
// merges a commit its gated push did not ship is --match-head-commit with
// the journal's recorded head, which GitHub enforces atomically. A lost
// or timed-out reply needs no recovery record: the re-read after the call,
// and every later tick, ask GitHub whether the merge happened.
func (g *heartbeatGate) mergeGreen(sc *boardScan, now time.Time, log io.Writer) {
	g.mu.Lock()
	var prs []*ownedPRChecks
	for _, id := range slices.Sorted(maps.Keys(g.tickPRs)) {
		for i := range g.tickPRs[id] {
			prs = append(prs, &g.tickPRs[id][i])
		}
	}
	g.mu.Unlock()
	pauseChecked, paused := false, false
	for _, p := range prs {
		g.mu.Lock()
		if !p.green() {
			delete(g.greenSeen, p.Run)
			g.mu.Unlock()
			continue
		}
		// Two consecutive green ticks at one head: a rollup can be
		// all-success only because a second workflow has not registered
		// its checks yet.
		second := g.greenSeen[p.Run] == p.Head
		g.greenSeen[p.Run] = p.Head
		tried, triedOK := g.mergeTried[p.Run]
		g.mu.Unlock()

		if hold, waits := mergeHold(sc, *p, nil); hold != "" {
			p.MergeHold, p.MergeHoldWaits = hold, waits
			continue
		}
		if !second {
			continue
		}
		if triedOK && tried.head == p.Head && now.Sub(tried.at) < mergeRetryInterval {
			p.MergeHold, p.MergeHoldWaits = tried.reason, false
			continue
		}
		if !pauseChecked {
			pauseChecked = true
			paused = overrides.Check(g.root) != nil
		}
		if paused {
			continue
		}
		g.mergeOne(p, now, log)
	}
}

// mergeOne is one attempt under the run's owner guard. Everything it
// decided on is re-read there: GitHub first, then the journal.
func (g *heartbeatGate) mergeOne(p *ownedPRChecks, now time.Time, log io.Writer) {
	projectID, runID, err := splitProjectRun(p.Run)
	if err != nil {
		return
	}
	owner, err := runowner.Acquire(g.root, projectID, runID)
	if runowner.IsBusy(err) {
		return
	}
	if err != nil {
		fmt.Fprintf(log, "heartbeat: merge %s: %v\n", p.Run, err)
		return
	}
	defer func() {
		if err := owner.Release(); err != nil {
			fmt.Fprintf(log, "heartbeat: merge %s: release: %v\n", p.Run, err)
		}
	}()
	if err := clonereclaim.CheckRunRecovery(owner); err != nil {
		fmt.Fprintf(log, "heartbeat: merge %s: %v\n", p.Run, err)
		return
	}

	current := gatherPRChecks(p.Run, p.PR)
	if current.Error != "" || current.Head != p.Head || !current.green() {
		return
	}
	sc, ok := newBoardScan(g.root)
	if !ok {
		return
	}
	if hold, waits := mergeHold(sc, current, owner); hold != "" {
		p.MergeHold, p.MergeHoldWaits = hold, waits
		return
	}
	head := sc.idx.PRHead[p.Run]
	pj, err := project.Load(g.root, projectID)
	if err != nil {
		g.refused(p, head, now, "could not read the project: "+err.Error())
		return
	}
	repo, err := push.GHRepoSpec(pj)
	if err != nil {
		g.refused(p, head, now, err.Error())
		return
	}
	method, err := prMergeMethod(repo)
	if err != nil {
		g.refused(p, head, now, err.Error())
		return
	}
	_, mergeErr := runGH("pr", "merge", p.PR, "--"+method, "--match-head-commit", head)

	after := gatherPRChecks(p.Run, p.PR)
	if after.Error == "" && after.State == "MERGED" {
		fmt.Fprintf(log, "heartbeat: merged %s's PR %s at %s (%s)\n", p.Run, p.PR, git.ShortSHA(head), method)
		*p = after
		return
	}
	reason := "GitHub accepted the merge but the PR is still open"
	if mergeErr != nil {
		reason = "GitHub refused the merge: " + mergeErr.Error()
	} else if after.Error != "" {
		reason = "could not re-read the PR after merging: " + after.Error
	}
	fmt.Fprintf(log, "heartbeat: merge %s: %s\n", p.Run, reason)
	g.refused(p, head, now, reason)
}

func (g *heartbeatGate) refused(p *ownedPRChecks, head string, now time.Time, reason string) {
	g.mu.Lock()
	g.mergeTried[p.Run] = mergeAttempt{head: head, at: now, reason: reason}
	g.mu.Unlock()
	p.MergeHold, p.MergeHoldWaits = reason, false
}

const repoMergeFields = "rebaseMergeAllowed,squashMergeAllowed,mergeCommitAllowed"

// prMergeMethod picks the first method the repository allows of rebase,
// squash and merge. Rebase first: it keeps the run's commits on a linear
// default branch, the nearest thing to the merge route's fast-forward.
func prMergeMethod(repo string) (string, error) {
	raw, err := runGH("repo", "view", repo, "--json", repoMergeFields)
	if err != nil {
		return "", err
	}
	var v struct {
		RebaseMergeAllowed bool
		SquashMergeAllowed bool
		MergeCommitAllowed bool
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("parse gh repo view: %w", err)
	}
	switch {
	case v.RebaseMergeAllowed:
		return "rebase", nil
	case v.SquashMergeAllowed:
		return "squash", nil
	case v.MergeCommitAllowed:
		return "merge", nil
	}
	return "", fmt.Errorf("repository %s allows no merge method", strings.TrimSpace(repo))
}
