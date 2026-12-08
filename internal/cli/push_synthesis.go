package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/clonereclaim"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/workspace"
)

func pushSynthesisPath(root string, md *run.Metadata) string {
	return filepath.Join(root, ".moe", "push-synthesis", md.Project, md.ID+".head")
}

// The file survives the ship owner. The workspace path is also fixed for
// the active invocation, including nested turns opened during synthesis.
type pushSynthesisPin struct {
	path      string
	head      string
	workspace string
}

func (p pushSynthesisPin) check(root string, md *run.Metadata) (string, error) {
	dir := sandbox.Path(root, md.Project, md.ID)
	if md.Workspace != "" {
		dir = workspace.Path(root, md.Project, md.Workspace)
	}
	branch := "refs/heads/" + branchPrefix + md.ID
	refuse := func(err error) (string, error) {
		return "", fmt.Errorf("push synthesis: workspace %s must match %s, already published at %s (pin %s): %w\n"+
			"       inspect and restore the published checkout, then rerun `moe %s push --pr %s/%s`",
			dir, branch, p.head, p.path, err, md.Workflow, md.Project, md.ID)
	}
	if p.workspace != "" && dir != p.workspace {
		return refuse(fmt.Errorf("workspace binding moved from %s", p.workspace))
	}
	// Without a Git entry here, Git could discover the bureaucracy above it.
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return refuse(err)
	}
	if md.Workspace != "" {
		claim, err := workspace.ReadClaim(root, md.Project, md.Workspace)
		if err != nil {
			return refuse(err)
		}
		if claim != nil && claim.Run != md.Project+"/"+md.ID {
			return refuse(fmt.Errorf("workspace is claimed by %s", claim.Run))
		}
	}
	ref, err := git.Output(dir, "symbolic-ref", "--no-recurse", "HEAD")
	if err != nil {
		return refuse(err)
	}
	if ref := strings.TrimSpace(ref); ref != branch {
		return refuse(fmt.Errorf("HEAD is attached to %s", ref))
	}
	// HEAD now names the exact publication ref.
	if err := checkSandboxBoundary(dir, p.head, "push"); err != nil {
		return refuse(err)
	}
	return dir, nil
}

func (p pushSynthesisPin) clear(root string, md *run.Metadata) error {
	dir, err := p.check(root, md)
	if err != nil {
		return err
	}
	if err := os.Remove(p.path); err != nil {
		return fmt.Errorf("push synthesis: clear pin %s for workspace %s (refs/heads/%s already published at %s): %w",
			p.path, dir, branchPrefix+md.ID, p.head, err)
	}
	return nil
}

// Push runs this after record recovery and controls, before fresh ship-side
// effects; every stage workspace attach runs it before checkout.
func clearPendingPushSynthesis(root string, md *run.Metadata) error {
	path := pushSynthesisPath(root, md)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("push synthesis: inspect pin %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("push synthesis: pin %s must be a regular file", path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("push synthesis: read pin %s: %w", path, err)
	}
	head := strings.TrimSuffix(string(body), "\n")
	if !gitFullObjectID(head) {
		return fmt.Errorf("push synthesis: pin %s must contain one full Git object ID", path)
	}
	return (pushSynthesisPin{path: path, head: head}).clear(root, md)
}

// A native agent status accompanies the ship failure so control and quota
// consumers can still classify the MoE status on its own.
type pushSynthesisAgentError struct {
	code int
}

func (e *pushSynthesisAgentError) Error() string {
	return fmt.Sprintf("push synthesis agent exited with status %d", e.code)
}

func synthesizePublishedPR(root string, md *run.Metadata, clonePath, shipped string, stdout, stderr io.Writer) (int, error) {
	pin := pushSynthesisPin{path: pushSynthesisPath(root, md), head: shipped, workspace: clonePath}
	if err := atomicfile.Write(pin.path, []byte(shipped+"\n"), 0o600); err != nil {
		moePrintf(stderr, "push synthesis: save pin %s for workspace %s and already published refs/heads/%s at %s: %v\n",
			pin.path, clonePath, branchPrefix+md.ID, shipped, err)
		return 1, nil
	}
	code, agentCode := runPushSynthesisSession(md.Project, md.ID, pin, stdout, stderr)
	// A failed turn can bypass stage settlement checks. Re-read the binding
	// after all turns, and preserve their exit code if verification also fails.
	fresh, err := run.Load(root, md.Project, md.ID)
	if err != nil {
		err = fmt.Errorf("push synthesis: read workspace binding for %s/%s (workspace %s, refs/heads/%s already published at %s, pin %s): %w",
			md.Project, md.ID, clonePath, branchPrefix+md.ID, shipped, pin.path, err)
	} else {
		err = pin.clear(root, fresh)
	}
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		if code == 0 {
			return 1, nil
		}
	}
	if code == 1 && agentCode > 0 {
		return code, &pushSynthesisAgentError{code: agentCode}
	}
	return code, nil
}

// PR creation consumes the canvas synchronously, so synthesis is headless
// and leaves all routing to the enclosing push.
func runPushSynthesisSession(projectID, runID string, pin pushSynthesisPin, stdout, stderr io.Writer) (code, agentCode int) {
	opts := stageSessionOpts{
		ValidateEntry:          sdlcSessionEntry,
		NeedsSandbox:           true,
		EnforceSandboxBoundary: true,
		pushSynthesis:          &pin,
		agentExitCode:          &agentCode,
		Headless:               true,
		SkipNextStage:          true,
		CanvasSkeleton:         pushCanvasSkeleton,
		ExtraStagePaths:        stageCommitPathsPresent,
	}
	code = runStageSession(projectID, runID, "push", opts, stdout, stderr)
	return code, agentCode
}

func (p pushSynthesisPin) prepareWorkspace(root string, md *run.Metadata) (string, error) {
	if err := clonereclaim.CheckRunRecovery(heldRun(root, md.Project, md.ID)); err != nil {
		return "", err
	}
	path, err := p.check(root, md)
	if err != nil {
		return "", err
	}
	if md.Workspace != "" {
		// Retain the standard named-workspace claim without checking out
		// a branch or fast-forwarding it to the project default.
		return workspace.Acquire(root, md.Project, md.Workspace, md.Project+"/"+md.ID)
	}
	return path, nil
}
