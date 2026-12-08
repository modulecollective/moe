package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/knowledge"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/twin"
)

// projectdoc_gate.go holds the close-time hygiene gate over the doc
// trees a stage may write: `projects/<p>/knowledge/` and
// `projects/<p>/digital-twin/`, the bureaucracy's `lore/`, the new run
// canvases a turn files under `projects/*/runs/`, and the run's own
// `strays/`, where collectStrays keeps what a turn wrote outside its
// write set.
//
// Both trees used to be a workflow's deliverable, and each had its
// structural check welded to that workflow's own session — kb's lint
// pre-scan, reflect's post-flight seal gate. Both are now ordinary sdlc
// write targets (see projectCommitDirs), so the check moved to where
// the writing happens: a turn that commits an edit and leaves the tree
// structurally broken doesn't get to close clean. The agent that broke
// the index or invented a cross-reference fixes it with its own context
// still loaded, instead of a survey block noticing weeks later and an
// eventual fix run paying for it twice.
//
// One gate, one scanner per tree — not a gate per tree. The dispositions, the fix
// turn, and the re-scan are the expensive parts and they are identical;
// only the scan differs.
//
// Trigger precision is the cost story: the gate reads the turn's own
// commit, so a turn that touched neither tree pays nothing, and a turn
// that touched only one scans only that one. The headless rescan after
// the fix turn adds whatever trees the fix turn's own commit touched, so
// a repair that breaks a tree the first turn left alone is not missed.
// strays/ is the exception: it triggers on the run's tree, so a run that
// parked with strays is reported again on its next turn, whichever stage
// that is.
//
// A filed canvas the turn could not open and a misshapen lore entry are
// committed regardless, so nothing the agent wrote is lost; the finding
// is what sends the agent back to fix it.

// docScanTarget is what a scanner checks a tree on behalf of: the run
// whose turns are being checked, and the run directories without a
// run.json those turns wrote to (unopenedRunDirs), the filings scan's
// scope.
type docScanTarget struct {
	project, run string
	scope        []runDirKey
}

// projectDocScanner is one watched tree plus the scan that checks it.
// scan returns the finding count and the block to print; zero means
// clean and the block is never rendered.
type projectDocScanner struct {
	// name keys the scanner in the touched list a turn records.
	name string
	// rel is the watched tree as the gate's header names it, relative to
	// the bureaucracy root.
	rel func(t docScanTarget) string
	// touches reports whether the given committed paths changed the
	// tree: one turn's commit read in its session worktree, or what
	// landed in the bureaucracy root while the fix turn ran
	// (fixTurnWrites). root is the tree the paths were read from.
	touches func(root string, t docScanTarget, paths []string) bool
	// fixHint is the one-line orientation appended to the fix turn's
	// kickoff — what shape the tree is supposed to have.
	fixHint string
	// scan checks the tree.
	scan func(root string, t docScanTarget) (count int, rendered string, err error)
}

// projectDocScanners is the watch list, in the order findings render.
// The two project trees are the ones projectCommitDirs lets sdlc write;
// lore/ and the new run canvases are the filings commitFilings carries;
// strays/ is what collectStrays keeps.
var projectDocScanners = []projectDocScanner{
	{
		name:    knowledgeSubdir,
		rel:     func(t docScanTarget) string { return projectDocRel(t.project, knowledgeSubdir) },
		touches: touchesUnder(func(t docScanTarget) string { return projectDocRel(t.project, knowledgeSubdir) }),
		fixHint: "Every flat topics/ file appears in index.md.",
		scan: func(root string, t docScanTarget) (int, string, error) {
			f, err := knowledge.Scan(filepath.Join(root, projectDocRel(t.project, knowledgeSubdir)))
			if err != nil {
				return 0, "", err
			}
			return f.Count(), knowledge.Render(f), nil
		},
	},
	{
		name:    twin.DirRel,
		rel:     func(t docScanTarget) string { return projectDocRel(t.project, twin.DirRel) },
		touches: touchesUnder(func(t docScanTarget) string { return projectDocRel(t.project, twin.DirRel) }),
		fixHint: "The five twin docs are vision, architecture, patterns, operations and glossary. Cross-references name existing headings.",
		scan: func(root string, t docScanTarget) (int, string, error) {
			f, err := twin.Scan(filepath.Join(root, projectDocRel(t.project, twin.DirRel)))
			if err != nil {
				return 0, "", err
			}
			return f.Count(), twin.Render(f), nil
		},
	},
	{
		name:    lore.DirRel,
		rel:     func(docScanTarget) string { return lore.DirRel },
		touches: touchesUnder(func(docScanTarget) string { return lore.DirRel }),
		fixHint: "Each lore/<slug>.md opens with `---` frontmatter carrying nonempty title: and applies-when:, then a nonempty body.",
		scan: func(root string, _ docScanTarget) (int, string, error) {
			f, err := lore.Scan(lore.Dir(root))
			if err != nil {
				return 0, "", err
			}
			return len(f), lore.Render(f), nil
		},
	},
	{
		name: filingsScanner,
		rel:  func(docScanTarget) string { return "projects/*/runs/*" },
		// Touched when the commit changed a run directory that has no
		// run.json: a canvas the turn left unopened, one it moved, or
		// one it wrote at the wrong path. The same directories are the
		// scan's scope, so trigger and scope cannot disagree.
		touches: func(root string, _ docScanTarget, paths []string) bool {
			return len(unopenedRunDirs(root, paths)) > 0
		},
		fixHint: "A new run opens from projects/<project>/runs/<slug>/documents/design/content.md when the project is registered, the slug is lowercase letters, digits and dashes and no run has used it, and the canvas is not empty. A run directory holding anything else is reported until the canvas is at that path or the directory is deleted. Move or fill the canvas, or delete it to withdraw the filing.",
		scan: func(root string, t docScanTarget) (int, string, error) {
			f, err := scanUnopenedFilings(root, t.scope)
			if err != nil {
				return 0, "", err
			}
			return len(f), renderUnopenedFilings(f), nil
		},
	},
	{
		name: straysScanner,
		rel:  func(t docScanTarget) string { return straysRel(t.project, t.run) },
		// Touched when this run's strays/ holds a file, whatever the
		// commit changed: a run that parked with strays is reported again
		// on its next turn.
		touches: func(root string, t docScanTarget, _ []string) bool {
			return holdsStrays(root, t.project, t.run)
		},
		fixHint: "Each file under strays/ was written outside what this stage may write and moved there; its path under strays/ is where it was written. A follow-up belongs at projects/<project>/runs/<slug>/documents/design/content.md. Anything else moves to a path this stage may write or is deleted. The finding repeats until strays/ is empty.",
		scan: func(root string, t docScanTarget) (int, string, error) {
			f, err := scanStrays(root, t.project, t.run)
			if err != nil {
				return 0, "", err
			}
			return len(f), renderStrays(straysRel(t.project, t.run), f), nil
		},
	},
}

// filingsScanner names the unopened-filing scanner in a touched list.
const filingsScanner = "filings"

// straysScanner names the strays/ scanner in a touched list.
const straysScanner = "strays"

// errStrayFound stops holdsStrays' walk at the first file.
var errStrayFound = errors.New("stray found")

// holdsStrays reports whether the run's strays/ under root holds a file.
// An unreadable directory reads as empty, as the touch probe's git
// errors do.
func holdsStrays(root, projectID, runID string) bool {
	err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(straysRel(projectID, runID))), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return errStrayFound
		}
		return nil
	})
	return errors.Is(err, errStrayFound)
}

// scanStrays returns every file under the run's strays/, relative to it
// and in path order: each is the path a turn wrote at outside its write
// set.
func scanStrays(root, projectID, runID string) ([]string, error) {
	dir := filepath.Join(root, filepath.FromSlash(straysRel(projectID, runID)))
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return out, err
}

// renderStrays formats the strays/ findings for the gate's report. dir
// is strays/ relative to the bureaucracy root.
func renderStrays(dir string, written []string) string {
	if len(written) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Writes outside this stage's write set\n\n")
	for _, p := range written {
		fmt.Fprintf(&b, "- %s/%s — written at %s, outside what this stage may write\n", dir, p, p)
	}
	return b.String()
}

// touchesUnder is the touches check for a tree at one path: any
// committed path under it.
func touchesUnder(rel func(t docScanTarget) string) func(string, docScanTarget, []string) bool {
	return func(_ string, t docScanTarget, paths []string) bool {
		prefix := rel(t) + "/"
		for _, p := range paths {
			if strings.HasPrefix(filepath.ToSlash(p), prefix) {
				return true
			}
		}
		return false
	}
}

// knowledgeSubdir is the knowledge tree's directory name under
// projects/<p>/. Named rather than inlined because the prompt and the
// gate both reach for it.
const knowledgeSubdir = "knowledge"

// dispatchProjectDocFixTurn re-enters runStageSession for the gate's one
// bounded fix turn. Assigned in init() rather than referenced directly:
// runStageSession is a var, and a function it calls referencing it back
// is an initialization cycle. Same shape (and same reason) as
// openKickbackSession in stage_next.go.
var dispatchProjectDocFixTurn func(projectID, runID, docID string, opts stageSessionOpts, stdout, stderr io.Writer) int

func init() {
	dispatchProjectDocFixTurn = func(projectID, runID, docID string, opts stageSessionOpts, stdout, stderr io.Writer) int {
		return runStageSession(projectID, runID, docID, opts, stdout, stderr)
	}
}

// projectDocRel is the bureaucracy-relative, slash-separated path to one
// of a project's watched doc trees — the shape git pathspecs want.
func projectDocRel(projectID, subdir string) string {
	return filepath.ToSlash(filepath.Join(project.Dir(projectID), subdir))
}

// commitTouchedProjectDocs returns the watched trees the commit at HEAD
// in dir changed something under, strays when runID's strays/ holds a
// file, and the run directories without a run.json the commit changed
// (unopenedRunDirs), the filings scan's scope.
// Called from inside the session worktree right after commitTurn, where
// HEAD *is* this turn's commit.
//
// An error reads as "didn't touch it": the gate is a hygiene check, and
// failing a turn because a git probe hiccuped would be worse than
// missing one scan.
func commitTouchedProjectDocs(dir, projectID, runID string) (touched []string, scope []runDirKey) {
	out, err := git.Output(dir, "show", "--name-only", "--format=", "HEAD")
	if err != nil {
		return nil, nil
	}
	paths := splitPaths(out)
	t := docScanTarget{project: projectID, run: runID}
	for _, s := range projectDocScanners {
		if s.touches(dir, t, paths) {
			touched = append(touched, s.name)
		}
	}
	return touched, unopenedRunDirs(dir, paths)
}

// splitPaths reads git's one-path-per-line output.
func splitPaths(out string) []string {
	var paths []string
	for p := range strings.SplitSeq(out, "\n") {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// fixTurnWrites widens the rescan by what landed in root since before,
// the root's HEAD when the fix turn was dispatched: every scanner whose
// touches fires on those paths joins the first turn's touched list, and
// the run directories without a run.json among them join the filings
// scope. The fix turn is a nested session that returns only an exit
// code and skips the gate itself, so its commit is read from the root;
// without this, a fix turn sent to repair one tree could break another
// — or move a canvas to a second wrong directory — and pass the rescan.
// Commits other sessions land in the window can widen it too, and what
// they add is a real finding in a tree the next turn to touch it would
// be held to anyway. An empty before or a git error reads as no paths,
// as the touch probe does; scanners whose touches ignores the paths
// (strays/) still fire. Neither of the caller's slices is mutated.
func fixTurnWrites(root, before string, t docScanTarget, touched []string) ([]string, []runDirKey) {
	var paths []string
	if before != "" {
		if out, err := git.Output(root, "diff", "--name-only", "--no-renames", before, "HEAD"); err == nil {
			paths = splitPaths(out)
		}
	}
	widened := slices.Clone(touched)
	for _, s := range projectDocScanners {
		if !slices.Contains(widened, s.name) && s.touches(root, t, paths) {
			widened = append(widened, s.name)
		}
	}
	scope := slices.Clone(t.scope)
	for _, k := range unopenedRunDirs(root, paths) {
		if !slices.Contains(scope, k) {
			scope = append(scope, k)
		}
	}
	return widened, scope
}

// projectDocFindings scans each named tree and returns the total
// finding count plus the rendered blocks, joined in watch-list order.
func projectDocFindings(root string, t docScanTarget, names []string) (int, string, error) {
	var total int
	var blocks []string
	for _, s := range projectDocScanners {
		if !slices.Contains(names, s.name) {
			continue
		}
		count, rendered, err := s.scan(root, t)
		if err != nil {
			return 0, "", fmt.Errorf("%s scan: %w", s.name, err)
		}
		total += count
		if count > 0 {
			blocks = append(blocks, rendered)
		}
	}
	return total, strings.Join(blocks, "\n"), nil
}

// enforceProjectDocHygiene scans the doc trees this turn's commit
// touched and decides how the turn ends.
//
// Clean: 0, nothing printed. Findings: they print verbatim, and then
// the two dispositions split on whether anyone is watching.
//
//   - Interactive — refuse (exit 1). The commit stays (the agent's doc
//     edits are real work, and unlike reflect's old seal gate they don't
//     get thrown away), but the cascade prompt never fires. The operator
//     reads the findings and re-runs the stage; the session resumes with
//     the agent's context intact, one message from the fix.
//   - Headless — one bounded fix turn, then park. Same session, same
//     stage, re-dispatched with the findings as the prompt, then a
//     re-scan of the trees this turn touched plus the ones the fix
//     turn's commit touched (fixTurnWrites). `retries >= 1` in shape and
//     in spirit: a real finding no longer dies silently in a chain, and
//     if the fix doesn't stick — or breaks another tree — the run parks
//     exactly as it would have.
//
// Operator hand-edits never reach here — the gate polices agent
// writers, and the trees are the operator's.
func enforceProjectDocHygiene(root string, md *run.Metadata, touched []string, scope []runDirKey, docID string, opts stageSessionOpts, stdout, stderr io.Writer) int {
	t := docScanTarget{project: md.Project, run: md.ID, scope: scope}
	count, rendered, err := projectDocFindings(root, t, touched)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", docID, err)
		return 1
	}
	if count == 0 {
		return 0
	}

	moePrintf(stderr, "%s: this turn edited %s and left %d structural finding(s).\n",
		docID, touchedRels(t, touched), count)
	moePrintln(stderr, rendered)

	if !opts.Headless {
		moePrintln(stderr, "The edits are committed. Re-run this stage and have the agent "+
			"clear the findings above — the session resumes with its context.")
		return 1
	}

	moePrintf(stdout, "%s: project-doc hygiene (headless fix turn)\n", docID)
	fixOpts := opts
	fixOpts.projectDocFixTurn = true
	// This turn continues the admitted stage and spends no second CI claim.
	fixOpts.AfterAdmission = nil
	fixOpts.InitialPrompt = projectDocFixKickoff(t, touched, rendered)
	// The kickoff is the findings; a builder would overwrite it with the
	// stage's ordinary framing.
	fixOpts.InitialPromptBuilder = nil
	before, _ := git.HEAD(root)
	if code := dispatchProjectDocFixTurn(md.Project, md.ID, docID, fixOpts, stdout, stderr); code != 0 {
		return code
	}
	// The rescan covers what the fix turn touched as well as what this
	// turn did: a fix turn that breaks a tree the first turn left alone
	// parks the run like a finding that survived.
	touched, t.scope = fixTurnWrites(root, before, t, touched)

	after, afterRendered, err := projectDocFindings(root, t, touched)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", docID, err)
		return 1
	}
	if after == 0 {
		return 0
	}
	moePrintf(stderr, "%s: findings survived the fix turn; parking.\n", docID)
	moePrintln(stderr, afterRendered)
	return 1
}

// reportProjectDocFindings prints the findings of the trees a turn that
// did not end cleanly touched. That turn exits non-zero before
// enforceProjectDocHygiene, so no fix turn runs; the operator re-running
// the stage reads what is committed broken. Best-effort, as the touch
// probe is.
func reportProjectDocFindings(root string, md *run.Metadata, touched []string, scope []runDirKey, docID string, stderr io.Writer) {
	if len(touched) == 0 {
		return
	}
	t := docScanTarget{project: md.Project, run: md.ID, scope: scope}
	count, rendered, err := projectDocFindings(root, t, touched)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", docID, err)
		return
	}
	if count == 0 {
		return
	}
	moePrintf(stderr, "%s: this turn did not end cleanly; it committed %s with %d structural finding(s).\n",
		docID, touchedRels(t, touched), count)
	moePrintln(stderr, rendered)
}

// touchedRels renders the watched paths this turn touched, for the
// gate's one-line "this turn edited X" header.
func touchedRels(t docScanTarget, names []string) string {
	rels := make([]string, 0, len(names))
	for _, s := range projectDocScanners {
		if slices.Contains(names, s.name) {
			rels = append(rels, s.rel(t))
		}
	}
	return strings.Join(rels, " and ")
}

// projectDocFixKickoff is the prompt the headless fix turn opens on. It
// carries the findings verbatim plus each touched tree's shape hint —
// the agent already has the stage's framing from the turn that produced
// them.
//
// The canvas line is load-bearing rather than housekeeping: session
// close refuses a turn whose canvas blob is unchanged from main, so a
// fix turn that only edits index.md would fail on the way out.
func projectDocFixKickoff(t docScanTarget, touched []string, rendered string) string {
	var b strings.Builder
	b.WriteString("Repair only the structural findings below and add one line to your canvas naming the fix. The harness rescans after this turn.\n\n")
	b.WriteString(rendered)
	b.WriteString("\n")
	for _, s := range projectDocScanners {
		if !slices.Contains(touched, s.name) {
			continue
		}
		fmt.Fprintf(&b, "%s — %s\n", s.rel(t), s.fixHint)
	}
	return b.String()
}
