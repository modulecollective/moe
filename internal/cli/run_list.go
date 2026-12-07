package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
)

// `moe run list` is the board's run rows as plain text: the read an agent
// or a script takes. One tab-separated line per run, no header, colour or
// ages, so the output is stable to read and to diff. Rows and notes come
// from the same gather the web board renders, so the list and the board
// cannot disagree.
func init() {
	g := NewCommandGroup("run", "runs across the bureaucracy")
	g.Register(&Command{Shared: []sharedOperation{runListOperation},
		Name:    "list",
		Summary: "list active and backlog runs, one tab-separated line each (--backlog: only the backlog; --all adds completed)",
		Run:     runRunList,
	})
	g.Register(&Command{Shared: []sharedOperation{runMoveOperation},
		Name:    "move",
		Summary: "re-home a run nobody has started under a different project",
		Run:     runRunMove,
		argKind: argProjectRun,
	})
	registerRunReads(g)
	registerRunReview(g)
	registerRunDiagnosis(g)
	registerRunAdvance(g)
	RegisterGroup(g)
}

type runListRequest struct {
	Project  string `json:"project"`
	Workflow string `json:"workflow"`
	All      bool   `json:"all"`
	Backlog  bool   `json:"backlog"`
}

var runListOperation = sharedRead("", "List active runs, then the backlog of runs nobody has started; only the backlog when backlog is true; completed runs too when all is true.",
	properties{"project": textProperty, "workflow": textProperty, "all": conversation.ToolProperty{Type: "boolean"}, "backlog": conversation.ToolProperty{Type: "boolean"}}, nil, listRuns)

func listRuns(_ context.Context, root string, q runListRequest) ([]dash.Row, error) {
	if q.Project != "" {
		if err := requireProject(root, q.Project); err != nil {
			return nil, err
		}
	}
	snap, err := GatherDashSnapshot(root, time.Now(), DashFilter{ProjectFilter: q.Project, WorkflowFilter: q.Workflow})
	if err != nil {
		return nil, err
	}
	// A docketed run is the machine's work, not the Backlog's: it lists
	// with the active runs, as the board shows it on its Docket entry.
	doc, err := docket.Read(root)
	if err != nil {
		return nil, err
	}
	for i, row := range snap.Rows {
		if row.Bucket == dash.BucketBacklog && docket.IndexOf(doc.Entries, row.Project+"/"+row.Run) >= 0 {
			snap.Rows[i].Bucket = dash.BucketActiveRuns
		}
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
	backlog := fs.Bool("backlog", false, "list only the backlog: runs nobody has started")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe run list [--project <id>] [--workflow <name>] [--backlog|--all]")
		moePrintln(stderr, "")
		moePrintln(stderr, "One line per run: <project>/<slug> <TAB> <workflow> <TAB> <note>,")
		moePrintln(stderr, "newest first: active runs, then the backlog, then completed ones.")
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
	for _, row := range rows {
		fmt.Fprintln(stdout, strings.Join([]string{row.Project + "/" + row.Run, row.Workflow, dash.NoteWithControl(row)}, "\t"))
	}
	return 0
}
