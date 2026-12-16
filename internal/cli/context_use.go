package cli

import (
	"context"
	"flag"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/contextuse"
)

// `moe context-use` is the text rendering of internal/contextuse: does
// the steering a project writes (twin, lore, knowledge, intents) reach
// its agents, and what does nobody open. A hygiene report for the
// operator and the 90-day context-use-audit chore.

func init() {
	register(&command{Shared: []sharedOperation{contextUseOperation},
		Name:    "context-use",
		Summary: "report which twin, lore, knowledge and intent files stage agents read",
		Run:     runContextUse,
	})
}

const defaultContextWindow = "90d"

type contextUseRequest struct {
	Project string `json:"project"`
	Since   string `json:"since"`
	View    string `json:"view"`
}

var contextUseOperation = sharedRead("", "Read recorded stage use of twin, lore, knowledge and intent context. since defaults to 90d. View may be hygiene, by-backend or sessions.",
	properties{"project": textProperty, "since": textProperty, "view": enumProperty("hygiene", "by-backend", "sessions")}, nil, viewed(readContextUse, contextUseOf))

type contextUseReport struct {
	View      string                    `json:"view"`
	Sessions  []contextuse.Session      `json:"sessions,omitempty"`
	Backend   *contextuse.BackendReport `json:"by_backend,omitempty"`
	Inventory *contextuse.Inventory     `json:"inventory,omitempty"`
	Projects  []string                  `json:"projects,omitempty"`
	Warnings  string                    `json:"warnings,omitempty"`
}

func readContextUse(_ context.Context, root string, q contextUseRequest) (contextUseReport, error) {
	if q.Since == "" {
		q.Since = defaultContextWindow
	}
	window, err := chore.ParseDuration(q.Since)
	if err != nil {
		return contextUseReport{}, err
	}
	var warn strings.Builder
	report, err := gatherContextUse(root, q.Project, window, q.View, &warn)
	report.Warnings = warn.String()
	return report, err
}

func runContextUse(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("context-use", flag.ContinueOnError)
	fs.SetOutput(stderr)
	projectF := fs.String("project", "", "limit to one project")
	sinceF := fs.String("since", defaultContextWindow, "only count stages whose last turn is within this window (e.g. 30d, 24h)")
	byBackendF := fs.Bool("by-backend", false, "adoption by backend and month, with named path misses")
	sessionsF := fs.Bool("sessions", false, "one JSON line per session, for hand review")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe context-use [--project <id>] [--since <dur>] [--by-backend | --sessions]")
		moePrintln(stderr, "")
		moePrintln(stderr, "Reads every mirrored stage transcript and reports which context agents")
		moePrintln(stderr, "read: the twin, lore entries, the knowledge index and topics, intents,")
		moePrintln(stderr, "other runs. The default view leads with what nobody read and whether")
		moePrintln(stderr, "the twin fits through the codex result cap. Lore is bureaucracy-wide,")
		moePrintln(stderr, "so its counts only cover every reader without --project.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *byBackendF && *sessionsF {
		fs.Usage()
		return 2
	}
	window, err := chore.ParseDuration(*sinceF)
	if err != nil {
		moePrintf(stderr, "moe context-use: --since %q: %v\n", *sinceF, err)
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	view := "hygiene"
	if *sessionsF {
		view = "sessions"
	} else if *byBackendF {
		view = "by-backend"
	}
	report, err := gatherContextUse(root, *projectF, window, view, stderr)
	if err != nil {
		moePrintf(stderr, "moe context-use: %v\n", err)
		return 1
	}
	switch {
	case view == "by-backend" && report.Backend.Sessions == 0, view == "hygiene" && len(report.Sessions) == 0:
		moePrintln(stdout, "No stage transcripts in the window.")
	case view == "sessions":
		if err := contextuse.RenderSessions(stdout, report.Sessions); err != nil {
			moePrintf(stderr, "moe context-use: %v\n", err)
			return 1
		}
	case view == "by-backend":
		contextuse.RenderByBackend(stdout, *report.Backend)
	default:
		contextuse.RenderHygiene(stdout, report.Sessions, *report.Inventory, report.Projects)
	}
	return 0
}

func gatherContextUse(root, project string, window time.Duration, view string, warnings io.Writer) (contextUseReport, error) {
	var result contextUseReport
	if project != "" {
		if err := requireProject(root, project); err != nil {
			return result, err
		}
	}
	sessions, err := contextuse.Gather(root, contextuse.Filter{Project: project, Cutoff: time.Now().Add(-window)}, warnings)
	if err != nil {
		return result, err
	}
	if view == "" {
		view = "hygiene"
	}
	result.View = view
	switch view {
	case "by-backend":
		backend := contextuse.ByBackend(sessions)
		result.Backend = &backend
	case "sessions":
		result.Sessions = sessions
	case "hygiene":
		result.Sessions = sessions
		if project != "" {
			result.Projects = []string{project}
		} else {
			for _, session := range sessions {
				result.Projects = append(result.Projects, session.Project)
			}
			slices.Sort(result.Projects)
			result.Projects = slices.Compact(result.Projects)
		}
		inventory := contextuse.ReadInventory(root, result.Projects)
		result.Inventory = &inventory
	}
	return result, nil
}
