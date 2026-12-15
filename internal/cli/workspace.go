package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/clonereclaim"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/workspace"
)

// attachRunWorkspace resolves the working-tree clone for the run's
// sandboxed stages and pre-positions it on the run's branch. The path it
// returns is what the agent's session works in (cwd) and what
// downstream verbs (push, hooks, shell) refer to as the sandbox.
//
// Two shapes share one entry point so the rest of the engine doesn't
// need to know which it's working with:
//
//   - md.Workspace == "" — the per-run sandbox at
//     .moe/clones/<project>/<run>/ (ensureRunClone +
//     sandbox.CheckoutBranch): fresh clone, branch created off the
//     source's HEAD.
//   - md.Workspace != "" — a persistent named workspace at
//     .moe/named/<project>/<name>/. Claimed for this run on first
//     attach (refused if claimed by another in-progress run), and
//     pre-positioned on the run's branch via workspace.Attach (which
//     refuses if the previous occupant left uncommitted changes and
//     anchors a freshly-created branch to the project's default
//     branch instead of whatever was previously checked out).
func attachRunWorkspace(h *runowner.Handle, md *run.Metadata, branch string) (string, error) {
	if h == nil || !h.Owns(h.Root, md.Project, md.ID) {
		return "", fmt.Errorf("workspace attach requires held run ownership")
	}
	root := h.Root
	if err := clonereclaim.CheckRunRecovery(h); err != nil {
		return "", err
	}
	// Every stage continuation, ship-bound or not, attaches here. A
	// pending synthesis pin must match before checkout or freshening can
	// move the evidence the operator is asked to restore.
	if err := clearPendingPushSynthesis(root, md); err != nil {
		return "", err
	}
	defaultBranch, err := defaultBranchForProject(root, md.Project)
	if err != nil {
		return "", err
	}
	if md.Workspace == "" {
		clonePath, err := ensureRunClone(h)
		if err != nil {
			return "", err
		}
		if err := sandbox.CheckoutBranch(clonePath, branch); err != nil {
			return "", err
		}
		freshenRunBranch(clonePath, branch, defaultBranch)
		return clonePath, nil
	}

	runRef := md.Project + "/" + md.ID
	wp, err := workspace.Acquire(root, md.Project, md.Workspace, runRef)
	if err != nil {
		return "", err
	}
	if err := workspace.Attach(wp, branch, defaultBranch); err != nil {
		return "", err
	}
	freshenRunBranch(wp, branch, defaultBranch)
	return wp, nil
}

func freshenRunBranch(workTree, branch, defaultBranch string) {
	behind, err := sandbox.FreshenBranch(workTree, branch, defaultBranch)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: freshen %s to origin/%s: %v\n", branch, defaultBranch, err)
		return
	}
	if behind > 0 {
		fmt.Printf("freshened %s → origin/%s (was %d commits behind)\n", branch, defaultBranch, behind)
	}
}

func setupRunEnvironment(h *runowner.Handle, path string, md *run.Metadata, stdout, stderr io.Writer) (map[string]string, error) {
	if h == nil || !h.Owns(h.Root, md.Project, md.ID) {
		return nil, fmt.Errorf("environment setup requires held run ownership")
	}
	var env map[string]string
	var err error
	if md.Workspace == "" {
		env, _, err = devEnvSetupOwned(h, md, stdout, stderr)
	} else {
		env, _, err = devEnvSetupEnv(h.Root, path, md, stdout, stderr)
	}
	return env, err
}

// resolveRunWorkspacePath returns the working-tree path the run is
// using, without acquiring claims, switching branches, or creating
// the workspace if it doesn't exist. Used by verbs (push, shell) that
// need to point at an already-attached workspace; refuses with a clear
// error when the workspace doesn't exist on disk so the operator
// notices that `sdlc build` was never run.
func resolveRunWorkspacePath(root string, md *run.Metadata) (string, error) {
	if md.Workspace == "" {
		if !sandbox.Exists(root, md.Project, md.ID) {
			return "", fmt.Errorf("no sandbox clone for %s/%s; run `moe %s build %s/%s` first",
				md.Project, md.ID, md.Workflow, md.Project, md.ID)
		}
		return sandbox.Path(root, md.Project, md.ID), nil
	}
	if !workspace.Exists(root, md.Project, md.Workspace) {
		return "", fmt.Errorf("workspace %q for project %q does not exist on disk; run `moe %s build %s/%s` first",
			md.Workspace, md.Project, md.Workflow, md.Project, md.ID)
	}
	return workspace.Path(root, md.Project, md.Workspace), nil
}

// releaseRunWorkspace uses the caller's run ownership. It first pins
// what the run branch ends with in the canonical repository
// (pinRunReview), replacing the last push's pins when commits came after
// it and keeping them when the branch has nothing past its base. Private
// clones use the same terminal teardown and removal transaction as clone
// gc.
// Named workspaces park on the project's default branch, delete the local run
// branch and release the claim. Their directory and dev-env remain warm until
// explicit workspace refresh or removal.
//
// Idempotent: a run that never attached a source workspace (no clone, no
// claim) is a no-op either way. A named workspace is touched only when
// the claim on disk names this run: a run can be bound to a workspace
// another run has since claimed (the binding is written at open, the
// claim at attach), and its close must not move the holder's tree or
// drop the holder's claim. An unclaimed workspace is left alone too —
// only the holder moves the tree. A per-run teardown failure retains the
// original tree/cache and returns an error. Named-workspace reposition remains
// best-effort: the merge has already landed by the time
// this is called, so any failure is logged and the claim is still
// released. The operator can recover by hand with `moe workspace
// shell` and a manual `git checkout <default> && git pull`.
func releaseRunWorkspace(h *runowner.Handle, md *run.Metadata, gate journalWriteGate, stdout, stderr io.Writer) error {
	if h == nil || !h.Owns(h.Root, md.Project, md.ID) {
		return fmt.Errorf("workspace release requires held run ownership")
	}
	root := h.Root
	if md.Workspace == "" {
		if sandbox.Exists(root, md.Project, md.ID) {
			pinRunReview(root, md, sandbox.Path(root, md.Project, md.ID), stderr)
		}
		return releasePerRunClone(h, md, gate, stdout, stderr)
	}
	if err := clonereclaim.CheckRunRecovery(h); err != nil {
		return err
	}
	held, err := runHoldsWorkspace(root, md)
	if err != nil || !held {
		return err
	}
	if workspace.Exists(root, md.Project, md.Workspace) {
		pinRunReview(root, md, workspace.Path(root, md.Project, md.Workspace), stderr)
		if defaultBranch, err := defaultBranchForProject(root, md.Project); err != nil {
			fmt.Fprintf(stderr, "warning: reposition workspace: %v\n", err)
		} else {
			wp := workspace.Path(root, md.Project, md.Workspace)
			runBranch := branchPrefix + md.ID
			if err := workspace.ResetToDefault(wp, defaultBranch, runBranch); err != nil {
				fmt.Fprintf(stderr, "warning: reposition workspace: %v\n", err)
			}
		}
	}
	return workspace.Release(root, md.Project, md.Workspace)
}

// pinRunReview pins what the run branch in tree ends with, its tip and
// its base, in the project's canonical repository (rundiff.PinFinal), so
// build's Diff and a merged run's push Diff outlive the tree. Push calls
// it once the run branch reaches the remote, and releaseRunWorkspace
// again before the tree goes. A branch with nothing past its base pins
// nothing and keeps earlier pins. A failure warns and is not returned:
// every caller is the last step of an act that has already landed.
func pinRunReview(root string, md *run.Metadata, tree string, stderr io.Writer) {
	defaultBranch, err := defaultBranchForProject(root, md.Project)
	if err != nil {
		fmt.Fprintf(stderr, "warning: pin %s/%s's review: %v\n", md.Project, md.ID, err)
		return
	}
	src := rundiff.Source{Dir: tree, Branch: branchPrefix + md.ID, Default: defaultBranch,
		Canonical: filepath.Join(root, project.SubmoduleDir(md.Project))}
	_, err = rundiff.PinFinal(src, md.ID)
	if err != nil && !errors.Is(err, rundiff.ErrNoTree) && !errors.Is(err, rundiff.ErrNoBranch) {
		fmt.Fprintf(stderr, "warning: pin %s/%s's review: %v\n", md.Project, md.ID, err)
	}
}

// runHoldsWorkspace reports whether the claim on the run's named
// workspace names this run. Binding and holding are separate facts —
// md.Workspace is written at open or a stage verb, the claim at attach
// — so anything that acts on the tree as the run's own asks here.
func runHoldsWorkspace(root string, md *run.Metadata) (bool, error) {
	claim, err := workspace.ReadClaim(root, md.Project, md.Workspace)
	if err != nil {
		return false, err
	}
	return claim != nil && claim.Run == md.Project+"/"+md.ID, nil
}

// defaultBranchForProject reads the project's default branch from its
// project.json — used by attachRunWorkspace both as the base for
// newly-created run branches in a named workspace (so a workspace that
// previously hosted run A's branch doesn't silently anchor run B's
// branch to A's tip) and as the freshen target for commit-free run
// branches in either workspace shape. project.Load already validates
// the metadata shape; we just propagate the field.
func defaultBranchForProject(root, projectID string) (string, error) {
	pj, err := project.Load(root, projectID)
	if err != nil {
		return "", fmt.Errorf("workspace: load project %s: %w", projectID, err)
	}
	if pj.DefaultBranch == "" {
		return "", fmt.Errorf("workspace: project %s has no default_branch set in project.json", projectID)
	}
	return pj.DefaultBranch, nil
}

// addWorkspaceFlag declares --workspace on a verb that binds an sdlc
// run to a named workspace (new, reopen, the stage verbs). The value
// shape and the claim note are shared; extra is the clause that differs
// per verb ("" for none).
func addWorkspaceFlag(fs *flag.FlagSet, extra string) *string {
	usage := "bind the run to the named workspace `<project>/<name>` at .moe/named/<project>/<name>/ and use it as the run's working tree; the project must be the run's, and the claim is taken at stage attach"
	if extra != "" {
		usage += ". " + extra
	}
	return fs.String("workspace", "", usage)
}

// checkWorkspaceBinding validates a --workspace value against the run's
// project and refuses a workspace another run holds. value is the
// `<project>/<name>` the operator typed; the returned name is bare —
// run.json stores the name alone, since the project is the run's own.
// self is the "<project>/<run>" allowed to already hold the claim (a
// stage verb passes the run it binds; new and reopen pass "").
//
// Returns the bare name and 0, or "" and an exit code with stderr
// already written: 2 for a malformed or mismatched value, 1 for a claim
// held elsewhere. A stale claim (a crashed or force-closed holder)
// clears with `moe workspace release`; it isn't papered over here.
func checkWorkspaceBinding(root, runProject, value, self string, stderr io.Writer) (string, int) {
	project, name, ok := strings.Cut(value, "/")
	if !ok {
		moePrintf(stderr, "--workspace: want <project>/<name> — try %s/%s\n", runProject, value)
		return "", 2
	}
	if project != runProject {
		moePrintf(stderr, "--workspace: %s names project %q, but the run is in %q\n", value, project, runProject)
		return "", 2
	}
	if err := workspace.ValidateName(name); err != nil {
		moePrintf(stderr, "%v\n", err)
		return "", 2
	}
	if err := checkWorkspaceClaim(root, runProject, name, self); err != nil {
		moePrintf(stderr, "%v\n", err)
		return "", 1
	}
	return name, 0
}

func checkWorkspaceClaim(root, projectID, name, self string) error {
	holder, err := workspace.ReadClaim(root, projectID, name)
	if err != nil {
		return err
	}
	if holder != nil && holder.Run != self {
		return refusal.Mark(fmt.Errorf("workspace %q for project %q is claimed by run %s; close that run first or pick a different workspace",
			name, projectID, holder.Run))
	}
	return nil
}

// runTreeWork reports branch commits ahead of origin/<default> and tracked
// changes for rebind diagnostics. Per-run rebind first requires the complete
// preservation and cleanup proof; this narrower check governs named trees,
// whose untracked contents stay in the retained workspace directory.
func runTreeWork(root string, md *run.Metadata) (path string, commits, modified int, held bool, err error) {
	if md.Workspace == "" {
		if !sandbox.Exists(root, md.Project, md.ID) {
			return "", 0, 0, false, nil
		}
		path = sandbox.Path(root, md.Project, md.ID)
	} else {
		held, err := runHoldsWorkspace(root, md)
		if err != nil || !held {
			return "", 0, 0, false, err
		}
		path = workspace.Path(root, md.Project, md.Workspace)
	}
	branch := "refs/heads/" + branchPrefix + md.ID
	if git.HasRef(path, branch) {
		defaultBranch, err := defaultBranchForProject(root, md.Project)
		if err != nil {
			return path, 0, 0, true, err
		}
		if commits, err = git.AheadOf(path, "origin/"+defaultBranch, branch); err != nil {
			return path, 0, 0, true, err
		}
	}
	entries, err := git.Status(path)
	if err != nil {
		return path, commits, 0, true, err
	}
	for _, e := range sandbox.DropMountTargets(path, entries) {
		if !e.Untracked() {
			modified++
		}
	}
	return path, commits, modified, true, nil
}
