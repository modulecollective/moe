package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/conversation/checkpoint"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
)

type sessionListRequest struct {
	Target string `json:"target"`
}

type sessionEvidence struct {
	session.RecoveryState
	RunOwned bool `json:"run_owned"`
}

var sessionListOperation = sharedRead("", "List stage sessions with ownership, unlanded commits and local changes. Filter with an exact project/run target.",
	properties{"target": textProperty}, nil, readSessionEvidence)

func readSessionEvidence(ctx context.Context, root string, q sessionListRequest) ([]sessionEvidence, error) {
	if q.Target != "" {
		if _, _, err := splitProjectRun(q.Target); err != nil {
			return nil, err
		}
	}
	entries, err := session.ListForRecovery(root)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b session.RecoveryEntry) int { return strings.Compare(a.Branch, b.Branch) })
	out := make([]sessionEvidence, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p, r, d, ok := recoveryBranch(entry.Branch)
		if q.Target != "" && (!ok || p+"/"+r != q.Target) {
			continue
		}
		evidence := sessionEvidence{RecoveryState: session.RecoveryState{Branch: entry.Branch, Worktree: entry.WorktreePath, Ownership: "unknown"}}
		if !ok {
			evidence.Evidence = "session branch cannot be decoded"
		} else {
			s := &session.Session{Root: root, Project: p, Run: r, Doc: d, Branch: entry.Branch, WorktreePath: entry.WorktreePath}
			evidence.RecoveryState, err = session.InspectRecovery(s, time.Now())
			if err != nil {
				evidence.Evidence = err.Error()
				evidence.Ownership, evidence.Revision = "unknown", ""
			}
			evidence.RunOwned, err = runowner.Busy(root, p, r)
			if err != nil {
				evidence.Evidence = strings.TrimSpace(evidence.Evidence + " " + err.Error())
				evidence.Ownership, evidence.Revision = "unknown", ""
			}
		}
		out = append(out, evidence)
	}
	return out, nil
}

type sessionRecoveryRequest struct {
	Branch   string `json:"branch"`
	Revision string `json:"revision"`
}

func sessionRecoveryOperation(discard bool) sharedOperation {
	description := "Resolve a failed close for the exact inspected stopped session. Read its branch and revision with session_list."
	if discard {
		description = "Discard the exact inspected stopped session, including its listed local changes and unlanded commits. Use only when the current operator explicitly requests discard. Read its branch and revision with session_list."
	}
	return sharedMutation("", description, properties{"branch": textProperty, "revision": textProperty},
		[]string{"branch", "revision"}, func(q sessionRecoveryRequest) (string, error) {
			_, _, _, ok := recoveryBranch(q.Branch)
			if !ok || !gitFullObjectID(q.Revision) || len(q.Revision) != 64 {
				return "", errors.New("exact session branch and inspected revision required")
			}
			return q.Branch, nil
		}, func(ctx context.Context, root string, q sessionRecoveryRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			return recoverSession(ctx, root, q, discard, origin, recovering)
		})
}

func recoverSession(ctx context.Context, root string, q sessionRecoveryRequest, discard bool, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
	p, r, _, valid := recoveryBranch(q.Branch)
	if !valid {
		return refusedOperation(fmt.Errorf("unparseable session branch %q", q.Branch)), nil
	}
	bound, err := origin.Bind(struct {
		Request sessionRecoveryRequest
		Discard bool
	}{q, discard})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	receipt := sessionReceipt(root, bound)
	var result conversation.ActionResult
	if found, err := receipt.read(&result); found || err != nil {
		return result, err
	}
	if recovering {
		return conversation.ActionResult{State: "unknown", Reference: q.Branch, Detail: "No completed recovery receipt. Inspect the session and journal before taking further action."}, nil
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	guard, err := runowner.Acquire(root, p, r)
	if err != nil {
		return refusedOperation(err), nil
	}
	defer guard.Release()
	err = repolock.With(root, repolock.Options{Purpose: "session-recovery", Run: p + "/" + r}, func() error {
		if found, err := receipt.read(&result); found || err != nil {
			return err
		}
		s, err := session.FindByBranch(root, q.Branch)
		if err != nil {
			result = refusedOperation(err)
			return nil
		}
		if s == nil {
			result = refusedOperation(fmt.Errorf("no session found for branch %q", q.Branch))
			return nil
		}
		evidence, err := session.InspectRecovery(s, time.Now())
		if err != nil {
			result = refusedOperation(err)
			return nil
		}
		if evidence.Ownership == "unknown" || ((discard || len(evidence.Unlanded) > 0) && evidence.Ownership != "stopped") {
			result = refusedOperation(fmt.Errorf("session %s: %s", q.Branch, evidence.Evidence))
			return nil
		}
		if q.Revision == "" {
			result = refusedOperation(errors.New("session recovery requires --revision from moe session list --evidence"))
			return nil
		}
		if q.Revision != evidence.Revision {
			result = refusedOperation(errors.New("session changed since inspection; read it again"))
			return nil
		}
		retainSkills := false
		if !discard {
			for _, change := range evidence.Changes {
				if !change.Untracked() || (change.Path != ".codex" && !strings.HasPrefix(change.Path, ".codex/")) {
					result = refusedOperation(fmt.Errorf("session has local work at %s; preserve it before resolving", change.Path))
					return nil
				}
				retainSkills = true
			}
		}
		if retainSkills {
			tracked, err := git.Output(s.WorktreePath, "ls-files", "--", ".codex")
			if err != nil {
				return err
			}
			if tracked != "" {
				result = refusedOperation(errors.New("session has local work under tracked .codex; preserve it before resolving"))
				return nil
			}
		}
		state := "resolved"
		if discard {
			state = "abandoned"
			err = session.Abandon(s)
		} else {
			err = session.Resolve(s, retainSkills)
		}
		result = conversation.ActionResult{State: state, Reference: q.Branch, Detail: strings.Join(s.RecoveryPaths, "\n")}
		if err != nil {
			return err
		}
		return receipt.write(result)
	})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	return result, nil
}

func recoveryBranch(branch string) (string, string, string, bool) {
	p, r, d, ok := session.ParseBranch(branch)
	if !ok || !run.ValidID(d) {
		return "", "", "", false
	}
	_, err := qualifiedTarget(p, r)
	return p, r, d, err == nil
}

type sessionOperationReceipt struct {
	root  string
	path  string
	bound trailers.Block
}

type sessionReceiptData struct {
	Conversation string
	Message      string
	Arguments    string
	Result       conversation.ActionResult
}

func sessionReceipt(root string, bound trailers.Block) sessionOperationReceipt {
	if bound.ConversationAction == "" {
		return sessionOperationReceipt{}
	}
	name := fmt.Sprintf("%x.json", sha256.Sum256([]byte(bound.ConversationAction)))
	return sessionOperationReceipt{root, filepath.Join(root, ".moe", "session-operations", name), bound}
}

func (r sessionOperationReceipt) read(result *conversation.ActionResult) (bool, error) {
	if r.path == "" {
		return false, nil
	}
	body, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var data sessionReceiptData
	if err := json.Unmarshal(body, &data); err != nil {
		return false, err
	}
	if data.Arguments != r.bound.ConversationArguments || data.Conversation != r.bound.Conversation || data.Message != r.bound.ConversationMessage || data.Result.State == "" {
		return false, conversation.ErrConflict
	}
	*result = data.Result
	return true, nil
}

func (r sessionOperationReceipt) write(result conversation.ActionResult) error {
	if r.path == "" {
		return nil
	}
	body, err := json.Marshal(sessionReceiptData{r.bound.Conversation, r.bound.ConversationMessage, r.bound.ConversationArguments, result})
	if err != nil {
		return err
	}
	if err := atomicfile.Write(r.path, body, 0o600); err != nil {
		return err
	}
	file, err := os.Open(r.path)
	if err != nil {
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	return checkpoint.SyncDirs(r.root, filepath.Dir(r.path))
}

var scopedSessionGCOperation = sharedMutation("", "Remove eligible orphan branches and worktrees belonging to this exact run. Unattributed worktrees require machine-level CLI cleanup.",
	properties{"project": textProperty, "run": textProperty}, []string{"project", "run"},
	func(q runTargetRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
	func(ctx context.Context, root string, q runTargetRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		return scopedSessionGC(ctx, root, q, origin, recovering)
	})

func scopedSessionGC(ctx context.Context, root string, q runTargetRequest, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
	bound, err := origin.Bind(struct {
		Kind string
		Run  runTargetRequest
	}{"session-gc", q})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	ref := q.Project + "/" + q.Run
	receipt := sessionReceipt(root, bound)
	var result conversation.ActionResult
	if found, err := receipt.read(&result); found || err != nil {
		return result, err
	}
	if recovering {
		return conversation.ActionResult{State: "unknown", Reference: ref, Detail: "No completed cleanup receipt. Inspect the scoped sessions and journal."}, nil
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	guard, err := runowner.Acquire(root, q.Project, q.Run)
	if err != nil {
		return refusedOperation(err), nil
	}
	defer guard.Release()
	err = repolock.With(root, repolock.Options{Purpose: "session-gc", Run: ref}, func() error {
		if found, err := receipt.read(&result); found || err != nil {
			return err
		}
		sessions, err := findOrphanSessions(root, time.Now())
		if err != nil {
			return err
		}
		branches, err := findOrphanSessionBranches(root, time.Now())
		if err != nil {
			return err
		}
		o := sessionOrphans{
			sessions: slices.DeleteFunc(sessions, func(s *session.Session) bool {
				return s.Project != q.Project || s.Run != q.Run
			}),
			branches: slices.DeleteFunc(branches, func(branch string) bool {
				p, r, _, ok := recoveryBranch(branch)
				return !ok || p != q.Project || r != q.Run
			}),
		}
		reaped, problems, _ := reapSessionOrphans(root, o)
		var lines []string
		for _, s := range reaped {
			lines = append(lines, "removed "+s.label)
		}
		state := "collected"
		if len(problems) > 0 {
			state = "cleanup failed"
			lines = append(lines, problems...)
		} else if len(reaped) == 0 {
			state = "no eligible orphans"
		}
		result = conversation.ActionResult{State: state, Reference: ref, Detail: strings.Join(lines, "\n")}
		return receipt.write(result)
	})
	return result, err
}
