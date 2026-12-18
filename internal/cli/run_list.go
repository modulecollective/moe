package cli

import (
	"context"
	"flag"
	"fmt"
	backlogpkg "github.com/modulecollective/moe/internal/backlog"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
)

// `moe run list` is the board's run rows as plain text: the read an agent
// or a script takes. One tab-separated line per run, no header, colour or
// ages, so the output is stable to read and to diff. Rows, their placement
// and notes come from the same gather the web board renders, so the list
// and the board cannot disagree.
func init() {
	g := newCommandGroup("run", "runs across the bureaucracy")
	g.Register(&command{Shared: []sharedOperation{runListOperation},
		Name:    "list",
		Summary: "list docketed, running and backlog runs, one tab-separated line each (--backlog: only the backlog; --all adds completed)",
		Run:     runRunList,
	})
	g.Register(&command{Shared: []sharedOperation{runMoveOperation},
		Name:    "move",
		Summary: "re-home a run nobody has started under a different project",
		Run:     runRunMove,
		argKind: argProjectRun,
	})
	registerRunReads(g)
	registerRunReview(g)
	registerRunDiagnosis(g)
	registerRunAdvance(g)
	registerGroup(g)
}

type runListRequest struct {
	Project  string `json:"project"`
	Workflow string `json:"workflow"`
	All      bool   `json:"all"`
	Backlog  bool   `json:"backlog"`
}

var runListOperation = sharedRead("", "List the top runs (on the docket, running, or waiting for the operator's answer), then the backlog of every other open run in its saved layout order (each row's Group and Subgroup name its heading); only the backlog when backlog is true; completed runs too when all is true.",
	properties{"project": textProperty, "workflow": textProperty, "all": conversation.ToolProperty{Type: "boolean"}, "backlog": conversation.ToolProperty{Type: "boolean"}}, nil, viewed(listRuns, boardRows))

func listRuns(_ context.Context, root string, q runListRequest) ([]dash.Row, error) {
	if q.Project != "" {
		if err := requireProject(root, q.Project); err != nil {
			return nil, err
		}
	}
	snap, err := gatherDashSnapshot(root, time.Now(), dashFilter{ProjectFilter: q.Project, WorkflowFilter: q.Workflow})
	if err != nil {
		return nil, err
	}
	// Without the docket the placement is wrong, so the list refuses.
	if snap.DocketError != nil {
		return nil, snap.DocketError
	}
	buckets := []dash.Bucket{dash.BucketActiveRuns, dash.BucketBacklog}
	switch {
	case q.Backlog:
		buckets = []dash.Bucket{dash.BucketBacklog}
	case q.All:
		buckets = append(buckets, dash.BucketCompletedRuns)
	}
	var rows []dash.Row
	for _, bucket := range buckets {
		for _, row := range snap.Rows {
			if row.Bucket == bucket {
				rows = append(rows, row)
			}
		}
	}
	return rows, nil
}

func runRunList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "list only this project's runs")
	workflow := fs.String("workflow", "", "list only runs of this workflow")
	all := fs.Bool("all", false, "also list completed runs (merged and closed)")
	backlog := fs.Bool("backlog", false, "list only the backlog: open runs off the docket that nothing runs and that ask nothing")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe run list [--project <id>] [--workflow <name>] [--backlog|--all]")
		moePrintln(stderr, "")
		moePrintln(stderr, "One line per run: <rank> <TAB> <project>/<slug> <TAB> <workflow> <TAB> <note>.")
		moePrintln(stderr, "Top runs first: running or asking off the docket (rank -), then the")
		moePrintln(stderr, "docket in order (its rank); then the backlog in its saved order (moe backlog),")
		moePrintln(stderr, "then completed runs (no rank), newest first.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *all && *backlog {
		fs.Usage()
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	rows, err := listRuns(context.Background(), root, runListRequest{*project, *workflow, *all, *backlog})
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if d := backlogpkg.Read(root); d.Err != nil {
		moePrintf(stderr, "%v — the backlog is listed newest first\n", d.Err)
	}
	for _, row := range rows {
		fmt.Fprintln(stdout, strings.Join([]string{rankColumn(row), row.Project + "/" + row.Run, row.Workflow, dash.NoteWithControl(row)}, "\t"))
	}
	return 0
}

// rankColumn is a row's docket rank as `run list` prints it: the number on
// the docket, "-" for a top row off it, empty for every other row.
func rankColumn(r dash.Row) string {
	switch {
	case r.DocketRank > 0:
		return strconv.Itoa(r.DocketRank)
	case r.Bucket == dash.BucketActiveRuns:
		return "-"
	}
	return ""
}
