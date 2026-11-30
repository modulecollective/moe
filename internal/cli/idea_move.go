package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	if recovering {
		receipt, found, err := findOperationReceipt(root, bound)
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if found && receipt.Project == q.Destination && receipt.Run == q.Run {
			return moved, nil
		}
		if found {
			return conversation.ActionResult{}, actionorigin.ErrConflict
		}
		return interruptedJournalOperation, nil
	}
	owner, err := runowner.Acquire(root, q.Project, q.Run)
	if err != nil {
		return refusedOperation(err), nil
	}
	defer owner.Release()
	result := moved
	err = repolock.With(root, repolock.Options{Purpose: "idea-move", Run: dst}, func() error {
		receipt, found, err := actionorigin.Find(root, bound)
		if found && (receipt.Project != q.Destination || receipt.Run != q.Run) {
			return actionorigin.ErrConflict
		}
		if found || err != nil {
			return err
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
		fromRel, destRel := run.Dir(q.Project, q.Run), run.Dir(q.Destination, q.Run)
		if _, err := os.Lstat(filepath.Join(root, destRel)); err == nil {
			result = refusedOperation(fmt.Errorf("%s already exists; close or rename it before moving %s here", destRel, q.Run))
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		msg := fmt.Sprintf("Move idea %s to %s\n\n", src, q.Destination) + bound.String()
		md.Project = q.Destination
		if origin == nil {
			return moveLocalIdea(root, fromRel, destRel, md, msg)
		}
		status, err := git.Status(root, fromRel, destRel)
		if err != nil {
			return err
		}
		if len(status) > 0 {
			result = refusedOperation(fmt.Errorf("idea has uncommitted work at %s", status[0].Path))
			return nil
		}
		return moveOriginIdea(root, fromRel, destRel, md, bound, msg)
	})
	return result, err
}

func moveOriginIdea(root, fromRel, destRel string, md *run.Metadata, bound trailers.Block, msg string) error {
	tracked, err := git.Output(root, "ls-files", "-z", "--", fromRel)
	if err != nil {
		return err
	}
	files := map[string][]byte{}
	for path := range strings.SplitSeq(strings.TrimSuffix(tracked, "\x00"), "\x00") {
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
		body, err := os.ReadFile(filepath.Join(root, path))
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
	if err := actionorigin.Write(root, bound, files, "", msg); err != nil {
		return err
	}
	// Git carries the files. Clear only their empty source directories.
	for path := range files {
		if strings.HasPrefix(path, fromRel+"/") {
			for dir := filepath.Dir(path); strings.HasPrefix(dir, fromRel); dir = filepath.Dir(dir) {
				if err := os.Remove(filepath.Join(root, dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
					break
				}
			}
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
