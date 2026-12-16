package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/run"
)

// filing is one piece of work a run depends on or deferred: a run the
// run opened (its open commit carries MoE-From-Run naming the run), or a
// run the run's blocked gate names. The scan resolves it to the run doing
// the work and its status. An idea filed before ideas became runs
// resolves through its promotion, when it had one.
type filing struct {
	// Ref is the `<project>/<id>` of the filed or named run.
	Ref string
	// Owner is the filed or named run itself.
	Owner *run.Metadata
	// Settled is true once the work can no longer change: the run is
	// terminal, whatever its workflow. Pushed is not settled; a pushed PR
	// is not a landed prerequisite.
	Settled bool
	// How is the settling status: `merged`, `closed`, or an old idea's
	// `promoted`.
	How string
	// At approximates when it settled: the latest commit naming the
	// settling run. Intent links carry no MoE-Run trailer, so nothing a
	// terminal run routinely receives afterwards moves it.
	At time.Time
}

// runFilings lists md's filings: the runs whose open commit names md in
// MoE-From-Run, then the runs names (a blocked gate's backticked
// tokens, from stageGateSection) identify by `<project>/<slug>` or by a
// bare slug in md's project. A token that names no run on the board, or
// names md itself, is not a filing.
func runFilings(sc *boardScan, md *run.Metadata, names map[string]bool) []filing {
	self := md.Project + "/" + md.ID
	var refs []string
	seen := map[string]bool{}
	var opened []string
	for filed, from := range sc.idx.FromRun {
		if from == self {
			opened = append(opened, filed)
		}
	}
	sort.Strings(opened)
	var named []string
	for tok := range names {
		ref := tok
		if !strings.Contains(ref, "/") {
			ref = md.Project + "/" + ref
		}
		named = append(named, ref)
	}
	sort.Strings(named)
	for _, ref := range append(opened, named...) {
		if ref == self || seen[ref] || sc.byKey[ref] == nil {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	out := make([]filing, 0, len(refs))
	for _, ref := range refs {
		o := sc.byKey[ref]
		f := filing{Ref: ref, Owner: o}
		if run.IsTerminal(o.Status) {
			f.Settled, f.How, f.At = true, o.Status, sc.idx.LastActivity[ref]
		}
		out = append(out, f)
	}
	return out
}

// gateTokenRE matches a backticked token with no whitespace. A slug has
// no spaces, so a hard wrap can move a token whole but never split it.
var gateTokenRE = regexp.MustCompile("`([^`\\s]+)`")

// stageGateSection reads a stage's gate: whether any of its canvases is
// authored blocked, and the backticked tokens named between `## Gate` and
// the next `## ` heading. A directory-form stage reads every file.
func stageGateSection(root string, md *run.Metadata, stage string) (blocked bool, names map[string]bool) {
	files := stageCanvasFiles(md.Workflow, stage)
	if files == nil {
		files = []canvasFile{{}}
	}
	names = map[string]bool{}
	for _, file := range files {
		rel := run.ContentPath(md.Project, md.ID, stage)
		if file.Name != "" {
			rel = run.ContentFilePath(md.Project, md.ID, stage, file.Name)
		}
		body, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		gate, err := parseStageGate(string(body), stage, file.Name)
		if err != nil || gate.Status != "blocked" {
			continue
		}
		blocked = true
		section := parseTestCanvasSections(string(body))["Gate"]
		prose := replaceGateFence("## Gate\n"+section, "\n")
		for _, m := range gateTokenRE.FindAllStringSubmatch(prose, -1) {
			names[m[1]] = true
		}
	}
	return blocked, names
}

// namedBy reports whether a gate's tokens name f: its id, either bare or
// with the `<project>/` prefix. A slug dated on collision (`fix` →
// `fix-2026-11-20`, a machine reuse) still matches the slug the gate
// named, through slugBaseMatches.
func (f filing) namedBy(names map[string]bool) bool {
	kp, kid, _ := strings.Cut(f.Ref, "/")
	for tok := range names {
		tp, tid, prefixed := strings.Cut(tok, "/")
		if !prefixed {
			tp, tid = "", tok
		}
		if (tp == "" || tp == kp) && slugBaseMatches([]string{kid}, tid) {
			return true
		}
	}
	return false
}

// dueFiling returns the filing that makes md due at stage: the stage's
// gate is authored blocked, names the filing, and the filing settled
// after the stage's last work turn. Nil when there is none. The re-check
// moves the work turn past the settlement, so one settlement buys one
// resume.
func dueFiling(sc *boardScan, md *run.Metadata, stage string) *filing {
	last, err := workTurnTime(sc.root, md.Project, md.ID, stage, sc.idx)
	if err != nil || last.IsZero() {
		return nil
	}
	blocked, names := stageGateSection(sc.root, md, stage)
	if !blocked || len(names) == 0 {
		return nil
	}
	for _, f := range runFilings(sc, md, names) {
		if f.Settled && f.At.After(last) && f.namedBy(names) {
			return &f
		}
	}
	return nil
}

// unsettledAdmission is the docket's admission: a first-stage run that
// rootDesignSettled calls unsettled clears the floor's settled leg when it
// is a docket entry, and on nothing else. A docketed run whose turn closed
// with a gate that does not pass is still held, by the floor's gate-park
// leg, until an operator commit on the run or a settled prerequisite its
// gate names releases it.
func unsettledAdmission(sc *boardScan, md *run.Metadata) bool {
	return sc.docketed[md.Project+"/"+md.ID]
}

// prerequisiteResumeKickoff is the line a resumed first-stage turn's
// headless kickoff carries: what settled, and what the re-check owes.
// Empty when the stage is not being resumed by a settled filing.
func prerequisiteResumeKickoff(root string, md *run.Metadata, stage string) string {
	w, err := lookupWorkflow(md.Workflow)
	if err != nil || len(w.Stages()) == 0 || w.Stages()[0] != stage {
		return ""
	}
	sc, ok := newBoardScan(root)
	if !ok {
		return ""
	}
	f := dueFiling(sc, md, stage)
	if f == nil {
		return ""
	}
	return fmt.Sprintf("Your gate names `%s`, which %s since your last turn. "+
		"Ready requires the evidence named on the gate. Keep it blocked with a reason if evidence is missing.", f.Ref, f.How)
}

// filingExitLines tells the operator, at a not-ready park, where each of
// the run's unsettled filings went and whether anything will bring the
// run back. Silent when the run has none.
func filingExitLines(root string, md *run.Metadata, stage string) string {
	sc, ok := newBoardScan(root)
	if !ok {
		return ""
	}
	blocked, names := stageGateSection(root, md, stage)
	if !blocked {
		names = nil
	}
	var open []filing
	for _, f := range runFilings(sc, md, names) {
		if !f.Settled {
			open = append(open, f)
		}
	}
	if len(open) == 0 {
		return ""
	}
	var b strings.Builder
	named := false
	for _, f := range open {
		next := "nothing pending"
		if w, err := lookupWorkflow(f.Owner.Workflow); err == nil {
			if ns, _, err := w.NextWithIndex(root, f.Owner, sc.idx); err == nil && ns != "" {
				next = "at " + ns
			}
		}
		fmt.Fprintf(&b, "filed: %s (%s run, %s, %s)\n", f.Ref, f.Owner.Workflow, f.Owner.Status, next)
		// --before needs this run to be an entry.
		work, self := f.Ref, md.Project+"/"+md.ID
		switch {
		case sc.docketed[work]:
		case sc.docketed[self]:
			fmt.Fprintf(&b, "  docket it ahead of this run: moe docket add %s --before %s\n", work, self)
		default:
			fmt.Fprintf(&b, "  docket it, then this run: moe docket add %s && moe docket add %s\n", work, self)
		}
		if blocked && f.namedBy(names) {
			named = true
			if sc.docketed[self] {
				b.WriteString("  this run resumes when it settles\n")
			} else {
				b.WriteString("  this run resumes when it settles, once this run is on the docket\n")
			}
		}
	}
	if blocked && !named {
		b.WriteString("the gate names none of these, so nothing will resume this run on its own\n")
	}
	return b.String()
}
