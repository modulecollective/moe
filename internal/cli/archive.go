package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"github.com/modulecollective/moe/internal/conversation"
)

func init() {
	Register(&Command{Name: "archive", Summary: "read original MoE exchanges from this bureaucracy snapshot", Run: runArchive, Shared: []sharedOperation{archiveSearchOperation, archiveEventOperation}})
}

var archiveSearchOperation = sharedRead("search_history",
	"Find original exchanges by UTC day, turn, message or text. Follow before even when a page has no hits.",
	properties{"before": offsetProperty, "limit": limitProperty(100), "day": textProperty, "turn_id": textProperty, "message_id": textProperty, "text": textProperty},
	[]string{"before", "limit"}, archiveSearch)

var archiveEventOperation = scopedRead("read_history",
	"Read original JSON by turn and event sequence. Follow next as a UTF-8 byte offset until done.",
	properties{"turn_id": textProperty, "sequence": conversation.ToolProperty{Type: "integer", Minimum: 1}, "offset": offsetProperty, "limit": limitProperty(65536)},
	[]string{"turn_id", "sequence", "offset", "limit"},
	func(_ context.Context, _ string, scope conversation.ReadScope, q conversation.EventRequest) (conversation.EventPage, error) {
		return scope.Event(q)
	})

func archiveSearch(_ context.Context, root string, q conversation.SearchRequest) (conversation.SearchPage, error) {
	return (&conversation.Store{Root: root}).Search(q)
}

// Archive reads the caller's committed snapshot, including sparse-omitted
// blobs. It never normalizes to the live primary root or contacts serve.
func runArchive(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("archive", flag.ContinueOnError)
	fs.SetOutput(stderr)
	before := fs.Uint64("before", 0, "exclusive acceptance cursor for the next older search page")
	limit := fs.Int("limit", 20, "search hits or events per page (1..100); original bytes per chunk (1..65536)")
	day := fs.String("date", "", "UTC date YYYY-MM-DD")
	turn := fs.String("turn", "", "exact archived turn ID")
	message := fs.String("message", "", "exact original message or tool-call ID")
	text := fs.String("text", "", "case-insensitive text search (whitespace normalized only for matching)")
	after := fs.Uint64("after", 0, "exclusive original event cursor")
	event := fs.Uint64("event", 0, "retrieve this exact original event as byte chunks")
	offset := fs.Int("offset", 0, "UTF-8 byte offset within an original event")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe archive [--date YYYY-MM-DD] [--turn ID] [--message ID] [--text TEXT] [--before N] [--limit N]")
		moePrintln(stderr, "       moe archive --turn ID --after N [--limit N]")
		moePrintln(stderr, "       moe archive --turn ID --event N [--offset N] [--limit BYTES]")
		moePrintln(stderr, "Read-only JSON from this snapshot. Follow search.before until zero; use a hit's turn ID and event sequence to retrieve originals. No server or model is started.")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	direct := visited["after"] || visited["event"]
	invalid := *limit < 1 || *offset < 0 || (visited["offset"] && *event == 0) || (*event > 0 && visited["after"]) || ((direct || visited["offset"]) && *turn == "") || (direct && (*day != "" || *message != "" || *text != "" || visited["before"])) || (*event == 0 && *limit > 100) || (*event > 0 && *limit > 64<<10) || (visited["event"] && *event == 0)
	if invalid {
		moePrintln(stderr, "archive: incompatible flags or invalid page size/cursor")
		fs.Usage()
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	store := conversation.Store{Root: root}
	var result any
	switch {
	case *event > 0:
		result, err = store.EventChunk(conversation.EventRequest{TurnID: *turn, Sequence: *event, Offset: *offset, Limit: *limit})
	case visited["after"]:
		var original conversation.Turn
		original, err = store.Read(*turn)
		if err == nil {
			if *after > uint64(len(original.Events)) {
				err = conversation.ErrConflict
			} else {
				end := min(int(*after)+*limit, len(original.Events))
				result = struct {
					Reference conversation.Reference `json:"reference"`
					Events    []conversation.Event   `json:"events"`
					More      bool                   `json:"more"`
				}{original.Reference, original.Events[int(*after):end], end < len(original.Events)}
			}
		}
	default:
		result, err = archiveSearch(context.Background(), root, conversation.SearchRequest{Before: *before, Limit: *limit, Day: *day, TurnID: *turn, MessageID: *message, Text: *text})
	}
	if err != nil {
		moePrintf(stderr, "archive: %v\n", err)
		return 1
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(result); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
