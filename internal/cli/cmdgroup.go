package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// commandGroup is a top-level verb that dispatches to nested
// subcommands, e.g. `moe sdlc design` or `moe project new`. It owns
// the per-verb usage line and the subcommand dispatch table; nothing
// more. The DAG of stages a workflow walks lives separately in
// workflowDef — commandGroup carries no stage order, no prereqs, no
// dash presence.
//
// Workflows pair a commandGroup (for dispatch) with a workflowDef (for
// the stage ladder); non-workflow verbs like `project` only have a
// commandGroup. See projects/moe/runs/arch-2-workflow-overload-*
// for the design that split these.
type commandGroup struct {
	Name string
	// Summary is a short prefix ("sdlc workflow"); Command() appends
	// the registered verb list, so the top-level one-liner can't
	// drift from the dispatch table.
	Summary string
	// Default, when set, is the subcommand a bare `moe <group>` runs
	// instead of printing usage.
	Default  string
	commands map[string]*command
	// order holds registration order — the source for both the
	// composed summary and printUsage, so the two listings agree.
	order []string
	// sealed flips when registerGroup hands the group to the top-level
	// table; a Register after that would silently miss the composed
	// summary, so it panics instead.
	sealed bool
}

// newCommandGroup constructs an empty group. Callers add subcommands
// with Register and then hand the group to registerGroup.
func newCommandGroup(name, summary string) *commandGroup {
	return &commandGroup{
		Name:     name,
		Summary:  summary,
		commands: map[string]*command{},
	}
}

// Register adds a subcommand to the group's dispatch table. Panics on
// duplicate names, and on registration after registerGroup (the
// composed top-level summary is built at that point — a late verb
// would dispatch fine but never show up in `moe help`).
func (g *commandGroup) Register(c *command) {
	if g.sealed {
		panic("cli: Register after registerGroup on group " + g.Name)
	}
	if _, dup := g.commands[c.Name]; dup {
		panic("cli: duplicate subcommand " + g.Name + " " + c.Name)
	}
	g.commands[c.Name] = c
	g.order = append(g.order, c.Name)
}

// Lookup returns the registered subcommand named sub, or nil if no
// such name was registered. Used by callers (chain prompt, cascade
// dispatch) that need to invoke a stage by name without going
// through the argv dispatcher.
func (g *commandGroup) Lookup(sub string) *command {
	return g.commands[sub]
}

// Command returns the group as a top-level command — same shape as any
// other entry in the cli.commands table. The returned command's Run
// handler expects args positioned after `moe <Name>`. Its Summary is
// the group prefix plus the generated verb list.
func (g *commandGroup) Command() *command {
	return &command{
		Name:    g.Name,
		Summary: g.Summary + ": " + strings.Join(g.visibleNames(), ", "),
		Run:     g.run,
	}
}

// visibleNames returns non-hidden subcommand names in registration
// order. Both the composed top-level summary and the expanded usage
// listing read from here, so they can't disagree.
func (g *commandGroup) visibleNames() []string {
	names := make([]string, 0, len(g.order))
	for _, n := range g.order {
		if g.commands[n].Hidden {
			continue
		}
		names = append(names, n)
	}
	return names
}

func (g *commandGroup) run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		if g.Default != "" {
			return g.commands[g.Default].Run(nil, stdout, stderr)
		}
		g.printUsage(stdout)
		return 0
	}
	name := args[0]
	if name == "-h" || name == "--help" || name == "help" {
		g.printUsage(stdout)
		return 0
	}
	cmd, ok := g.commands[name]
	if !ok {
		moePrintf(stderr, "unknown %s subcommand %q\n", g.Name, name)
		g.printUsage(stderr)
		return 1
	}
	return cmd.Run(args[1:], stdout, stderr)
}

func (g *commandGroup) printUsage(out io.Writer) {
	moePrintf(out, "usage: moe %s <subcommand> [args...]\n", g.Name)
	moePrintln(out, "")
	moePrintln(out, "subcommands:")
	for _, n := range g.visibleNames() {
		moePrintf(out, "  %-14s  %s\n", n, g.commands[n].Summary)
	}
}

var groups = map[string]*commandGroup{}

// registerGroup adds g to the group registry and also adds g.Command()
// to the top-level command table — one call covers both. Panics on
// duplicate names. Seals the group: the composed summary is built
// here, so later Register calls panic. Symmetric with registerWorkflow.
func registerGroup(g *commandGroup) {
	if _, dup := groups[g.Name]; dup {
		panic("cli: duplicate group " + g.Name)
	}
	g.sealed = true
	groups[g.Name] = g
	register(g.Command())
}

// lookupGroup returns the registered group named name. An unknown or
// empty name returns an error listing the known groups so a typo at a
// dispatch site (chain prompt, cascade dispatch) surfaces loudly.
func lookupGroup(name string) (*commandGroup, error) {
	g, ok := groups[name]
	if !ok {
		return nil, fmt.Errorf("group %q not registered (known: %v)", name, groupNames())
	}
	return g, nil
}

func groupNames() []string {
	names := make([]string, 0, len(groups))
	for n := range groups {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
