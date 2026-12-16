package cli

import (
	"io"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	_ "github.com/modulecollective/moe/internal/agent/claude"
)

// rebaseAutoResolveTimeout caps the chain-back agent's wall-time.
// Five minutes is generous — the failure mode this targets
// (submodule pointer bump on main while a session was open, canonical
// main moved forward while a workspace held a branch) is sub-30-seconds
// work; longer timeouts only help genuinely ambiguous conflicts the
// agent probably shouldn't be resolving autonomously anyway.
const rebaseAutoResolveTimeout = 5 * time.Minute

// launchRebaseResolve fires the one-shot agent inside a worktree to
// resolve a stalled rebase. The session-close path (bureaucracy-side
// session worktree) is the only caller today; the workspace verb's
// rebase variant was retired once post-merge reposition folded into
// the push-merge release path. Kept as a function-typed var so future
// callers and tests can swap a stub without spinning a real claude
// subprocess.
var launchRebaseResolve = func(worktreePath, userPrompt string, stdout, stderr io.Writer) error {
	// The chain-back rebase resolver is single-binary by construction
	// (it's a recovery fallback, not a stage turn), so it pins claude
	// rather than reading from any per-run agent setting.
	a, err := agent.Get("claude")
	if err != nil {
		return err
	}
	dir, err := allocateAgentScratch()
	if err != nil {
		return err
	}
	defer agentScratchCleanup(dir, stderr)()
	_, err = a.ExecuteOneShot(agent.OneShotRequest{
		Root:       worktreePath,
		Prompt:     rebaseResolveSystemPrompt,
		UserPrompt: userPrompt,
		ClonePath:  worktreePath,
		Stdout:     stdout,
		Stderr:     stderr,
		Timeout:    rebaseAutoResolveTimeout,
		ExtraEnv:   agentScratchEnv("claude", dir.Path),
	})
	return err
}

const rebaseResolveSystemPrompt = `Complete the current branch's rebase onto local main in the given session worktree. Leave a clean tree for the stage session close to retry.
Preserve the branch's changes and canvas intent in content conflicts. Take main's submodule pointers and incidental bureaucracy changes.
Stay in this worktree and on the current branch. Do not touch remotes, push or force-push, switch or delete branches, bypass hooks or signing (including --no-verify and --no-gpg-sign), perform destructive operations outside the worktree, or remove the worktree.`
