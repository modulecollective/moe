// Package cli — the operator's input channel to a run.
//
// One noun: the entry. The operator pushes prose at a run with
// `moe input add`; a run parked at a spent review asks for prose, and the
// next note fills it in. `moe input list` shows both halves of what is
// still in flight. The record and its grammar live in
// internal/input; this file is the operator's door to it, plus the
// prompt section that delivers entries.
//
// Nothing here holds anything. Writing an entry starts nothing and stops
// nothing: it writes one journal commit. A note newer than a run's gate
// park releases the park, so an armed serve's next tick rides the run
// again if it is on the docket.
package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
)

func init() {
	g := newCommandGroup("input", "prose the operator and a run's agents exchange")
	g.Register(&command{
		Name:    "add",
		Summary: "give a run input for its next agent turn; answers it when it is waiting for input",
		Run:     runInputAdd,
		Shared: []sharedOperation{sharedRunInput("note_run", "Give a run input for its next turn; when it is waiting for input, this answers it. "+
			"With at it is instead a comment on those lines, saved and held until send_comments: <stage>[/<file>]:<start>[-<end>] for canvas lines, "+
			"code:<path>:<start>[-<end>] for lines of the run's file in its committed diff, base:<path>:<start>[-<end>] for lines of any file at the run's merge base, "+
			"code:<path> or base:<path> for the file as a whole.")},
		argKind: argProjectRun,
	})
	g.Register(&command{
		Name:    "send",
		Summary: "send a run's saved canvas comments to its agent",
		Run:     runInputSend,
		Shared:  []sharedOperation{sendCommentsOperation},
		argKind: argProjectRun,
	})
	g.Register(&command{
		Name:    "wait",
		Summary: "block until a run has operator input for a live session, then hand it over (hook)",
		Run:     runInputWait,
		Hidden:  true,
	})
	g.Register(&command{Shared: []sharedOperation{inputListOperation},
		Name:    "list",
		Summary: "show runs waiting for input, then unread input, oldest first",
		Run:     runInputList,
	})
	registerGroup(g)
}

func runInputAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("input add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	atSpec := fs.String("at", "", "comment on canvas lines, <stage>[/<file>]:<start>[-<end>], or on the run's diff, code:<path>[:<start>[-<end>]] or base:<path>[:<start>[-<end>]]; without lines, the whole file")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe input add <project>/<run> [--at <address>] [text ...]")
		moePrintln(stderr, "")
		moePrintln(stderr, "Gives the run input. With no text arguments the input is read from")
		moePrintln(stderr, "stdin, so a paragraph can be piped or heredoc'd. The run's next")
		moePrintln(stderr, "successful agent turn receives it verbatim in its prompt, once. When the")
		moePrintln(stderr, "run is waiting for input, this answers its question.")
		moePrintln(stderr, "")
		moePrintln(stderr, "With --at the text is a comment on those lines, quoted from the source:")
		moePrintln(stderr, "<stage>[/<file>]:<start>[-<end>] for a stage's canvas,")
		moePrintln(stderr, "code:<path>:<start>[-<end>] for the run's file in its committed diff,")
		moePrintln(stderr, "base:<path>:<start>[-<end>] for any file at the run's merge base; code:<path> or")
		moePrintln(stderr, "base:<path> for the file as a whole, a picture or other binary included.")
		moePrintln(stderr, "A comment is saved and held: nothing reaches the agent until")
		moePrintln(stderr, "`moe input send <project>/<run>`.")
		moePrintln(stderr, "")
		moePrintln(stderr, "Starts nothing: the input is available to the next agent turn. On a run")
		moePrintln(stderr, "parked at a gate it releases the park, so an armed serve rides the run")
		moePrintln(stderr, "again if it is on the docket (`moe docket add <project>/<run>`).")
	}
	var at *input.At
	return inputWrite(fs, args, stdout, stderr, "input add",
		func(root, projectID, runID, text string) (input.Entry, error) {
			if *atSpec == "" {
				return input.Add(root, projectID, runID, text)
			}
			var err error
			if at, err = canvasCommentAt(root, projectID, runID, *atSpec); err != nil {
				return input.Entry{}, err
			}
			return input.AddWithOrigin(root, projectID, runID, text, nil, at)
		},
		func(projectID, runID string, e input.Entry) string {
			if e.IsComment() {
				out := fmt.Sprintf("comment saved on %s/%s#%d at %s %s (held; moe input send %s/%s)\n",
					projectID, runID, e.ID, e.Anchor.Address(), e.Anchor.Version(), projectID, runID)
				if at != nil && at.PinErr != nil {
					out += fmt.Sprintf("warning: the diff it was made on is not pinned (%v); its stored hunk keeps the context\n", at.PinErr)
				}
				return out
			}
			if e.IsPing() {
				return fmt.Sprintf("answered %s/%s#%d — %s\n", projectID, runID, e.ID, e.Question)
			}
			return fmt.Sprintf("input on %s/%s#%d\n", projectID, runID, e.ID)
		})
}

// canvasCommentAt parses an `--at` address and binds it to the pages'
// routing, so the writer reads a canvas, or the run's diff, where the
// board does.
func canvasCommentAt(root, projectID, runID, spec string) (*input.At, error) {
	at, err := input.ParseAt(spec)
	if err != nil {
		return nil, err
	}
	at.Locate = canvasLocator(root, projectID, runID)
	at.Source = func() (rundiff.Source, error) { return runSource(root, projectID, runID) }
	return &at, nil
}

// runSource is where a run's diff is read: its source tree (the per-run
// clone or its named workspace), its branch, the project's default
// branch and its canonical repository, where the run's review is pinned.
func runSource(root, projectID, runID string) (rundiff.Source, error) {
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		return rundiff.Source{}, err
	}
	p, err := project.Load(root, projectID)
	if err != nil {
		return rundiff.Source{}, err
	}
	src := rundiff.Source{Branch: branchPrefix + runID, Default: p.DefaultBranch,
		Canonical: filepath.Join(root, project.SubmoduleDir(projectID))}
	if dir, err := resolveRunWorkspacePath(root, md); err == nil {
		src.Dir = dir
	}
	return src, nil
}

// canvasLocator is locateCanvas for one run, as input.At takes it.
func canvasLocator(root, projectID, runID string) func(string) (string, error) {
	return func(stage string) (string, error) {
		md, err := run.Load(root, projectID, runID)
		if err != nil {
			return "", err
		}
		location, err := locateCanvas(root, md.Workflow, projectID, runID, stage)
		if err != nil {
			return "", err
		}
		return location.checkout, nil
	}
}

type sendCommentsRequest struct {
	Project string `json:"project"`
	Run     string `json:"run"`
}

var sendCommentsOperation = sharedMutation("send_comments",
	"Send every saved, held canvas comment on a run to its agent. Nothing held is a no-op.",
	properties{"project": textProperty, "run": textProperty}, []string{"project", "run"},
	func(q sendCommentsRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
	func(ctx context.Context, root string, q sendCommentsRequest, _ conversation.Action, _ *actionorigin.Origin, reconcile bool) (conversation.ActionResult, error) {
		if err := ctx.Err(); err != nil {
			return conversation.ActionResult{}, err
		}
		ref := q.Project + "/" + q.Run
		if reconcile {
			// Send is idempotent: a replay finds nothing held and commits nothing.
			return conversation.ActionResult{State: "sent", Reference: ref}, nil
		}
		if err := project.CheckTarget(root, q.Project); err != nil {
			return conversation.ActionResult{}, err
		}
		ids, err := input.Send(root, q.Project, q.Run)
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if len(ids) == 0 {
			return conversation.ActionResult{State: "nothing held", Reference: ref}, nil
		}
		return conversation.ActionResult{State: "sent", Reference: fmt.Sprintf("%s#%s", ref, joinInts(ids))}, nil
	})

func runInputSend(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("input send", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe input send <project>/<run>")
		moePrintln(stderr, "")
		moePrintln(stderr, "Sends every saved canvas comment on the run to its agent, in one act.")
		moePrintln(stderr, "From then they are ordinary input: the next turn receives them, a live")
		moePrintln(stderr, "interactive session is handed them, and a gate park is released.")
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	projectID, runID, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "input send: %v\n", err)
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	if err := requireProject(root, projectID); err != nil {
		moePrintf(stderr, "input send: %v\n", err)
		return 1
	}
	ids, err := input.Send(root, projectID, runID)
	if err != nil {
		moePrintf(stderr, "input send: %v\n", err)
		return 1
	}
	if len(ids) == 0 {
		moePrintf(stdout, "input send: nothing held on %s/%s\n", projectID, runID)
		return 0
	}
	moePrintf(stdout, "sent %s/%s#%s\n", projectID, runID, joinInts(ids))
	return 0
}

func joinInts(ids []int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, ",")
}

// inputWrite is `add`'s body: the argument shape, the stdin fallback and
// the refusal reporting.
func inputWrite(fs *flag.FlagSet, args []string, stdout, stderr io.Writer, verb string,
	write func(root, projectID, runID, text string) (input.Entry, error),
	confirm func(projectID, runID string, e input.Entry) string,
) int {
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fs.Usage()
		return 2
	}
	projectID, runID, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return 2
	}
	text := strings.Join(fs.Args()[1:], " ")
	if strings.TrimSpace(text) == "" {
		// No text on the line means the prose is on stdin — the phone
		// path's terminal equivalent, and the only way to write more than
		// a sentence without fighting the shell's quoting.
		body, err := io.ReadAll(os.Stdin)
		if err != nil {
			moePrintf(stderr, "%s: read stdin: %v\n", verb, err)
			return 1
		}
		text = string(body)
	}
	if strings.TrimSpace(text) == "" {
		moePrintf(stderr, "%s: nothing to write — pass text or pipe it on stdin\n", verb)
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	if err := requireProject(root, projectID); err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return 1
	}
	e, err := write(root, projectID, runID, text)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return 1
	}
	moePrintf(stdout, "%s", confirm(projectID, runID, e))
	return 0
}

type inputListResult struct {
	Questions []input.Waiting `json:"questions"`
	Pending   []input.Waiting `json:"pending"`
	Warnings  []string        `json:"warnings,omitempty"`
}

var inputListOperation = sharedRead("", "List runs waiting for input with their exact questions, then unread input, oldest first.",
	properties{"project": textProperty}, nil, readInputs)

func readInputs(_ context.Context, root string, q projectRequest) (inputListResult, error) {
	if q.Project != "" {
		if err := requireProject(root, q.Project); err != nil {
			return inputListResult{}, err
		}
	}
	waiting, errs := input.Scan(root, q.Project)
	var result inputListResult
	for _, err := range errs {
		result.Warnings = append(result.Warnings, err.Error())
	}
	result.Questions, result.Pending = partitionWaiting(waiting)
	return result, nil
}

func runInputList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("input list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe input list [project]")
		moePrintln(stderr, "")
		moePrintln(stderr, "Two lists, oldest first: runs waiting for your input, then input already")
		moePrintln(stderr, "given that no turn has picked up yet.")
		moePrintln(stderr, "Neither holds anything — a run waiting for input still runs, on the")
		moePrintln(stderr, "agent's best judgment.")
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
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
	result, err := readInputs(context.Background(), root, projectRequest{Project: fs.Arg(0)})
	if err != nil {
		moePrintf(stderr, "input list: %v\n", err)
		return 1
	}
	for _, warning := range result.Warnings {
		moePrintf(stderr, "input list: %s\n", warning)
	}
	open, pending := result.Questions, result.Pending
	if len(open) == 0 && len(pending) == 0 {
		moePrintln(stdout, "input: nothing waiting")
		return 0
	}

	if len(open) > 0 {
		moePrintln(stdout, "waiting for input:")
		for _, w := range open {
			moePrintf(stdout, "  %s/%s — %s\n", w.Project, w.Run, w.Entry.Question)
			moePrintf(stdout, "    moe input add %s/%s <text>\n", w.Project, w.Run)
		}
	}
	if len(pending) > 0 {
		if len(open) > 0 {
			moePrintln(stdout, "")
		}
		moePrintln(stdout, "unread input:")
		for _, w := range pending {
			moePrintf(stdout, "  %s/%s — %s\n", w.Project, w.Run, w.Entry.FirstLine())
		}
	}
	return 0
}

// partitionWaiting splits a Scan into the half that needs the operator
// and the half that needs a turn. Both surfaces that list the record —
// the CLI above and the web queue — want exactly this cut, and both want
// Scan's ordering preserved within each half.
func partitionWaiting(waiting []input.Waiting) (open, pending []input.Waiting) {
	for _, w := range waiting {
		if w.Entry.Open() {
			open = append(open, w)
		} else {
			pending = append(pending, w)
		}
	}
	return open, pending
}

// operatorInputSection is the `## Operator input` block a stage prompt
// carries when the run has anything live: every pending entry verbatim,
// plus an open ping's standing "no reply yet" line.
//
// The snapshot identifies the pending entries this prompt rendered for
// delivery stamping. An open question is tracked separately and never
// counts as delivered input.
//
// An answered ping renders as the question/answer pair rather than the
// answer alone — "B" is cryptic where "asked: which policy? — B" is
// exact.
//
// It is context, not permission. A stage reading the operator's
// direction learns what to build; it does not learn that it may go back
// and rewrite an upstream canvas to match. The block says so, because
// the alternative is a build stage helpfully re-deciding a design.
//
// Returns "" for the overwhelming majority of runs, which have no record
// at all.
func operatorInputSection(root string, md *run.Metadata) (string, stagePromptInput) {
	f, err := input.Load(root, md.Project, md.ID)
	if err != nil {
		return "", stagePromptInput{}
	}
	pending := f.Pending()
	openPing, hasOpen := f.OpenPing()
	if len(pending) == 0 && !hasOpen {
		return "", stagePromptInput{}
	}

	var b strings.Builder
	b.WriteString("## Operator input\n\n")
	ids := make([]int, 0, len(pending))
	if len(pending) > 0 {
		writeOperatorInput(&b, root, md, pending)
		for _, e := range pending {
			ids = append(ids, e.ID)
		}
	}
	if hasOpen {
		if len(pending) > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "This run asked the operator: %s\n", openPing.Question)
		b.WriteString("No reply yet. Proceed on your best judgment and note the call you made\n")
		b.WriteString("on the canvas — nothing is waiting on this.\n")
	}
	return b.String(), stagePromptInput{deliveredIDs: ids, openQuestion: openPing}
}

// writeOperatorInput writes the standing paragraph and each pending
// entry. It is the block a stage prompt carries and the text a live
// interactive session is handed, so both read the same.
//
// A comment carries its address — the entry id, the canvas path inside
// the run or the code path inside the source tree, the lines and the
// version — and the quoted passage, and the paragraph names the reply
// file, since a reply is addressed by that id.
//
// root is the checkout the agent works in; the reply file is named
// absolute beneath it, as the followups file is.
func writeOperatorInput(b *strings.Builder, root string, md *run.Metadata, pending []input.Entry) {
	b.WriteString("The operator pushed this at the run. Act on it where it bears on this\n")
	b.WriteString("stage, and fold anything durable into your canvas — the canvas is what\n")
	b.WriteString("downstream stages read, and you are the only turn that receives this.\n")
	b.WriteString("It is direction for the work ahead of you, not licence to rewrite an\n")
	b.WriteString("earlier canvas to match it.\n\n")
	comments := false
	for _, e := range pending {
		switch {
		case e.IsComment() && e.Anchor.IsCode():
			comments = true
			a := e.Anchor
			where := "code"
			if a.Side == rundiff.Base {
				where = "code (base)"
			}
			fmt.Fprintf(b, "- #%d %s `%s` %s at %s:\n", e.ID, where, a.Path, a.Lines(), a.Version())
			if !a.IsWholeFile() {
				for _, line := range strings.Split(a.Quote, "\n") {
					fmt.Fprintf(b, "  > %s\n", line)
				}
			}
			fmt.Fprintf(b, "  %s\n", indentContinuation(e.Text))
		case e.IsComment():
			comments = true
			a := e.Anchor
			rel, err := filepath.Rel(run.Dir(md.Project, md.ID), a.CanvasPath(md.Project, md.ID))
			if err != nil {
				rel = a.CanvasPath(md.Project, md.ID)
			}
			fmt.Fprintf(b, "- #%d %s `%s` %s at %s:\n", e.ID, a.Stage, filepath.ToSlash(rel), a.Lines(), a.Version())
			for _, line := range strings.Split(a.Quote, "\n") {
				fmt.Fprintf(b, "  > %s\n", line)
			}
			fmt.Fprintf(b, "  %s\n", indentContinuation(e.Text))
		case e.IsPing():
			fmt.Fprintf(b, "- asked: %s\n  answer: %s\n", e.Question, indentContinuation(e.Text))
		default:
			fmt.Fprintf(b, "- %s\n", indentContinuation(e.Text))
		}
	}
	if comments {
		fmt.Fprintf(b, "\nThe #-numbered entries are comments on a passage of a canvas or of the\n")
		fmt.Fprintf(b, "run's code. Answer each, once, in a line or two — what you changed, or\n")
		fmt.Fprintf(b, "why you did not — in\n")
		fmt.Fprintf(b, "  %s\n", filepath.Join(root, run.RepliesPath(md.Project, md.ID)))
		b.WriteString("as `- [ ] `<id>` — <reply>`. The harness attaches each to its comment\n")
		b.WriteString("when the turn ends and refuses an id that is not a comment. A reply\n")
		b.WriteString("points at the canvas change; it does not replace it.\n")
	}
}

// indentContinuation keeps a multi-line note readable inside a markdown
// bullet: the first line sits after the dash, the rest line up under it.
// Blank lines stay blank rather than becoming two spaces — the operator
// wrote paragraphs, not trailing whitespace.
func indentContinuation(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "" {
			lines[i] = "  " + lines[i]
		} else {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}
