package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"

	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/transcript"
)

// `moe <workflow> log` renders a past stage's agent transcript
// (thread-claude.jsonl / thread-codex.jsonl) as plain text using the
// same renderer the post-headless auto-tail uses (internal/transcript),
// no `--tail` cap. The per-workflow registrations (in intent/sdlc/twin/
// chat) parse positional args and delegate here; this file owns
// the resolver (project / @latest / workflow / run / stage validation,
// agent disambiguation) and the render to stdout.
//
// Shape mirrors `runCat`: namespaced under each workflow group so
// `@latest` and the stage list resolve in workflow context.
// Single-stage workflows (intent, chat) pass a non-empty defaultStage so the
// operator can omit the stage argument.
//
// A stage with both thread-claude.jsonl and thread-codex.jsonl requires
// `--agent` to disambiguate; a stage with one file picks it implicitly.
// Operator pipes to `less` for paging — no built-in pager keeps the
// command predictable in scripts.

// runLog returns the typed Command.Run for `moe <workflow> log`.
// defaultStage, when non-empty, is the stage used when the operator
// omits a stage argument — picked up automatically by single-stage
// workflows (intent, chat). Pass "" to force the operator
// to name a stage.
func runLog(workflow, defaultStage string) func(args []string, stdout, stderr io.Writer) int {
	return func(args []string, stdout, stderr io.Writer) int {
		fs := flag.NewFlagSet(workflow+" log", flag.ContinueOnError)
		fs.SetOutput(stderr)
		agentF := fs.String("agent", "", "render claude or codex (required when the stage has both)")
		fs.Usage = func() {
			if defaultStage == "" {
				moePrintf(stderr, "usage: moe %s log <project>/<run> <stage> [--agent claude|codex]\n", workflow)
			} else {
				moePrintf(stderr, "usage: moe %s log <project>/<run> [<stage>] [--agent claude|codex]\n", workflow)
			}
			moePrintln(stderr, "")
			moePrintln(stderr, "Renders the agent's per-session JSONL transcript for a stage as plain")
			moePrintln(stderr, "text. Pipe to less for paging. Pass @latest in the <run> slot to read")
			moePrintln(stderr, "the most-recent run in this workflow.")
			fs.PrintDefaults()
		}
		if err := fs.Parse(reorderFlags(fs, args)); err != nil {
			return 2
		}
		n := fs.NArg()
		if n < 1 || n > 2 {
			fs.Usage()
			return 2
		}
		if n == 1 && defaultStage == "" {
			fs.Usage()
			return 2
		}
		projectID, runID, err := splitProjectRun(fs.Arg(0))
		if err != nil {
			moePrintf(stderr, "moe %s log: %v\n", workflow, err)
			return 2
		}
		stage := defaultStage
		if n == 2 {
			stage = fs.Arg(1)
		}

		switch *agentF {
		case "", "claude", "codex":
		default:
			moePrintf(stderr, "moe %s log: --agent must be claude or codex, got %q\n", workflow, *agentF)
			return 2
		}

		root, err := findRoot(stderr)
		if err != nil {
			return 1
		}
		result, err := readWorkflowLog(root, workflow, workflowLogRequest{projectID, runID, stage, *agentF})
		if err != nil {
			moePrintf(stderr, "moe %s log: %v\n", workflow, err)
			return 1
		}
		if failure := result.Failure; failure != nil {
			moePrintf(stdout, "Agent returned without the required canvas (%s).\nDiagnostics: %s\nExecution: %s", failure.CanvasRefusal, result.Diagnostics, failure.Execution.Outcome)
			if failure.Execution.ExitCode != nil {
				moePrintf(stdout, " (exit %d)", *failure.Execution.ExitCode)
			}
			moePrintln(stdout, "")
			if failure.Execution.Error != "" {
				moePrintln(stdout, failure.Execution.Error)
			}
			if !failure.TranscriptAvailable {
				moePrintln(stdout, "Transcript unavailable for this attempt.")
				return 0
			}
		}
		if len(result.Events) == 0 {
			moePrintf(stderr, "moe %s log: %s contains no rendered events\n", workflow, filepath.Join(root, result.Path))
			return 0
		}
		if err := transcript.Render(stdout, result.Events, transcript.RenderOptions{}); err != nil {
			moePrintf(stderr, "moe %s log: render: %v\n", workflow, err)
			return 1
		}
		return 0
	}
}

type workflowLogRequest struct {
	Project string `json:"project"`
	Run     string `json:"run"`
	Stage   string `json:"stage"`
	Agent   string `json:"agent"`
}

type workflowLogSource struct {
	Agent       string        `json:"agent,omitempty"`
	Path        string        `json:"path,omitempty"`
	Diagnostics string        `json:"diagnostics,omitempty"`
	Failure     *stageFailure `json:"failure,omitempty"`
}

type workflowLogResult struct {
	workflowLogSource
	Events []transcript.Event
}

type workflowLogPage struct {
	workflowLogSource
	Events    []workflowLogEvent `json:"events,omitempty"`
	Oversized *oversizedLogEvent `json:"oversized,omitempty"`
	Next      int                `json:"next,omitempty"`
}

// workflowLogEvent changes Kind's JSON value at the chat read boundary.
type workflowLogEvent struct {
	transcript.Event
	Kind string
}

var logEventKindNames = map[transcript.Kind]string{
	transcript.KindAssistantText: "assistant_text",
	transcript.KindUserText:      "user_text",
	transcript.KindToolCall:      "tool_call",
	transcript.KindToolResult:    "tool_result",
	transcript.KindSystem:        "system",
}

// logPageBudget caps the encoded events of one chat log page, matching the
// 64 KiB every other chat read uses and keeping any page far below the
// local reply frame.
const logPageBudget = 64 << 10

// oversizedLogEvent stands in for one event too large for a log page. Area,
// Path, Offset and Length are a ready-made read_context call for the source
// JSONL record; Kind and Bytes describe the prepared event.
type oversizedLogEvent struct {
	Index  int    `json:"index"`
	Kind   string `json:"kind"`
	Bytes  int    `json:"bytes"`
	Area   string `json:"area"`
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
}

func logReadOperation(workflow, defaultStage string) sharedOperation {
	type request struct {
		workflowLogRequest
		Offset int `json:"offset"`
		Limit  int `json:"limit"`
	}
	required := []string{"project", "run"}
	if defaultStage == "" {
		required = append(required, "stage")
	}
	return sharedRead("", "Read prepared transcript events for an exact "+workflow+" run and stage. Page through with offset and limit. An event too large for a page comes back as oversized with a read_context area, path and byte range; read it there, then continue from next.",
		properties{"project": textProperty, "run": textProperty, "stage": textProperty, "agent": enumProperty("claude", "codex"), "offset": offsetProperty, "limit": limitProperty(100)},
		required, func(_ context.Context, root string, q request) (workflowLogPage, error) {
			if _, err := qualifiedTarget(q.Project, q.Run); err != nil {
				return workflowLogPage{}, err
			}
			if q.Stage == "" {
				q.Stage = defaultStage
			}
			out, err := readWorkflowLog(root, workflow, q.workflowLogRequest)
			if err != nil {
				return workflowLogPage{}, err
			}
			if q.Limit == 0 {
				q.Limit = 20
			}
			return packLogPage(root, q.Project, out, q.Offset, q.Limit)
		})
}

// packLogPage keeps events from offset until it has limit of them or the
// next would take the encoded page past logPageBudget. An event over the
// budget by itself travels alone as an oversized pointer; met mid-page, it
// ends the page so the following call returns the pointer. Next is the
// first event not returned, 0 at the end of the log.
func packLogPage(root, projectID string, log workflowLogResult, offset, limit int) (workflowLogPage, error) {
	page := workflowLogPage{workflowLogSource: log.workflowLogSource}
	events := log.Events
	start := min(offset, len(events))
	end, size := start, 2 // the encoded array's brackets
	for end < len(events) && end-start < limit {
		event := events[end]
		kind, ok := logEventKindNames[event.Kind]
		if !ok {
			return page, fmt.Errorf("unknown transcript event kind %d", event.Kind)
		}
		view := workflowLogEvent{Event: event, Kind: kind}
		body, err := json.Marshal(view)
		if err != nil {
			return page, err
		}
		if end > start {
			size++ // separating comma
		}
		size += len(body)
		if size > logPageBudget {
			if end == start {
				rel, err := filepath.Rel(filepath.Join(root, project.Dir(projectID)), filepath.Join(root, log.Path))
				if err != nil {
					return page, err
				}
				page.Oversized = &oversizedLogEvent{Index: end, Kind: view.Kind, Bytes: len(body), Area: "bureaucracy", Path: filepath.ToSlash(rel), Offset: event.SourceOffset, Length: event.SourceLength}
				end++
			}
			break
		}
		page.Events = append(page.Events, view)
		end++
	}
	if end < len(events) {
		page.Next = end
	}
	return page, nil
}

func readWorkflowLog(root, workflow string, q workflowLogRequest) (workflowLogResult, error) {
	var out workflowLogResult
	if err := requireProject(root, q.Project); err != nil {
		return out, err
	}
	wf, err := LookupWorkflow(workflow)
	if err != nil {
		return out, err
	}
	if q.Run == latestRunSentinel {
		q.Run, err = pickLatestRun(root, workflow, q.Project)
		if err != nil {
			return out, err
		}
	}
	md, err := run.Load(root, q.Project, q.Run)
	if errors.Is(err, run.ErrRunNotFound) {
		return out, fmt.Errorf("%s/%s does not exist", q.Project, q.Run)
	}
	if err != nil {
		return out, err
	}
	artifacts := run.NewArtifactReader(root)
	// Docs includes code/test and other historical artifacts outside the ladder.
	stages := wf.Docs()
	if md.Workflow != workflow {
		if _, err := LookupWorkflow(md.Workflow); err == nil {
			return out, fmt.Errorf("%s is a %s run, use 'moe %s log'", q.Run, md.Workflow, md.Workflow)
		}
		stages, err = artifacts.DocumentIDs(md.Project, md.ID)
		if err != nil {
			return out, err
		}
	}
	if !slices.Contains(stages, q.Stage) {
		return out, fmt.Errorf("no such stage: %s (have: %v)", q.Stage, stages)
	}
	out.Diagnostics, out.Failure, err = latestStageFailure(root, q.Project, q.Run, q.Stage, q.Agent)
	if err != nil {
		return out, err
	}
	var path string
	if out.Failure != nil {
		if !out.Failure.TranscriptAvailable {
			return out, nil
		}
		out.Agent = out.Failure.Agent
		path = filepath.Join(root, out.Diagnostics, "thread-"+out.Agent+".jsonl")
	} else {
		path, out.Agent, err = pickLogThread(artifacts, root, q.Project, q.Run, q.Stage, q.Agent)
		if err != nil {
			return out, err
		}
	}
	if path == "" {
		return out, fmt.Errorf("no transcript for stage %q in run %s/%s", q.Stage, q.Project, q.Run)
	}
	out.Path, err = filepath.Rel(root, path)
	if err != nil {
		return out, err
	}
	f, err := artifacts.Open(out.Path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	out.Events, err = transcript.Parse(out.Agent, f)
	return out, err
}

// pickLogThread chooses the (path, agent) tuple to render for a stage
// the operator named. When agentArg is set, the named thread file must
// exist in the checkout or sparse index. When unset, the stage must
// have exactly one of
// thread-claude.jsonl / thread-codex.jsonl: both present is a refusal
// (disambiguation is the operator's call), neither is the empty case
// the caller surfaces with a friendly message.
func pickLogThread(artifacts *run.ArtifactReader, root, projectID, runID, stage, agentArg string) (string, string, error) {
	if agentArg != "" {
		abs := filepath.Join(root, run.ThreadPathFor(agentArg, projectID, runID, stage))
		exists, err := artifacts.Exists(run.ThreadPathFor(agentArg, projectID, runID, stage))
		if err != nil {
			return "", "", err
		}
		if !exists {
			return "", "", nil
		}
		return abs, agentArg, nil
	}
	type hit struct{ path, agent string }
	var found []hit
	for _, agent := range []string{"claude", "codex"} {
		abs := filepath.Join(root, run.ThreadPathFor(agent, projectID, runID, stage))
		exists, err := artifacts.Exists(run.ThreadPathFor(agent, projectID, runID, stage))
		if err != nil {
			return "", "", err
		}
		if !exists {
			continue
		}
		found = append(found, hit{abs, agent})
	}
	if len(found) == 0 {
		return "", "", nil
	}
	if len(found) > 1 {
		return "", "", fmt.Errorf("stage %q has both claude and codex transcripts; pass --agent to pick one", stage)
	}
	return found[0].path, found[0].agent, nil
}
