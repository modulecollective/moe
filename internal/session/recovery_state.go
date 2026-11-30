package session

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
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
	case err != nil || !info.Mode().IsRegular():
		state.Evidence = "claim could not be inspected"
	default:
		claim, ok := ReadClaim(s.Root, s.Project, s.Run, s.Doc)
		if !ok || claim.Branch != s.Branch {
			state.Evidence = "claim is unreadable or identifies another session"
		} else {
			state.Claim = &claim
			if releasedClaim(claim) || claimDead(claim, now) {
				state.Ownership = "stopped"
			} else {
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
	if s.WorktreePath != "" {
		if err := managedWorktree(s.Root, s.WorktreePath); err != nil {
			state.Evidence = strings.TrimSpace(state.Evidence + " " + err.Error())
			state.Ownership = "unknown"
		} else if _, err := os.Lstat(s.WorktreePath); err == nil {
			changes, err := git.Status(s.WorktreePath)
			if err != nil {
				state.Evidence = strings.TrimSpace(state.Evidence + " " + err.Error())
				state.Ownership = "unknown"
			} else {
				state.Changes = changes
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return state, err
		}
	}
	body, err := json.Marshal(state)
	if err != nil {
		return state, err
	}
	state.Revision = fmt.Sprintf("%x", sha256.Sum256(body))
	return state, nil
}
