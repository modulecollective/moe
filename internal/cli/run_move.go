package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/session"
)

// `moe run move` re-homes a run nobody has started under another
// project, keeping its slug, input and history. Once the run's first
// stage has a work turn, or a session reserves it, the run has started
// and stays where it is.

type runMoveRequest struct {
	Project     string `json:"project"`
	Run         string `json:"run"`
	Destination string `json:"destination"`
}

var runMoveOperation = sharedMutation("", "Move the exact run nobody has started to the named registered project, retaining its slug, inputs and history.",
	properties{"project": textProperty, "run": textProperty, "destination": textProperty}, []string{"project", "run", "destination"},
	func(q runMoveRequest) (string, error) {
		if !project.ValidID(q.Destination) {
			return "", errors.New("exact destination project required")
		}
		return qualifiedTarget(q.Project, q.Run)
	}, func(_ context.Context, root string, q runMoveRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		return moveRun(root, q, origin, recovering)
	})

// runRunMove re-homes <project>/<slug> under <to-project>/<slug>.
func runRunMove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run move", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintf(stderr, "usage: moe run move <project>/<slug> <to-project>\n")
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return 2
	}
	fromProject, slug, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "run move: %v\n", err)
		return 2
	}
	toProject := fs.Arg(1)
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	if _, err := moveRun(root, runMoveRequest{fromProject, slug, toProject}, nil, false); err != nil {
		moePrintf(stderr, "run move: %v\n", err)
		return 1
	}
	moePrintf(stdout, "moved run %s/%s to %s/%s\n", fromProject, slug, toProject, slug)
	return 0
}

func moveRun(root string, q runMoveRequest, origin *actionorigin.Origin, recovering bool) (_ conversation.ActionResult, err error) {
	if q.Project == q.Destination {
		return conversation.ActionResult{}, refusal.Mark(fmt.Errorf("source and destination project are the same (%s)", q.Project))
	}
	src, dst := q.Project+"/"+q.Run, q.Destination+"/"+q.Run
	bound, err := origin.Bind(struct {
		Kind   string
		Target runMoveRequest
	}{"run-move", q})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if origin != nil {
		bound.ConversationTarget = "run-move/" + q.Project + "/" + q.Destination + "/" + q.Run
	}
	bound.Project, bound.Run, bound.MovedFrom = q.Destination, q.Run, src
	moved := conversation.ActionResult{State: "moved", Reference: dst}
	fromRel, destRel := run.Dir(q.Project, q.Run), run.Dir(q.Destination, q.Run)
	if !recovering {
		owner, acquireErr := runowner.Acquire(root, q.Project, q.Run)
		if acquireErr != nil {
			return conversation.ActionResult{}, acquireErr
		}
		defer owner.ReleaseInto(&err)
	}
	result := moved
	err = repolock.With(root, repolock.Options{Purpose: "run-move", Run: dst}, func() error {
		receipt, found, err := actionorigin.Find(root, bound)
		if found && (receipt.Project != q.Destination || receipt.Run != q.Run) {
			return actionorigin.ErrConflict
		}
		if err != nil {
			return err
		}
		if found {
			return nil
		}
		if recovering {
			result = interruptedJournalOperation
			return nil
		}
		for _, p := range []string{q.Project, q.Destination} {
			if err := requireProject(root, p); err != nil {
				return err
			}
		}
		if err := requireCleanTree(root); err != nil {
			return err
		}
		md, err := run.LoadCommitted(root, q.Project, q.Run)
		if err != nil {
			return err
		}
		if err := requireUnstarted(root, md); err != nil {
			return err
		}
		bound.Workflow = md.Workflow
		if _, err := os.Lstat(filepath.Join(root, destRel)); err == nil {
			return refusal.Mark(fmt.Errorf("%s already exists; close or rename it before moving %s here", destRel, q.Run))
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		paths, err := runMovePaths(root, fromRel)
		if err != nil {
			return err
		}
		md.Project = q.Destination
		body, err := json.MarshalIndent(md, "", "  ")
		if err != nil {
			return err
		}
		change := journal.Change{
			Message: fmt.Sprintf("Move run %s to %s\n\n", src, q.Destination) + bound.String(),
			Files:   map[string][]byte{filepath.Join(destRel, "run.json"): append(body, '\n')},
			Moves:   map[string]string{},
		}
		for _, path := range paths {
			suffix, ok := strings.CutPrefix(path, fromRel+string(filepath.Separator))
			if !ok {
				return fmt.Errorf("run move: %s is outside %s", path, fromRel)
			}
			change.Moves[filepath.Join(destRel, suffix)] = path
		}
		_, err = journal.Commit(root, change)
		return err
	})
	return result, err
}

// requireUnstarted refuses a run that has started: not an in-progress
// sdlc run, a first-stage work turn on it, a reserved session, or a
// working tree a stage already made for it. A docketed run is refused too.
func requireUnstarted(root string, md *run.Metadata) error {
	key := md.Project + "/" + md.ID
	if md.Workflow == dash.IdeaWorkflow && md.Status == run.StatusInProgress {
		return refusal.Mark(fmt.Errorf("%s %s", key, ideaConvertHint))
	}
	if md.Workflow != sdlcWorkflow || md.Status != run.StatusInProgress {
		return refusal.Mark(fmt.Errorf("%s is a %s %s run; only an in-progress sdlc run nobody has started moves", key, md.Status, md.Workflow))
	}
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return err
	}
	first := wf.Stages()[0]
	sha, _, err := run.LatestWorkTurnSHA(root, md.Project, md.ID, first)
	if err != nil {
		return err
	}
	if sha != "" {
		return refusal.Mark(fmt.Errorf("%s has a %s turn; a started run stays in its project", key, first))
	}
	if err := session.RequireUnreserved(root, md.Project, md.ID); err != nil {
		return err
	}
	if sandbox.Exists(root, md.Project, md.ID) {
		return refusal.Mark(fmt.Errorf("%s already has a working tree at %s; a started run stays in its project", key, sandbox.Path(root, md.Project, md.ID)))
	}
	// The docket names the run by its old key; moving it would leave the
	// entry naming nothing.
	doc, err := docket.Read(root)
	if err != nil {
		return err
	}
	if docket.IndexOf(doc.Entries, key) >= 0 {
		return refusal.Mark(fmt.Errorf("%s is on the docket; take it off (`moe docket rm %s`) before moving it", key, key))
	}
	return nil
}

func runMovePaths(root, fromRel string) ([]string, error) {
	tracked, err := git.Output(root, "ls-files", "-v", "-z", "--", fromRel)
	if err != nil {
		return nil, err
	}
	var paths []string
	indexed := map[string]bool{}
	for entry := range strings.SplitSeq(strings.TrimSuffix(tracked, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		if !strings.HasPrefix(entry, "H ") {
			return nil, refusal.Mark(fmt.Errorf("run has local work or index flags at %s", entry[min(2, len(entry)):]))
		}
		path := filepath.FromSlash(entry[2:])
		paths = append(paths, path)
		indexed[path] = true
	}
	// Git's untracked inventory omits ignored files and special files.
	err = filepath.WalkDir(filepath.Join(root, fromRel), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !indexed[rel] {
			return refusal.Mark(fmt.Errorf("run has local work at %s; preserve or commit it before moving", rel))
		}
		return nil
	})
	return paths, err
}
