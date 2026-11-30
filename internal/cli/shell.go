package cli

import (
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"

	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/workspace"
)

// runShell drops the operator into an interactive shell rooted at a
// run's working tree. The named-workspace shape lives under
// `moe workspace shell <project> <name>` — workspaces aren't
// sdlc-specific, so the verb sits with the rest of the workspace
// admin verbs. Single-operator, no-config-knobs: one verb per shape.
//
// The shell is whatever $SHELL says, defaulting to /bin/sh. Stdin /
// stdout / stderr are wired straight through, so the operator gets
// their normal prompt, history, completion, and signals; the verb
// exits with the shell's exit code.
func runShell(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sdlc shell", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe sdlc shell <project>/<run>")
		moePrintln(stderr, "")
		moePrintln(stderr, "Drops into a shell rooted at the run's working tree (per-run sandbox")
		moePrintln(stderr, "or named workspace, whichever it was opened with). For a shell into")
		moePrintln(stderr, "a named workspace directly, use `moe workspace shell <project>/<name>`.")
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	projectID, runID, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "sdlc shell: %v\n", err)
		return 2
	}

	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	return shellRunWorkspace(root, projectID, runID, stdout, stderr)
}

// shellRunWorkspace resolves the run's workspace path and execs a
// shell there. Refuses missing or terminal runs at the boundary so
// a stale shell call against a closed run doesn't silently land on
// a directory that's about to be removed.
//
// Sources a valid cached dev-env from <tree>/.moe/dev-env.env so the
// operator's manual spot-check sees the same `DATABASE_URL`, `MOE_HOME`,
// etc. the agent saw during code/review/test stages. A stale cache is
// refused with stage-open recovery guidance. A missing cache means
// dev-env hooks never ran for this tree (no code/review/test stage yet,
// or the project ships no dev-env.d/); in that case the shell inherits
// the operator's real env, same as before.
func shellRunWorkspace(root, projectID, runID string, stdout, stderr io.Writer) int {
	return shellRunWorkspaceTarget(root, projectID, runID, "", stdout, stderr)
}

func shellRunWorkspaceTarget(root, projectID, runID, expectedName string, stdout, stderr io.Writer) int {
	release, ok := ownRunForVerb(root, projectID, runID, stderr)
	if !ok {
		return 1
	}
	defer release()
	if err := requireProject(root, projectID); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	md, err := cloneRunState(heldRun(root, projectID, runID), nil)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if md.Status != run.StatusInProgress && md.Status != run.StatusPushed {
		moePrintln(stderr, "shell: run must be in progress or pushed")
		return 1
	}
	if expectedName != "" && md.Workspace != expectedName {
		moePrintln(stderr, "shell: workspace claim and run binding disagree")
		return 1
	}
	if md.Workspace != "" {
		held, err := runHoldsWorkspace(root, md)
		if err != nil || !held {
			moePrintln(stderr, "shell: workspace is not held by this run")
			return 1
		}
	}
	wp, err := resolveRunWorkspacePath(root, md)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	extraEnv, _, stale, staleRevision, err := devEnvInspectCache(root, wp, md)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if stale != nil {
		moePrintf(stderr, "dev-env: cached %s directory %q is stale; reopen a sandbox-backed stage to rebuild it\n", stale.key, stale.path)
		return 1
	}
	if staleRevision {
		if md.Workspace != "" {
			moePrintf(stderr, "dev-env: cached environment predates the holding run's hook revision; run `moe workspace refresh %s/%s`\n", md.Project, md.Workspace)
			return 1
		}
		moePrintln(stderr, "dev-env: cached environment predates this run's hook revision; reopen a sandbox-backed stage to rebuild it")
		return 1
	}
	moePrintf(stdout, "shell in %s (run %s/%s)\n", wp, md.Project, md.ID)
	return execOwnedShell(heldRun(root, projectID, runID), md, wp, mapToEnv(extraEnv), stderr)
}

// shellNamedWorkspace drops into a named workspace without a run. The
// workspace is created lazily on first use; subsequent calls are a
// stat. Doesn't switch branches and doesn't take a claim — the
// workspace is just a directory at this point, and a run that later
// attaches with `--workspace <project>/<name>` is what flips it to "owned."
//
// Sources the workspace's cached dev-env when it is valid. A stale
// cache is refused with workspace-refresh guidance. The unclaimed
// shell-only path doesn't run setup itself (there's no run to bind to
// and no design intent for the workspace to imply env), so the env
// shows up only after some run has already attached to this workspace
// and produced a cache.
func shellNamedWorkspace(root, projectID, name string, stdout, stderr io.Writer) int {
	if err := requireProject(root, projectID); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if err := workspace.ValidateName(name); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	holder, err := workspace.ReadClaim(root, projectID, name)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if holder != nil {
		p, r, err := splitProjectRun(holder.Run)
		if err != nil || p != projectID {
			moePrintln(stderr, "shell: invalid workspace claim")
			return 1
		}
		return shellRunWorkspaceTarget(root, p, r, name, stdout, stderr)
	}
	wp, err := workspace.Ensure(root, projectID, name)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	var extraEnv map[string]string
	var stale *staleDevEnvDir
	var staleRevision bool
	if holder != nil {
		holderProject, holderRun, splitErr := splitProjectRun(holder.Run)
		if splitErr != nil {
			moePrintf(stderr, "workspace: invalid claim run %q: %v\n", holder.Run, splitErr)
			return 1
		}
		md, loadErr := run.Load(root, holderProject, holderRun)
		if loadErr != nil {
			moePrintf(stderr, "%v\n", loadErr)
			return 1
		}
		extraEnv, _, stale, staleRevision, err = devEnvInspectCache(root, wp, md)
	} else {
		extraEnv, _, err = devEnvLoadCache(wp)
		if err == nil {
			stale, err = staleDevEnvWritableDir(extraEnv)
		}
	}
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if staleRevision {
		moePrintf(stderr, "dev-env: cached environment predates the holding run's hook revision; run `moe workspace refresh %s/%s`\n", projectID, name)
		return 1
	}
	if stale != nil {
		moePrintf(stderr, "dev-env: cached %s directory %q is stale; run `moe workspace refresh %s/%s`\n", stale.key, stale.path, projectID, name)
		return 1
	}
	switch {
	case holder != nil:
		moePrintf(stdout, "shell in %s (workspace %q, currently held by run %s)\n", wp, name, holder.Run)
	default:
		moePrintf(stdout, "shell in %s (workspace %q, unclaimed)\n", wp, name)
	}
	return execShell(wp, mapToEnv(extraEnv), stderr)
}

// execShell runs the operator's interactive shell with cwd set to
// dir. $SHELL wins (so the operator gets their configured zsh / bash /
// fish), with /bin/sh as the universal fallback. We pass stdin /
// stdout / stderr straight through so the operator sees their normal
// prompt, completion, and signals; the verb exits with the shell's
// exit code. Returning 1 instead of the actual code on launch failure
// is intentional: any nonzero from the shell process itself is
// preserved.
//
// extraEnv is appended to os.Environ() before the shell launches —
// today's caller threads the cached dev-env vars through so the
// operator's manual spot-check sees the same `DATABASE_URL`,
// `MOE_HOME`, etc. the agent saw. An empty slice falls back to a
// plain inherited env.
func execShell(dir string, extraEnv []string, stderr io.Writer) int {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	cmd := exec.Command(shell)
	cmd.Dir = dir
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	env := os.Environ()
	if len(extraEnv) > 0 {
		env = append(env, extraEnv...)
	}
	cmd.Env = env
	if err := cmd.Run(); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		moePrintf(stderr, "shell: launch %s: %v\n", shell, err)
		return 1
	}
	return 0
}
