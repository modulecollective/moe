package session

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/modulecollective/moe/internal/git"
)

// RecoveryState binds a recovery request to the branch, checkout, and claim
// it was inspected against. Ownership must also be checked immediately before
// mutation while the caller holds the invocation guard and repository lock.
type RecoveryState struct {
	Branch    string            `json:"branch"`
	Worktree  string            `json:"worktree,omitempty"`
	Tip       string            `json:"tip,omitempty"`
	Claim     *Claim            `json:"claim,omitempty"`
	Ownership string            `json:"ownership"`
	Unlanded  []string          `json:"unlanded,omitempty"`
	Changes   []git.StatusEntry `json:"changes,omitempty"`
	Revision  string            `json:"revision"`
	Evidence  string            `json:"uncertainty,omitempty"`
}

func InspectRecovery(s *Session, now time.Time) (RecoveryState, error) {
	state := RecoveryState{Branch: s.Branch, Worktree: s.WorktreePath, Ownership: "unknown"}
	tip, err := sessionTip(s)
	if err != nil {
		return state, err
	}
	state.Tip = tip
	claimPath := ClaimPath(s.Root, s.Project, s.Run, s.Doc)
	info, err := os.Lstat(claimPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		state.Ownership = "unclaimed"
		state.Evidence = "no recorded claim proves that the session owner stopped"
	case err != nil || !info.Mode().IsRegular():
		state.Evidence = "claim could not be inspected"
	default:
		claim, ok := ReadClaim(s.Root, s.Project, s.Run, s.Doc)
		if !ok || claim.Branch != s.Branch {
			state.Evidence = "claim is unreadable or identifies another session"
		} else {
			state.Claim = &claim
			switch {
			case claimDead(claim, now):
				state.Ownership = "stopped"
			case releasedClaim(claim):
				state.Ownership = "released"
				state.Evidence = "the claim was released but its owner's exit could not be established"
			default:
				state.Evidence = "recorded owner is live or its exit could not be established"
			}
		}
	}
	if tip != "" {
		commits, err := git.Output(s.Root, "log", "--format=%H", "main.."+tip, "--")
		if err != nil {
			return state, err
		}
		state.Unlanded = strings.Fields(commits)
	}
	var checkout, index string
	if s.WorktreePath != "" {
		if err := managedWorktree(s.Root, s.WorktreePath); err != nil {
			return state, err
		}
		info, err := os.Lstat(s.WorktreePath)
		if err == nil {
			readable, err := readableWorktree(s, true)
			if err != nil {
				return state, err
			}
			if readable {
				state.Changes, err = git.Status(s.WorktreePath)
				if err != nil {
					return state, err
				}
				index, err = git.Output(s.WorktreePath, "ls-files", "--stage", "-z")
				if err != nil {
					return state, err
				}
			}
			checkout, err = recoveryCheckoutRevision(s.WorktreePath, info)
			if err != nil {
				return state, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return state, err
		}
	}
	body, err := json.Marshal(state)
	if err != nil {
		return state, err
	}
	digest := sha256.New()
	fmt.Fprintf(digest, "%s\x00%s\x00%s", body, checkout, index)
	state.Revision = fmt.Sprintf("%x", digest.Sum(nil))
	return state, nil
}

// Status alone omits ignored files and cannot distinguish two edits with the
// same status. Hash the actual checkout and bind its physical identity as
// well as the Git link inside it. No symlink targets are followed.
func recoveryCheckoutRevision(path string, original os.FileInfo) (string, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	digest := sha256.New()
	err = fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if rel == "." && !os.SameFile(info, original) {
			return fmt.Errorf("session checkout was replaced: %s", path)
		}
		stat := info.Sys().(*syscall.Stat_t)
		fmt.Fprintf(digest, "%q %d %d %d\n", rel, info.Mode(), stat.Dev, stat.Ino)
		switch {
		case info.IsDir():
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(rel)
			if err != nil {
				return err
			}
			fmt.Fprintf(digest, "%q\n", target)
		case info.Mode().IsRegular():
			f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			opened, err := f.Stat()
			if err != nil {
				return err
			}
			if !os.SameFile(info, opened) {
				return fmt.Errorf("session checkout file was replaced: %s", rel)
			}
			content := sha256.New()
			if _, err := io.Copy(content, f); err != nil {
				return err
			}
			current, err := root.Lstat(rel)
			if err != nil {
				return err
			}
			if !os.SameFile(info, current) || info.Size() != current.Size() || info.Mode() != current.Mode() || !info.ModTime().Equal(current.ModTime()) {
				return fmt.Errorf("session checkout file changed during inspection: %s", rel)
			}
			digest.Write(content.Sum(nil))
		default:
			return fmt.Errorf("session checkout contains an unsupported file type: %s", rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !os.SameFile(original, current) || !original.ModTime().Equal(current.ModTime()) {
		return "", fmt.Errorf("session checkout changed during inspection: %s", path)
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}
