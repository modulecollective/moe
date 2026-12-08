package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/stylesheet"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/twin"
)

// commitSessionStart commits session metadata before launch, so the agent turn
// doesn't leave the bureaucracy tree dirty for hours. Only run.json is
// staged — any unrelated edits the operator had in the tree stay put.
//
// ErrNothingToCommit is tolerated silently: the caller only reaches this
// path when mutated=true, so run.json is expected to differ from HEAD,
// but if some concurrent action already committed the identical state
// there's no work to do and no reason to fail the turn.
func commitSessionStart(root string, md *run.Metadata, docID, sessionID string) error {
	runJSON := filepath.Join(run.Dir(md.Project, md.ID), "run.json")
	msg := fmt.Sprintf("Start %s for %s/%s\n\n", docID, md.Project, md.ID) +
		trailers.Block{
			Run:      md.ID,
			Project:  md.Project,
			Workflow: md.Workflow,
			Document: docID,
			Session:  sessionID,
			Consent:  walkConsent(),
		}.String()
	err := run.StageAndCommit(root, msg, runJSON)
	if errors.Is(err, run.ErrNothingToCommit) {
		return nil
	}
	return err
}

// commitAdvance preserves the ride consent while sharing the guarded writer.
func commitAdvance(root string, md *run.Metadata, docID string) error {
	return runopen.MarkAdvanced(root, md.Project, md.ID, docID, runopen.AdvanceOptions{
		Consent: walkConsent(),
		Owner:   heldRun(root, md.Project, md.ID),
		Validate: func(fresh *run.Metadata) (string, error) {
			wf, err := lookupWorkflow(fresh.Workflow)
			if err != nil {
				return "", err
			}
			if fresh.Workflow != md.Workflow || wf.Successor(docID) == "" {
				return "", fmt.Errorf("%w: invalid prior stage %s", runopen.ErrNotAdvanceable, docID)
			}
			problems, err := wf.StageGateProblems(root, fresh, docID)
			if err != nil {
				return "", err
			}
			if len(problems) > 0 {
				return "", fmt.Errorf("%w: stage %s gate not satisfied (%s)", runopen.ErrNotAdvanceable, docID, strings.Join(problems, "; "))
			}
			return docID, nil
		},
	})
}

// canvasRefusalError identifies the two refusals whose failure evidence is
// archived independently of the ordinary stage commit.
type canvasRefusalError struct {
	Path   string
	Reason string
	Detail string
}

func (e *canvasRefusalError) Error() string {
	switch e.Reason {
	case "missing":
		return fmt.Sprintf("commit: canvas %s does not exist — agent did not write to its canvas this turn", e.Path)
	case "unchanged":
		return fmt.Sprintf("commit: canvases under %s are unchanged since dispatch — agent did not write to them this turn", e.Path)
	case "invalid":
		return fmt.Sprintf("commit: canvases under %s cannot be read: %s", e.Path, e.Detail)
	}
	return fmt.Sprintf("commit: canvas %s is empty", e.Path)
}

// checkTurnCanvas refuses a file-form turn whose canvas is missing or
// empty. Cheap os.Stat checks, so a missing-canvas turn fails before any
// git invocation and leaves the index untouched. The per-agent thread
// file is mirrored every turn, so without this guard the staging set is
// non-empty and the turn would commit a transcript-only snapshot — the
// failure mode the missing-canvas-doc run was opened against.
//
// A directory-form stage has no content.md; its caller has already
// compared the content files against the pre-dispatch baseline
// (checkCanvasOutput), which is the stronger form of this check.
func checkTurnCanvas(root string, md *run.Metadata, docID string) error {
	if stageCanvasFiles(md.Workflow, docID) != nil {
		return nil
	}
	canvas := filepath.Join(root, run.ContentPath(md.Project, md.ID, docID))
	switch info, err := os.Stat(canvas); {
	case errors.Is(err, fs.ErrNotExist):
		return &canvasRefusalError{Path: canvas, Reason: "missing"}
	case err != nil:
		return fmt.Errorf("commit: stat canvas %s: %w", canvas, err)
	case info.Size() == 0:
		return &canvasRefusalError{Path: canvas, Reason: "empty"}
	}
	return nil
}

// commitTurn stages the document dir and run.json, then commits with
// a trailer block keyed to the document/session. See docs/concepts.md
// §"Runs, Stages, And Canvases" for the trailer convention.
//
// extraPaths lists additional path specs (relative to root) to stage
// alongside the document dir — the stageCommitPaths an sdlc stage
// may write — so the operator always sees the agent's edits
// there and the canvas snapshot moving together in git history.
//
// timedOut is the headless cap that killed this turn, or zero when the
// turn ended any other way. Non-zero adds MoE-Timed-Out to the block —
// the turn's own commit is where a kill becomes durable, since the
// transcript it interrupted gets overwritten by the next drive. Zero
// leaves the message byte-identical to what every ordinary turn writes.
func commitTurn(root string, md *run.Metadata, docID, backend string, timedOut time.Duration, extraPaths ...string) error {
	if err := checkTurnCanvas(root, md, docID); err != nil {
		return err
	}

	md.LastTurn = &run.Turn{Stage: docID, Agent: backend}
	if err := run.Save(root, md); err != nil {
		return err
	}

	block := trailers.Block{
		Run:      md.ID,
		Project:  md.Project,
		Workflow: md.Workflow,
		Document: docID,
		Kind:     trailers.KindTurn,
		Session:  md.Documents[docID].Sessions[backend],
		Consent:  walkConsent(),
	}
	if timedOut > 0 {
		block.TimedOut = timedOut.String()
	}
	msg := run.WorkTurnSubject(md.Project, md.ID, docID) + "\n\n" + block.String()
	return run.StageAndCommit(root, msg, turnPaths(root, md, docID, extraPaths)...)
}

// turnPaths is every path spec commitTurn stages: the document dir,
// run.json, extraPaths, and the run's feedback files. feedback/replies.md
// is the run's reply file for operator comments; it is listed only when
// present, so a turn that touched neither it nor the doc still trips
// ErrNothingToCommit cleanly.
func turnPaths(root string, md *run.Metadata, docID string, extraPaths []string) []string {
	out := []string{run.DocDir(md.Project, md.ID, docID), filepath.Join(run.Dir(md.Project, md.ID), "run.json")}
	out = append(out, extraPaths...)
	return append(out, stageableFeedback(root, md)...)
}

// straysDir is the directory under a run that keeps what its turns wrote
// outside their write set.
const straysDir = "strays"

// straysRel is the run's strays/ directory, relative to the bureaucracy
// root and slash-separated.
func straysRel(projectID, runID string) string {
	return filepath.ToSlash(filepath.Join(run.Dir(projectID, runID), straysDir))
}

// collectStrays keeps every regular file the turn left written outside
// staged, the paths its commit is about to stage, under the run's
// strays/ at the path it was written at. An untracked file is moved
// there; a modified tracked file is copied, and dropStrayEdits reverts
// the original once the turn has committed. A deleted file keeps
// nothing, and dropStrayEdits restores it. An empty file keeps nothing
// either and stays where it is: it has no text to lose, and the Claude
// sandbox's masks are empty files to this process. The sandbox
// bind-mounts /dev/null over files such as .mcp.json, .bashrc and
// .gitconfig at the root of each tree the session may write; the agent
// sees a device node, but the mount target it leaves on disk is a
// 0-byte regular file, and the set of names changes between Claude
// Code versions.
// Entries that are not regular files (a nested repository, a submodule,
// a symlink) and paths with a .claude or .codex component are the agent
// tools' own and are left alone. Anything the agent staged in the index
// outside staged is unstaged, since the turn commit takes the whole
// index.
//
// Returns strays/ as a path to stage when it is present or tracked, so a
// later turn's deletions from it ride the commit too. The project-doc
// hygiene gate reports every file under it until it is empty.
func collectStrays(root string, md *run.Metadata, staged []string) ([]string, error) {
	dest := straysRel(md.Project, md.ID)
	covered := append(slices.Clone(staged), dest)
	entries, err := git.Status(root)
	if err != nil {
		return nil, fmt.Errorf("collect strays: %w", err)
	}
	var unstage []string
	for _, e := range entries {
		if underAny(e.Path, covered) || toolPath(e.Path) {
			continue
		}
		if e.XY[0] != ' ' && e.XY[0] != '?' {
			unstage = append(unstage, e.Path)
			if e.From != "" {
				unstage = append(unstage, e.From)
			}
		}
		abs := filepath.Join(root, filepath.FromSlash(e.Path))
		info, err := os.Lstat(abs)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("collect strays: %w", err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		body, err := os.ReadFile(abs)
		if err != nil {
			return nil, fmt.Errorf("collect strays: %w", err)
		}
		target := filepath.Join(root, filepath.FromSlash(dest), filepath.FromSlash(e.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, fmt.Errorf("collect strays: %w", err)
		}
		if err := os.WriteFile(target, body, info.Mode().Perm()); err != nil {
			return nil, fmt.Errorf("collect strays: %w", err)
		}
		if e.Untracked() || !git.Probe(root, "cat-file", "-e", "HEAD:"+e.Path) {
			if err := os.Remove(abs); err != nil {
				return nil, fmt.Errorf("collect strays: %w", err)
			}
			removeEmptyParents(root, filepath.Dir(abs))
		}
	}
	if len(unstage) > 0 {
		if err := git.Run(root, append([]string{"reset", "-q", "--"}, unstage...)...); err != nil {
			return nil, fmt.Errorf("collect strays: %w", err)
		}
	}
	if ok, err := presentOrTracked(root, dest); err != nil || !ok {
		return nil, err
	}
	return []string{dest}, nil
}

// underAny reports whether the slash-separated path p is one of specs or
// lies under one of them.
func underAny(p string, specs []string) bool {
	for _, s := range specs {
		s = strings.TrimSuffix(filepath.ToSlash(filepath.Clean(s)), "/")
		if p == s || strings.HasPrefix(p, s+"/") {
			return true
		}
	}
	return false
}

// toolPath reports whether p has a .claude or .codex component: the
// agent backends' own files, which the sandbox plants in the worktree.
func toolPath(p string) bool {
	for part := range strings.SplitSeq(p, "/") {
		if part == ".claude" || part == ".codex" {
			return true
		}
	}
	return false
}

// removeEmptyParents removes dir and each parent up to root while they
// are empty, so a moved stray leaves no hollow directory behind for a
// tree walker to find. Best-effort: a non-empty directory stops it.
func removeEmptyParents(root, dir string) {
	root = filepath.Clean(root)
	for dir != root && strings.HasPrefix(dir, root+string(filepath.Separator)) {
		if os.Remove(dir) != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// dropStrayEdits resets the session worktree to HEAD when a tracked
// file is still modified after the turn's commit, and names each path
// it dropped. Such an edit is outside the turn's write set by
// definition: left in place it refuses the close's rebase and wedges
// the turn. collectStrays has already kept the edited text under the
// run's strays/, committed with the turn, and moved every untracked
// file there. Submodule state is left alone: the rebase's clean-tree
// check ignores submodules, and the superproject's reset cannot clear a
// dirty or moved submodule, so naming one would report a drop that
// never happened.
func dropStrayEdits(workRoot string, stderr io.Writer) error {
	out, err := git.Output(workRoot, "diff", "--name-only", "-z", "--ignore-submodules=all", "HEAD")
	if err != nil {
		return fmt.Errorf("drop stray edits: %w", err)
	}
	var stray []string
	for p := range strings.SplitSeq(out, "\x00") {
		if p != "" {
			stray = append(stray, p)
		}
	}
	if len(stray) == 0 {
		return nil
	}
	if err := git.Run(workRoot, "reset", "-q", "--hard", "HEAD"); err != nil {
		return fmt.Errorf("drop stray edits: %w", err)
	}
	for _, p := range stray {
		moePrintf(stderr, "dropped edit outside this turn's write set: %s\n", p)
	}
	return nil
}

// projectCommitDirs names the directories under projects/<p>/ whose
// edits ride a workflow's per-turn stage commit alongside the canvas.
//
// sdlc gets all four. A stage that authors a hook, a chore, a
// knowledge topic, or a twin edit as a side deliverable of its main
// change would otherwise leave the file untracked, and it dies with the
// pruned session worktree while the canvas claims it landed. Each of
// the four once had its own workflow; the whitelist dissolved the
// reason for them, and now sdlc is the only route.
//
// Deliberately not a sweep of projects/<p>/: src/ is the submodule
// pointer. Extending this whitelist is a one-line change if a future
// artifact class needs it.
//
// The project-doc hygiene gate uses this narrower list.
func projectCommitDirs(workflow string) []string {
	if workflow == sdlcWorkflow {
		return []string{"hooks", "chores", "knowledge", twin.DirRel}
	}
	return nil
}

// stageCommitPaths is the single write-and-commit allowlist for paths
// outside the run's documents. sdlc runs may also propose a model
// stylesheet: a run-scoped full replacement for the root file, which
// push applies when the run ships (applyProposedStylesheet). Stages never
// write the root file itself — a switch that went live at turn close
// would steer every run on the box before this one's code had shipped.
func stageCommitPaths(md *run.Metadata) []string {
	var out []string
	for _, name := range projectCommitDirs(md.Workflow) {
		out = append(out, filepath.Join(project.Dir(md.Project), name))
	}
	if md.Workflow == sdlcWorkflow {
		out = append(out, proposedStylesheetPath(md))
	}
	return out
}

// proposedStylesheetPath is the run's proposed replacement for the root
// model stylesheet, relative to the bureaucracy root.
func proposedStylesheetPath(md *run.Metadata) string {
	return filepath.Join(run.Dir(md.Project, md.ID), stylesheet.FileName)
}

// stageCommitPathsPresent is the ExtraStagePaths callback for sdlc
// sessions. An absent project tree is skipped. The proposed stylesheet
// is included when present or tracked, so git add stages a withdrawn
// proposal's deletion without failing on a never-existing file.
func stageCommitPathsPresent(workRoot string, md *run.Metadata) ([]string, error) {
	var out []string
	for _, rel := range stageCommitPaths(md) {
		if _, err := os.Stat(filepath.Join(workRoot, rel)); err == nil {
			out = append(out, rel)
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("stat stage path %s: %w", rel, err)
		}
		if rel == proposedStylesheetPath(md) {
			tracked, err := git.Output(workRoot, "ls-files", "--", rel)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(tracked) == rel {
				out = append(out, rel)
			}
		}
	}
	return out, nil
}

// stageableFeedback returns every feedback/<name>.md path (relative to
// root) the run has on disk — feedback/replies.md, the agent's replies to
// operator comments, today. Returns nil when the dir is absent or empty,
// so a run with no feedback never touches the index.
func stageableFeedback(root string, md *run.Metadata) []string {
	dir := filepath.Join(root, run.FeedbackDir(md.Project, md.ID))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		out = append(out, filepath.Join(run.FeedbackDir(md.Project, md.ID), name))
	}
	return out
}
