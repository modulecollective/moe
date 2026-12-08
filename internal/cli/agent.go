package cli

import (
	"flag"
	"io"

	"github.com/modulecollective/moe/internal/overrides"
)

func init() {
	register(&command{CLIOnly: true, Name: "agent", Summary: "show or set the global default agent", Run: runAgent})
}

func runAgent(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe agent [codex|claude|reset]")
		moePrintln(stderr, "Global default; flags, run bindings and MOE_FORCE_AGENT still win.")
		moePrintln(stderr, "reset returns to the current stylesheet.")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	var s overrides.State
	if fs.NArg() == 0 {
		s, err = overrides.Read(root)
	} else {
		desired := fs.Arg(0)
		if desired == "reset" {
			desired = ""
		}
		s, err = overrides.SetAgent(root, desired, nil)
	}
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintln(stdout, s.AgentSummary())
	return 0
}
