package cli

import (
	"io"

	"github.com/modulecollective/moe/internal/overrides"
)

func runServePause(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		moePrintln(stderr, "usage: moe serve pause|unpause|status")
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	var s overrides.State
	if args[0] == "status" {
		s, err = overrides.Read(root)
	} else {
		s, err = overrides.SetSweepsPaused(root, args[0] == "pause", nil)
	}
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintln(stdout, s.PauseSummary())
	return 0
}
