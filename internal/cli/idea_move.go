package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
)

type ideaMoveRequest struct {
	Project     string `json:"project"`
	Run         string `json:"run"`
	Destination string `json:"destination"`
}

var ideaMoveOperation = sharedMutation("", "Move the exact open idea to the named registered project, retaining its slug, inputs and history.",
	properties{"project": textProperty, "run": textProperty, "destination": textProperty}, []string{"project", "run", "destination"},
	func(q ideaMoveRequest) (string, error) {
		if !project.ValidID(q.Destination) {
			return "", errors.New("exact destination project required")
		}
		return qualifiedTarget(q.Project, q.Run)
	}, func(_ context.Context, root string, q ideaMoveRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		return moveIdea(root, q, origin, recovering)
	})

func moveIdea(root string, q ideaMoveRequest, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
	if q.Project == q.Destination {
		return refusedOperation(fmt.Errorf("source and destination project are the same (%s)", q.Project)), nil
	}
	src, dst := q.Project+"/"+q.Run, q.Destination+"/"+q.Run
	bound, err := origin.Bind(struct {
		Kind   string
		Target ideaMoveRequest
	}{"idea-move", q})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if origin != nil {
		bound.ConversationTarget = "idea-move/" + q.Project + "/" + q.Destination + "/" + q.Run
	}
	bound.Project, bound.Run, bound.Workflow, bound.IdeaMovedFrom = q.Destination, q.Run, dash.IdeaWorkflow, src
	moved := conversation.ActionResult{State: "moved", Reference: dst}
	fromRel, destRel := run.Dir(q.Project, q.Run), run.Dir(q.Destination, q.Run)
	if !recovering {
		owner, err := runowner.Acquire(root, q.Project, q.Run)
		if err != nil {
			return refusedOperation(err), nil
		}
		defer owner.Release()
	}
	result := moved
	err = repolock.With(root, repolock.Options{Purpose: "idea-move", Run: dst}, func() error {
		receipt, found, err := actionorigin.Find(root, bound)
		if found && (receipt.Project != q.Destination || receipt.Run != q.Run) {
			return actionorigin.ErrConflict
		}
		if err != nil {
			return err
		}
		if found {
			return cleanMovedIdeaSource(root, fromRel)
		}
		if recovering {
			result = interruptedJournalOperation
			return nil
		}
		for _, p := range []string{q.Project, q.Destination} {
			if err := requireProject(root, p); err != nil {
				result = refusedOperation(err)
				return nil
			}
		}
		if err := requireCleanTree(root); err != nil {
			result = refusedOperation(err)
			return nil
		}
		md, err := ideaKind.loadRun(root, q.Project, q.Run)
		if err != nil {
			result = refusedOperation(err)
			return nil
		}
		if md.Status != run.StatusInProgress {
			result = refusedOperation(fmt.Errorf("idea %s is %s, not open", src, md.Status))
			return nil
		}
		if err := session.RequireUnreserved(root, q.Project, q.Run); err != nil {
			result = refusedOperation(err)
			return nil
		}
		if _, err := os.Lstat(filepath.Join(root, destRel)); err == nil {
			result = refusedOperation(fmt.Errorf("%s already exists; close or rename it before moving %s here", destRel, q.Run))
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		paths, err := ideaMovePaths(root, fromRel)
		if err != nil {
			result = refusedOperation(err)
			return nil
		}
		msg := fmt.Sprintf("Move idea %s to %s\n\n", src, q.Destination) + bound.String()
		md.Project = q.Destination
		if origin == nil {
			return moveLocalIdea(root, fromRel, destRel, md, msg)
		}
		if err := moveOriginIdea(root, fromRel, destRel, paths, md, bound, msg); err != nil {
			return err
		}
		return cleanMovedIdeaSource(root, fromRel)
	})
	return result, err
}

func ideaMovePaths(root, fromRel string) ([]string, error) {
	tracked, err := git.Output(root, "ls-files", "-v", "-z", "--", fromRel)
	if err != nil {
		return nil, err
	}
	var paths []string
	indexed := map[string]bool{}
	for entry := range strings.SplitSeq(strings.TrimSuffix(tracked, "\x00"), "\x00") {
		if !strings.HasPrefix(entry, "H ") {
			return nil, fmt.Errorf("idea has local work or index flags at %s", entry[min(2, len(entry)):])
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
			return fmt.Errorf("idea has local work at %s; preserve or commit it before moving", rel)
		}
		return nil
	})
	return paths, err
}

func moveOriginIdea(root, fromRel, destRel string, paths []string, md *run.Metadata, bound trailers.Block, msg string) error {
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer fsRoot.Close()
	files := map[string][]byte{}
	for _, path := range paths {
		suffix, ok := strings.CutPrefix(path, fromRel+"/")
		if !ok || !filepath.IsLocal(suffix) {
			return fmt.Errorf("invalid idea path: %q", path)
		}
		info, err := os.Lstat(filepath.Join(root, path))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode()&0o111 != 0 {
			return fmt.Errorf("idea contains a non-data path: %s", path)
		}
		body, err := atomicfile.ReadRegular(fsRoot, path)
		if err != nil {
			return err
		}
		if suffix == "run.json" {
			body, err = json.MarshalIndent(md, "", "  ")
			if err != nil {
				return err
			}
			body = append(body, '\n')
		}
		files[path], files[filepath.Join(destRel, suffix)] = nil, body
	}
	return actionorigin.Write(root, bound, files, "", msg)
}

// The receipt may outlive a move back to this address. Clean only leftover
// directories, and leave every file and every newly tracked source in place.
func cleanMovedIdeaSource(root, fromRel string) error {
	paths, err := git.Output(root, "ls-files", "-z", "--", fromRel)
	if err != nil || paths != "" {
		return err
	}
	source := filepath.Join(root, fromRel)
	for rel := filepath.Dir(fromRel); rel != "."; rel = filepath.Dir(rel) {
		dir := filepath.Join(root, rel)
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("idea move: source ancestor is not a directory: %s", dir)
		}
	}
	var dirs []string
	if err := filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
		if path == source && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return err
	}); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		// Rmdir cannot unlink a file that appears after the walk.
		if err := syscall.Rmdir(dirs[i]); err != nil && !errors.Is(err, os.ErrNotExist) &&
			!errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
			return err
		}
	}
	return nil
}

func moveLocalIdea(root, fromRel, destRel string, md *run.Metadata, msg string) error {
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(destRel)), 0o755); err != nil {
		return fmt.Errorf("mkdir destination runs/: %w", err)
	}
	before, err := git.HEAD(root)
	if err != nil {
		return err
	}
	metadata := filepath.Join(root, fromRel, "run.json")
	old, err := os.ReadFile(metadata)
	if err != nil {
		return err
	}
	if err := git.Run(root, "mv", fromRel, destRel); err != nil {
		return fmt.Errorf("git mv: %w", err)
	}
	rollback := func(cause error) error {
		head, err := git.HEAD(root)
		if err != nil || head != before {
			return errors.Join(cause, err)
		}
		if err := os.Rename(filepath.Join(root, destRel), filepath.Join(root, fromRel)); err != nil {
			return errors.Join(cause, err)
		}
		return errors.Join(cause, atomicfile.Write(metadata, old, 0o644), git.Run(root, "reset", "HEAD", "--", fromRel, destRel))
	}
	if err := run.Save(root, md); err != nil {
		return rollback(err)
	}
	if err := git.Run(root, "add", "--", filepath.Join(destRel, "run.json")); err != nil {
		return rollback(err)
	}
	if err := git.Run(root, "commit", "-m", msg); err != nil {
		return rollback(err)
	}
	return nil
}
