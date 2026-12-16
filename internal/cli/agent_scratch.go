package cli

import (
	"io"
	stdsync "sync"

	"github.com/modulecollective/moe/internal/scratch"
)

// allocateAgentScratch makes the private directory one agent
// invocation gets as its TMPDIR. A var so tests can steer where it
// lands.
var allocateAgentScratch = scratch.New

// agentScratchEnv points one agent invocation at its scratch directory.
// Callers append it after the dev-env exports, so it wins over them and
// over the inherited environment. Claude also takes the directory as
// CLAUDE_CODE_TMPDIR, the parent it puts its sandboxed Bash temp under.
func agentScratchEnv(agentName, dir string) []string {
	env := []string{"TMPDIR=" + dir}
	if agentName == "claude" {
		env = append(env, "CLAUDE_CODE_TMPDIR="+dir)
	}
	return env
}

// agentScratchCleanup returns the single cleanup for d: the first call
// removes it and reports a failure on stderr; later calls do nothing.
// A failed removal never changes the turn's result.
func agentScratchCleanup(d *scratch.Dir, stderr io.Writer) func() {
	return stdsync.OnceFunc(func() {
		if err := d.Remove(); err != nil {
			moePrintf(stderr, "%v\n", err)
		}
	})
}
