package cli

import (
	"context"
	"flag"
	"fmt"
	"github.com/modulecollective/moe/internal/conversation"
	"io"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
)

// `moe run list` is the board's run rows as plain text: the read an agent
// or a script takes where `moe ui` refuses a non-terminal stdout. One
// tab-separated line per run, no header, colour or ages, so the output is
// stable to read and to diff. Rows and notes come from the same gather
// moe ui paints, so the list and the board cannot disagree.
func init() {
	g := NewCommandGroup("run", "runs across the bureaucracy")
	g.Register(&Command{Shared: []sharedOperation{runListOperation},
		Name:    "list",
		Summary: "list active runs, one tab-separated line each (--all adds completed)",
		Run:     runRunList,
	})
	registerRunReads(g)
	registerRunDiagnosis(g)
	registerRunAdvance(g)
	RegisterGroup(g)
}

type runListRequest struct {
	Project  string `json:"project"`
	Workflow string `json:"workflow"`
	All      bool   `json:"all"`
}

var runListOperation = sharedRead("", "List active runs, with completed runs included when all is true.",
	properties{"project": textProperty, "workflow": textProperty, "all": conversation.ToolProperty{Type: "boolean"}}, nil, listRuns)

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
	var rows []dash.Row
	for _, bucket := range []dash.Bucket{dash.BucketActiveRuns, dash.BucketCompletedRuns} {
		if bucket == dash.BucketCompletedRuns && !q.All {
			break
		}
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
	all := fs.Bool("all", false, "also list completed runs (merged, closed, promoted)")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe run list [--project <id>] [--workflow <name>] [--all]")
		moePrintln(stderr, "")
		moePrintln(stderr, "One line per run: <project>/<slug> <TAB> <workflow> <TAB> <note>,")
		moePrintln(stderr, "newest first, active runs before completed ones.")
		fs.PrintDefaults()
	}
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
	rows, err := listRuns(context.Background(), root, runListRequest{*project, *workflow, *all})
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	for _, row := range rows {
		fmt.Fprintln(stdout, strings.Join([]string{row.Project + "/" + row.Run, row.Workflow, dash.NoteWithControl(row)}, "\t"))
	}
	return 0
}
