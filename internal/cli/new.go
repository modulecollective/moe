package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/bureaucracy"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// newRunCommand returns a Command suitable for registering under a
// workflow as its `new` entry point (e.g., `moe sdlc new`,
// `moe chore new`). The workflow name is baked into the closure
// so each facade is a thin wrapper — all the real work (slug
// derivation, collision suffixing, git commit, next-stage hint) lives
// in runNew.
func newRunCommand(workflowName string) *Command {
	return &Command{CLIOnly: true,
		Name:    "new",
		Summary: "open a new run in this workflow",
		Run: func(args []string, stdout, stderr io.Writer) int {
			return runNew(workflowName, args, stdout, stderr)
		},
	}
}

// runNew is the shared creator behind every workflow's `new` facade.
// It loads the bureaucracy root, writes the run, commits it, and prints
// the first stage's invocation so the operator can move straight into
// work. The workflow is baked in via the caller — there is no
// --workflow flag here, because the workflow is implicit in which
// workflow the operator typed (`moe sdlc new` vs `moe chore new`).
//
// The one positional is `<project>/<slug>`: the operator-typed slug,
// which is used as typed. A taken slug fails loud with the next free one
// suggested. `--seed --park` is capture: a run with a brief and nothing
// started, which is what Backlog holds.
func runNew(workflowName string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(workflowName+" new", flag.ContinueOnError)
	fs.SetOutput(stderr)
	// --workspace binds an sdlc run to the named workspace as its working
	// tree (claim taken at first stage attach — sdlc design). The flag
	// parses on every workflow's shared `new` facade and we reject it for
	// the other workflows below before doing any work.
	workspaceName := addWorkspaceFlag(fs, "sdlc only")
	agentOverride := fs.String("agent", "", "agent backend for this run (claude/codex). Explicit values persist to run.json; omitted values resolve at stage time via the global default, the model stylesheet, then claude. $MOE_FORCE_AGENT overrides backend selection")
	// --park, --seed, and the cascade ladder are workflow-generic (they
	// live on the shared new facade, so every workflow gets them).
	// --park opens the run and prints the next-stage hint instead of
	// prompting to ride the chain; --seed pops $EDITOR and opens the run
	// with the edited body as its first-stage seed.
	//
	// --ship / --chain are the same consent ladder the stage verbs
	// carry, mapping to `!!` / `!!!`. Opening a run and riding it is one
	// intent an operator has in one breath — "open this and ride the
	// chain" — and the flag path used to stop at `!!`, so that intent
	// wasn't sayable in one command even though the interactive open
	// prompt has always offered the whole ladder.
	//
	// --seed composes with any tail; --park and the cascade flags are
	// opposite tails (mutually exclusive), and the cascade flags are
	// mutually exclusive with each other.
	park := fs.Bool("park", false, "open the run and stop: print the next-stage hint instead of prompting to run it")
	seed := fs.Bool("seed", false, "pop $EDITOR on a stub and open the run with the edited body as its first-stage seed")
	ship := fs.Bool("ship", false, "open the run and cascade every stage headless to the ship (the flag twin of !! at the chain prompt; mutually exclusive with --park)")
	fs.Usage = func() {
		if workflowName == sdlcWorkflow {
			moePrintf(stderr, "usage: moe %s new [--workspace <project>/<name>] [--agent <name>] [--seed] [--park|--ship] <project>/<slug>\n", workflowName)
			fs.PrintDefaults()
		} else {
			moePrintf(stderr, "usage: moe %s new [--agent <name>] [--seed] [--park] <project>/<slug>\n", workflowName)
			public := flag.NewFlagSet(fs.Name(), flag.ContinueOnError)
			public.SetOutput(stderr)
			fs.VisitAll(func(f *flag.Flag) {
				if f.Name != "workspace" && f.Name != "ship" {
					public.Var(f.Value, f.Name, f.Usage)
					public.Lookup(f.Name).DefValue = f.DefValue
				}
			})
			public.PrintDefaults()
		}
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	cascade := ""
	if *ship {
		cascade = "!!"
	}
	// Preflight the mint tail before the open commit: --park/--ship are
	// opposite tails, and --ship hands off to the same cascade path the
	// `!!` chain answer takes — a workflow that doesn't cascade
	// (no dispatcher, perpetual, or machine-paced) can't ship. Every
	// workflow ships one today, but the `new` facade is generic — refuse
	// at flag-parse time rather than minting a run we then can't ship.
	if code := preflightMintTail(workflowName+" new", workflowName, *park, cascade, stderr); code != 0 {
		return code
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	if *workspaceName != "" && workflowName != sdlcWorkflow {
		moePrintf(stderr, "--workspace: only sdlc accepts --workspace today\n")
		return 2
	}
	// Validate --agent against the registry up-front so a typo surfaces
	// at run open rather than at first stage turn. Empty (the steady
	// state) skips validation — resolveAgentName fills it in later.
	if *agentOverride != "" {
		if _, err := agent.Get(*agentOverride); err != nil {
			moePrintf(stderr, "%v\n", err)
			return 2
		}
	}

	project, slug, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "%s new: %v\n", workflowName, err)
		return 2
	}
	if canonical := run.Slugify(slug); canonical != slug {
		moePrintf(stderr, "%s new: slug must match [a-z0-9-]+ (lowercase kebab), got %q\n", workflowName, slug)
		return 2
	}

	// Sanity check against the workflow registry. The facade's caller
	// supplies a compile-time constant, so this should never fail in
	// practice — but if a workflow's `new` slot gets wired up before
	// the workflow itself is registered (e.g., init-order bug), we
	// catch it before writing state to disk.
	wf, err := LookupWorkflow(workflowName)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}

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

	if *workspaceName != "" {
		name, code := checkWorkspaceBinding(root, project, *workspaceName, "", stderr)
		if code != 0 {
			return code
		}
		*workspaceName = name
	}

	openOpts := run.Options{
		ID:        slug,
		Workflow:  workflowName,
		Workspace: *workspaceName,
		Agent:     *agentOverride,
	}
	// seedTmpPath is non-empty once --seed's editor capture has left a
	// tempfile worth preserving; keepSeedTmp defers its cleanup so a
	// late runopen.Open failure keeps the operator's typed seed.
	var seedTmpPath string
	keepSeedTmp := false
	if *seed {
		code := seedFirstStage(root, wf, project, slug, &openOpts, &seedTmpPath, stderr)
		if code != 0 {
			return code
		}
		defer func() {
			if !keepSeedTmp {
				os.RemoveAll(filepath.Dir(seedTmpPath))
			}
		}()
	}
	md, err := runopen.Open(root, project, openOpts)
	if err != nil {
		if seedTmpPath != "" {
			keepSeedTmp = true
			moePrintf(stderr, "%s new: %v\n", workflowName, err)
			moePrintf(stderr, "%s new: your edited seed is preserved at %s\n", workflowName, seedTmpPath)
			return 1
		}
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintf(stdout, "opened run %s/%s\n", md.Project, md.ID)

	// The shared mint tail: --park prints the next-stage hint and stops,
	// --ship cascades headless to the ship (`!!` from the first pending
	// stage), neither offers the standard chain prompt where the operator
	// picks `!<stage>` / `!!` / `!!!` after seeing the seeded canvas.
	return mintTail(root, md, *park, cascade, stdout, stderr)
}

// seedFirstStage runs --seed's editor capture and, on success, wires the
// edited body into opts.SeedDocs under the workflow's first stage. It
// gates on an editor being configured, pre-flights the slug so a
// collision fails before the editor pops (not after the operator types
// into a tempfile we'd throw away), pops $EDITOR on a `# slug` stub, and
// refuses to mint anything when the operator leaves the stub unchanged.
//
// *tmpPath is set to the capture tempfile so the caller can preserve it
// (and name its path) if the later open commit fails — the multi-minute
// editor window makes the typed seed the recoverable asset. On every
// failure seedFirstStage resolves within itself (prints the cause;
// preserves the tempfile on an editor/read failure, cleans it up on an
// unchanged-stub abort) and returns a nonzero exit code; the caller just
// bubbles it up.
//
// An unchanged stub mints nothing: a run that is only a heading is an
// accidental Backlog row that needs an explicit close.
func seedFirstStage(root string, wf *Workflow, project, slug string, opts *run.Options, tmpPath *string, stderr io.Writer) int {
	if os.Getenv("VISUAL") == "" && os.Getenv("EDITOR") == "" {
		moePrintf(stderr, "%s new: set $EDITOR or $VISUAL — --seed needs an editor\n", wf.Name)
		return 1
	}
	stages := wf.Stages()
	if len(stages) == 0 {
		moePrintf(stderr, "%s new: workflow %q has no stages to seed\n", wf.Name, wf.Name)
		return 1
	}
	// Pre-flight the slug before the editor pop. run.New re-checks inside
	// the lock and is the authority on collisions; this refuses the
	// obvious case up front. Match run.New's wording so the operator sees
	// the same error regardless of which gate caught it.
	if taken, err := run.SlugTaken(root, project, slug); err != nil {
		moePrintf(stderr, "%s new: %v\n", wf.Name, err)
		return 1
	} else if taken {
		suggestion, serr := run.NextFreeID(root, project, slug)
		if serr != nil {
			moePrintf(stderr, "%s new: %v\n", wf.Name, serr)
			return 1
		}
		moePrintf(stderr,
			"%s new: slug %q in project %s is already used (existing run or prior history); try %q or pick a different name\n",
			wf.Name, slug, project, suggestion)
		return 1
	}
	stub := fmt.Sprintf("# %s\n", slug)
	body, tp, code := captureEditorBody("moe-"+wf.Name+"-seed-", stub, stderr)
	*tmpPath = tp
	if code != 0 {
		if tp != "" {
			moePrintf(stderr, "%s new: your edited seed is preserved at %s\n", wf.Name, tp)
		}
		return code
	}
	if strings.TrimSpace(body) == "" || strings.TrimSpace(body) == strings.TrimSpace(stub) {
		os.RemoveAll(filepath.Dir(tp))
		*tmpPath = ""
		moePrintf(stderr, "%s new: aborting: seed unchanged\n", wf.Name)
		return 1
	}
	opts.SeedDocs = map[string]string{stages[0]: body}
	return 0
}
