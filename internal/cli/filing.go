package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// An agent defers work by writing a new run's design canvas at its
// natural path, projects/<project>/runs/<slug>/documents/design/content.md,
// in its session worktree, and records a portable fact by editing
// lore/<slug>.md in place. commitFilings is the turn's one step that turns
// those writes into journal state: it opens each new canvas as a parked
// sdlc run, with its own open commit stamped MoE-From-Run, and names the
// paths the turn commit must carry — lore/ and every run directory still
// without a run.json. Nothing the agent wrote is dropped: a canvas the
// step cannot open is committed where it sits, and so is a run directory
// the agent wrote to without a canvas at that path; the project-doc
// hygiene gate reports both (scanUnopenedFilings) so the agent fixes them.

// filingDoc is the document a filed canvas is written to: the new run's
// design.
const filingDoc = "design"

// collisionSuffix marks the directory a filed canvas is moved to when it
// was written into an existing run's directory. The dot keeps the name
// from ever being a valid run id, so the moved canvas cannot open until
// the agent gives it a slug of its own.
const collisionSuffix = ".collision"

// runDirKey names one directory under projects/<project>/runs/.
type runDirKey struct{ project, slug string }

func (k runDirKey) rel() string { return filepath.ToSlash(run.Dir(k.project, k.slug)) }

// runDirOf maps a bureaucracy-relative path under a run directory to its
// key. ok is false for any other path, and for the run directory itself.
func runDirOf(path string) (runDirKey, bool) {
	parts := strings.Split(filepath.ToSlash(path), "/")
	if len(parts) < 5 || parts[0] != "projects" || parts[2] != "runs" || parts[1] == "" || parts[3] == "" {
		return runDirKey{}, false
	}
	return runDirKey{parts[1], parts[3]}, true
}

// hasRunJSON reports whether the run directory holds a run: run.json on
// disk, or in HEAD (a deleted run.json is an edit outside the write set,
// which dropStrayEdits restores, not a run that stopped existing).
func hasRunJSON(root string, k runDirKey) bool {
	rel := k.rel() + "/run.json"
	if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
		return true
	}
	return git.Probe(root, "cat-file", "-e", "HEAD:"+rel)
}

// changedRunDirs groups the worktree's changed paths under projects/
// by run directory, in path order.
func changedRunDirs(root string) ([]runDirKey, map[runDirKey][]string, error) {
	entries, err := git.Status(root, "projects")
	if err != nil {
		return nil, nil, err
	}
	byDir := map[runDirKey][]string{}
	seen := map[string]bool{}
	for _, e := range entries {
		for _, p := range []string{e.Path, e.From} {
			k, ok := runDirOf(p)
			if !ok || seen[p] {
				continue
			}
			seen[p] = true
			byDir[k] = append(byDir[k], p)
		}
	}
	keys := make([]runDirKey, 0, len(byDir))
	for k := range byDir {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].rel() < keys[j].rel() })
	return keys, byDir, nil
}

// commitFilings runs in the session worktree after every agent turn
// that passes the canvas check, failed or timed-out ones included, and
// before commitTurn. It opens every changed run directory that holds a
// design canvas and no run.json as a parked sdlc run, moves a canvas
// written into an existing run's design document aside to
// <slug>.collision, and returns the paths commitTurn must stage: lore/
// and every changed run directory left without a run.json.
//
// The session's own run directory is the turn's ordinary write set and
// is skipped. Changes in another run's directory outside its design
// document are left to dropStrayEdits, as any edit outside the write set
// is.
func commitFilings(root string, md *run.Metadata, stderr io.Writer) ([]string, error) {
	var paths []string
	if ok, err := presentOrTracked(root, lore.DirRel); err != nil {
		return nil, err
	} else if ok {
		paths = append(paths, lore.DirRel)
	}
	keys, byDir, err := changedRunDirs(root)
	if err != nil {
		return nil, err
	}
	self := runDirKey{md.Project, md.ID}
	for _, k := range keys {
		if k == self {
			continue
		}
		if hasRunJSON(root, k) {
			dest, err := moveCollidingFiling(root, k, byDir[k])
			if err != nil {
				return nil, err
			}
			if dest != "" {
				moePrintf(stderr, "canvas written into existing run %s/%s moved to %s, unopened\n", k.project, k.slug, dest)
				if err := pruneAndReport(root, filepath.Join(filepath.FromSlash(dest), "documents", filingDoc), stderr); err != nil {
					return nil, err
				}
				paths = append(paths, dest)
			}
			continue
		}
		// A filed canvas's folder keeps what a stage folder keeps, before
		// the open commit or the turn commit stages it.
		if err := pruneAndReport(root, run.DocDir(k.project, k.slug, filingDoc), stderr); err != nil {
			return nil, err
		}
		if opened, err := openFiledRun(root, md, k); err != nil {
			moePrintf(stderr, "run %s/%s not opened: %v\n", k.project, k.slug, err)
		} else if opened {
			moePrintf(stderr, "opened run %s/%s\n", k.project, k.slug)
			continue
		}
		paths = append(paths, k.rel())
	}
	return paths, nil
}

// openFiledRun opens k as a parked sdlc run when it holds a design canvas
// the harness can open. opened is false, with a nil error, when there is
// no canvas or filingOpenProblem names a reason; the canvas then rides
// the turn commit unopened and the hygiene gate reports the reason.
func openFiledRun(root string, md *run.Metadata, k runDirKey) (opened bool, err error) {
	canvas := filepath.Join(root, run.ContentPath(k.project, k.slug, filingDoc))
	if _, err := os.Stat(canvas); err != nil {
		return false, nil
	}
	if filingOpenProblem(root, k.project, k.slug) != "" {
		return false, nil
	}
	_, err = run.New(root, k.project, run.Options{
		ID:       k.slug,
		Workflow: sdlcWorkflow,
		Adopt:    true,
		Trailers: trailers.Block{FromRun: md.Project + "/" + md.ID, Consent: walkConsent()},
	})
	return err == nil, err
}

// filingOpenProblem says why the canvas at k cannot open, or "" when it
// can. The opener and the hygiene scan share it, so the finding names the
// reason the opener skipped the canvas.
func filingOpenProblem(root, projectID, slug string) string {
	if base, _, ok := strings.Cut(slug, collisionSuffix); ok && base != "" {
		return fmt.Sprintf("it was written into existing run %s/%s; move it to a slug no run has used", projectID, base)
	}
	if !run.ValidID(slug) {
		return fmt.Sprintf("slug %q is not a run id (lowercase letters, digits and dashes)", slug)
	}
	if err := requireProject(root, projectID); err != nil {
		return fmt.Sprintf("project %q is not registered (no projects/%s/project.json)", projectID, projectID)
	}
	body, err := os.ReadFile(filepath.Join(root, run.ContentPath(projectID, slug, filingDoc)))
	if err != nil {
		return fmt.Sprintf("the canvas cannot be read: %v", err)
	}
	if strings.TrimSpace(string(body)) == "" {
		return "the canvas is empty"
	}
	used, err := run.SlugInHistory(root, projectID, slug)
	if err != nil {
		return fmt.Sprintf("the slug's history cannot be read: %v", err)
	}
	if used {
		return fmt.Sprintf("slug %q was already used in project %s's history; pick a slug no run has used", slug, projectID)
	}
	return ""
}

// moveCollidingFiling moves the changed files under an existing run's
// design document to a fresh <slug>.collision directory and restores the
// run's own files from HEAD, so a canvas written over another run is
// kept, unopened, and the run it landed in is unchanged. Returns the
// collision directory, or "" when no changed path is under the design
// document.
func moveCollidingFiling(root string, k runDirKey, changed []string) (string, error) {
	prefix := filepath.ToSlash(run.DocDir(k.project, k.slug, filingDoc)) + "/"
	var hit []string
	for _, p := range changed {
		if strings.HasPrefix(p, prefix) {
			hit = append(hit, p)
		}
	}
	if len(hit) == 0 {
		return "", nil
	}
	dest := runDirKey{k.project, k.slug + collisionSuffix}
	for n := 2; ; n++ {
		taken, err := presentOrTracked(root, dest.rel())
		if err != nil {
			return "", err
		}
		if !taken {
			break
		}
		dest.slug = fmt.Sprintf("%s%s-%d", k.slug, collisionSuffix, n)
	}
	destDoc := filepath.Join(root, run.DocDir(dest.project, dest.slug, filingDoc))
	for _, p := range hit {
		abs := filepath.Join(root, p)
		tracked := git.Probe(root, "cat-file", "-e", "HEAD:"+p)
		body, err := os.ReadFile(abs)
		switch {
		case err == nil:
			target := filepath.Join(destDoc, filepath.FromSlash(strings.TrimPrefix(p, prefix)))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(target, body, 0o644); err != nil {
				return "", err
			}
			if !tracked {
				if err := os.Remove(abs); err != nil {
					return "", err
				}
			}
		case !errors.Is(err, fs.ErrNotExist):
			return "", err
		}
		if tracked {
			if err := git.Run(root, "checkout", "HEAD", "--", p); err != nil {
				return "", err
			}
		}
	}
	// A document directory the agent created holds nothing now.
	_ = os.Remove(filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(prefix, "/"))))
	return dest.rel(), nil
}

// presentOrTracked reports whether rel exists on disk or has entries in
// HEAD, the two cases where `git add -- rel` stages something rather
// than failing on an unmatched pathspec.
func presentOrTracked(root, rel string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(root, rel)); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	out, err := git.Output(root, "ls-tree", "--name-only", "HEAD", "--", rel)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

// unopenedFiling is one hygiene finding: a run directory with no
// run.json that holds a design canvas, or that a turn wrote to without
// putting one at the canvas path, and why it did not open. Path is the
// canvas for the first kind and the run directory for the second.
type unopenedFiling struct {
	Path, Problem string
}

// unopenedRunDirs returns the run directories the given committed paths
// name that hold no run.json, in path order: the directories a turn's
// commit filed into, or left something in, without opening a run. The
// filings scanner fires when it is non-empty and scans its result as the
// scope of scanUnopenedFilings.
func unopenedRunDirs(root string, paths []string) []runDirKey {
	seen := map[runDirKey]bool{}
	var out []runDirKey
	for _, p := range paths {
		k, ok := runDirOf(p)
		if !ok || seen[k] {
			continue
		}
		seen[k] = true
		if !hasRunJSON(root, k) {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel() < out[j].rel() })
	return out
}

// misplacedListed caps how many of a misplaced directory's files a
// finding names.
const misplacedListed = 3

// scanUnopenedFilings walks every run directory in the bureaucracy with
// no run.json and reports two kinds of finding. Every one holding a
// design canvas is reported, with the reason filingOpenProblem gives.
// One in scope that holds files but no design canvas is reported with
// the files it holds, so a canvas written at the wrong path is not
// committed silently. Scope is the run directories the turns being
// checked wrote to: elsewhere, a directory without a canvas is a
// leftover of a removed workflow, not a finding.
func scanUnopenedFilings(root string, scope []runDirKey) ([]unopenedFiling, error) {
	projects, err := os.ReadDir(filepath.Join(root, "projects"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []unopenedFiling
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		runs, err := os.ReadDir(filepath.Join(root, "projects", p.Name(), "runs"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			if !r.IsDir() {
				continue
			}
			k := runDirKey{p.Name(), r.Name()}
			if _, err := os.Stat(filepath.Join(root, k.rel(), "run.json")); err == nil {
				continue
			}
			canvas := filepath.ToSlash(run.ContentPath(k.project, k.slug, filingDoc))
			if _, err := os.Stat(filepath.Join(root, canvas)); err != nil {
				if !slices.Contains(scope, k) {
					continue
				}
				files, total, err := runDirFiles(root, k)
				if err != nil {
					return nil, err
				}
				if total == 0 {
					continue
				}
				out = append(out, unopenedFiling{Path: k.rel(), Problem: misplacedProblem(k, files, total)})
				continue
			}
			problem := filingOpenProblem(root, k.project, k.slug)
			if problem == "" {
				problem = "it could not be opened when its turn ended; edit the canvas to retry"
			}
			out = append(out, unopenedFiling{Path: canvas, Problem: problem})
		}
	}
	return out, nil
}

// runDirFiles returns the first misplacedListed files under k, relative
// to it and in path order, and how many files it holds in all.
func runDirFiles(root string, k runDirKey) ([]string, int, error) {
	dir := filepath.Join(root, k.rel())
	var first []string
	total := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		total++
		if len(first) < misplacedListed {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			first = append(first, filepath.ToSlash(rel))
		}
		return nil
	})
	return first, total, err
}

// misplacedProblem is the finding for a run directory that holds files
// but no design canvas.
func misplacedProblem(k runDirKey, files []string, total int) string {
	want := strings.TrimPrefix(filepath.ToSlash(run.ContentPath(k.project, k.slug, filingDoc)), k.rel()+"/")
	held := strings.Join(files, ", ")
	if more := total - len(files); more > 0 {
		held = fmt.Sprintf("%s and %d more", held, more)
	}
	return fmt.Sprintf("no canvas at %s (holds %s); move the canvas there or delete the directory", want, held)
}

// renderUnopenedFilings formats the findings for the gate's report.
func renderUnopenedFilings(found []unopenedFiling) string {
	if len(found) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Unopened run canvases\n\n")
	for _, f := range found {
		fmt.Fprintf(&b, "- %s — %s\n", f.Path, f.Problem)
	}
	return b.String()
}
