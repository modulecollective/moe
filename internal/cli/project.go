package cli

import (
	"context"
	"flag"
	"io"
	"os"
	"strings"

	"github.com/modulecollective/moe/internal/bureaucracy"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/workspace"
)

func init() {
	g := NewCommandGroup("project", "manage projects")
	g.Register(&Command{CLIOnly: true,
		Name:    "add",
		Summary: "register a project from a remote git URL",
		Run:     runProjectAdd,
	})
	g.Register(&Command{Shared: []sharedOperation{projectListOperation},
		Name:    "list",
		Summary: "list registered projects",
		Run:     runProjectList,
	})
	g.Register(&Command{Shared: []sharedOperation{projectShipOperation},
		Name:    "ship",
		Summary: "read or set how a project's finished runs land (pr/merge)",
		Run:     runProjectShip,
	})
	g.Register(&Command{Shared: []sharedOperation{projectCIRepairLimitOperation},
		Name:    "ci-repair-limit",
		Summary: "read or set the automatic CI repair limit per PR",
		Run:     runProjectCIRepairLimit,
	})
	g.Register(&Command{CLIOnly: true,
		Name:    "remove",
		Summary: "unregister a project by id",
		Run:     runProjectRemove,
	})
	RegisterGroup(g)
}

type projectRequest struct {
	Project string `json:"project"`
}

type projectListResult struct {
	Projects []*project.Metadata `json:"projects"`
	Warnings []string            `json:"warnings,omitempty"`
}

var projectListOperation = sharedRead("", "List registered projects.", properties{}, nil,
	func(_ context.Context, root string, _ struct{}) (projectListResult, error) {
		mds, warnings, err := project.List(root)
		result := projectListResult{Projects: mds}
		for _, w := range warnings {
			result.Warnings = append(result.Warnings, w.ID+": "+w.Err.Error())
		}
		return result, err
	})

var projectShipOperation = sharedRead("", "Read the current ship route for a project.",
	properties{"project": textProperty}, []string{"project"},
	func(_ context.Context, root string, q projectRequest) (project.ShipMode, error) {
		md, err := project.Load(root, q.Project)
		if err != nil {
			return "", err
		}
		return project.ShipOf(md), nil
	})

func runProjectAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("project add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { moePrintln(stderr, "usage: moe project add <repo-url>") }
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	url := fs.Arg(0)

	cwd, err := os.Getwd()
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	root, err := bureaucracy.Find(cwd, os.Getenv)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	var md *project.Metadata
	err = repolock.With(root, repolock.Options{
		Purpose: "project-add",
	}, func() error {
		m, err := project.Register(root, url, project.Options{})
		if err != nil {
			return err
		}
		md = m
		return nil
	})
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintf(stdout, "registered %s (branch %s) at %s\n", md.ID, md.DefaultBranch, md.Submodule)
	return 0
}

func runProjectList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("project list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { moePrintln(stderr, "usage: moe project list") }
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}

	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	mds, warnings, err := project.List(root)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	for _, w := range warnings {
		moePrintf(stderr, "project list: skipping %s: %v\n", w.ID, w.Err)
	}
	if len(mds) == 0 {
		moePrintln(stdout, "(no projects registered)")
		return 0
	}
	for _, md := range mds {
		moePrintf(stdout, "%s\t%s\t%s\t%s\n", md.ID, project.ShipOf(md), md.DefaultBranch, md.Remote)
	}
	return 0
}

// runProjectShip reads with no argument and sets with one. The read is the
// common case: "how does work land here" is asked far more often than it
// is changed — and every bang, kick and heartbeat ride answers to it.
func runProjectShip(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("project ship", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe project ship <id> [pr|merge]")
		moePrintln(stderr, "")
		moePrintln(stderr, "How a finished run lands in this project. Without a route word it")
		moePrintln(stderr, "reports the current one.")
		moePrintln(stderr, "")
		moePrintln(stderr, "  pr     push the branch and open a PR; the run stays `pushed` and")
		moePrintln(stderr, "         keeps its sandbox until the PR merges")
		moePrintln(stderr, "  merge  fast-forward the default branch, delete the remote branch,")
		moePrintln(stderr, "         drop the sandbox (the default for new registrations)")
		moePrintln(stderr, "")
		moePrintln(stderr, "Existing settings stay unchanged; an absent ship field means pr.")
		moePrintln(stderr, "")
		moePrintln(stderr, "Binds every unflagged ship — bare `moe sdlc push`, `!!`, and the")
		moePrintln(stderr, "heartbeat's rides. `--pr` / `--merge` on")
		moePrintln(stderr, "push, and m/p at the chain prompt, override it per ship.")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		fs.Usage()
		return 2
	}
	id := fs.Arg(0)
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	md, err := project.Load(root, id)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if fs.NArg() == 1 {
		moePrintf(stdout, "%s: %s\n", id, project.ShipOf(md))
		return 0
	}
	ship, err := project.ParseShip(fs.Arg(1))
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 2
	}
	// Not the defence either, and the same purchase as the mode copy
	// above: SetShip re-checks under the lock, this one only skips the
	// pull-push for a no-op.
	if project.ShipOf(md) == ship {
		moePrintf(stdout, "%s: %s (unchanged)\n", id, ship)
		return 0
	}
	err = repolock.With(root, repolock.Options{Purpose: "project-ship"}, func() error {
		return project.SetShip(root, id, ship)
	})
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintf(stdout, "%s: %s\n", id, ship)
	return 0
}

func runProjectRemove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("project remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { moePrintln(stderr, "usage: moe project remove <id>") }
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	id := fs.Arg(0)

	cwd, err := os.Getwd()
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	root, err := bureaucracy.Find(cwd, os.Getenv)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	// Refuse if any named workspace still exists under .moe/named/<id>/*.
	// Removing the project would orphan those dirs from the CLI surface
	// — the operator has to clear them first via `moe workspace remove`.
	// Cross-package guard lives in the CLI wrapper so internal/project
	// doesn't grow a dep on internal/workspace just for this check.
	infos, err := workspace.List(root, id)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if len(infos) > 0 {
		names := make([]string, 0, len(infos))
		for _, info := range infos {
			names = append(names, info.Name)
		}
		moePrintf(stderr, "project %s has %d named workspace(s): %s\n",
			id, len(infos), strings.Join(names, ", "))
		moePrintf(stderr, "       remove each with `moe workspace remove %s/<name>` first\n", id)
		return 1
	}
	err = repolock.With(root, repolock.Options{Purpose: "project-remove"}, func() error {
		return project.Unregister(root, id)
	})
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintf(stdout, "unregistered %s\n", id)
	return 0
}

var projectCIRepairLimitOperation = sharedRead("", "Read the automatic CI repair limit per PR for a project.",
	properties{"project": textProperty}, []string{"project"},
	func(_ context.Context, root string, q projectRequest) (int, error) {
		setting, err := project.ReadCIRepairLimit(root, q.Project)
		return setting.Limit, err
	})

func runProjectCIRepairLimit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("project ci-repair-limit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { moePrintln(stderr, "usage: moe project ci-repair-limit <id> [N|reset]") }
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		fs.Usage()
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	id := fs.Arg(0)
	if fs.NArg() == 2 {
		limit, err := project.ParseCIRepairLimit(fs.Arg(1))
		if err != nil {
			moePrintf(stderr, "%v\n", err)
			return 2
		}
		if err := project.SetCIRepairLimit(root, id, limit, ""); err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
	}
	setting, err := project.ReadCIRepairLimit(root, id)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintf(stdout, "%s: %d\n", id, setting.Limit)
	return 0
}
