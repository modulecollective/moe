package cli

import (
	"context"
	"encoding/json"
	"flag"
	"io"

	"github.com/modulecollective/moe/internal/conversation"
)

func registerRunReads(g *commandGroup) {
	state := scopedRead("read_state", "Read current project, run, control and question status. Page the results.",
		properties{"project": textProperty, "offset": offsetProperty, "limit": limitProperty(100)}, []string{"offset", "limit"},
		func(ctx context.Context, root string, scope conversation.ReadScope, q stateRequest) (any, error) {
			state, err := conversationReadState(ctx, root, q)
			if err != nil {
				return nil, err
			}
			return struct {
				State        statePageView                  `json:"state"`
				Conversation conversation.CoordinatorStatus `json:"conversation"`
			}{statePage(state), scope.Status()}, nil
		})
	g.Register(&command{Name: "state", Summary: "read current projects, runs, controls and questions",
		Shared: []sharedOperation{state}, Run: jsonReadCommand("run state", func(fs *flag.FlagSet, q *stateRequest) {
			fs.StringVar(&q.Project, "project", "", "registered project ID")
			fs.IntVar(&q.Offset, "offset", 0, "first row")
			fs.IntVar(&q.Limit, "limit", 20, "maximum rows (1..100)")
		}, conversationReadState)})
	g.Register(&command{Name: "context", Summary: "read a project's guidance or source by path",
		Shared: []sharedOperation{sharedRead("read_context", "Read project guidance, intents, canvases, knowledge or source. Paths are relative to the chosen area. Files return original UTF-8 byte chunks.",
			properties{"project": textProperty, "area": enumProperty("bureaucracy", "source"), "path": textProperty, "offset": offsetProperty, "limit": limitProperty(65536)},
			[]string{"project", "area", "path", "offset", "limit"}, conversationReadContext)},
		Run: jsonReadCommand("run context", func(fs *flag.FlagSet, q *contextReadRequest) {
			fs.StringVar(&q.Project, "project", "", "registered project ID")
			fs.StringVar(&q.Area, "area", "bureaucracy", "bureaucracy or source")
			fs.StringVar(&q.Path, "path", ".", "relative path")
			fs.Int64Var(&q.Offset, "offset", 0, "UTF-8 byte offset")
			fs.IntVar(&q.Limit, "limit", 65536, "maximum bytes (1..65536)")
		}, conversationReadContext)})
	g.Register(&command{Name: "journal", Summary: "page original journal entries",
		Shared: []sharedOperation{runOperation(runArgument{fields: runRef.fields, optional: true, exclusive: "project"}, sharedRead("read_journal", "Read original journal entries: all of them, one project's, or one exact run's. Follow the before commit cursor for older entries.",
			properties{"project": textProperty, "before": textProperty, "limit": limitProperty(20)}, []string{"limit"}, conversationReadJournal))},
		Run: jsonReadCommand("run journal", func(fs *flag.FlagSet, q *journalRequest) {
			fs.StringVar(&q.Project, "project", "", "registered project ID")
			fs.StringVar(&q.Run, "run", "", "exact run slug within the project")
			fs.StringVar(&q.Before, "before", "", "exclusive commit cursor")
			fs.IntVar(&q.Limit, "limit", 20, "maximum entries (1..20)")
		}, conversationReadJournal)})
}

func jsonReadCommand[Q, R any](name string, flags func(*flag.FlagSet, *Q), read func(context.Context, string, Q) (R, error)) func([]string, io.Writer, io.Writer) int {
	return func(args []string, stdout, stderr io.Writer) int {
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		fs.SetOutput(stderr)
		var q Q
		flags(fs, &q)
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
		result, err := read(context.Background(), root, q)
		if err == nil {
			encoder := json.NewEncoder(stdout)
			encoder.SetIndent("", "  ")
			err = encoder.Encode(result)
		}
		if err != nil {
			moePrintf(stderr, "%s: %v\n", name, err)
			return 1
		}
		return 0
	}
}
