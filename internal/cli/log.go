package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"

	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/transcript"
)

// `moe <workflow> log` renders a past stage's agent transcript
// (thread-claude.jsonl / thread-codex.jsonl) as plain text using the
// same renderer the post-headless auto-tail uses (internal/transcript),
// no `--tail` cap. The per-workflow registrations (in idea/sdlc/twin/
// chat/pulse) parse positional args and delegate here; this file owns
// the resolver (project / @latest / workflow / run / stage validation,
// agent disambiguation) and the render to stdout.
//
// Shape mirrors `runCat`: namespaced under each workflow group so
// `@latest` and the stage list resolve in workflow context.
// Single-stage workflows (idea) pass a non-empty defaultStage so the
// operator can omit the stage argument.
//
// A stage with both thread-claude.jsonl and thread-codex.jsonl requires
// `--agent` to disambiguate; a stage with one file picks it implicitly.
// Operator pipes to `less` for paging — no built-in pager keeps the
// command predictable in scripts.

// runLog returns the typed Command.Run for `moe <workflow> log`.
// defaultStage, when non-empty, is the stage used when the operator
// omits a stage argument — picked up automatically by single-stage
// workflows (idea, chat). Pass "" to force the operator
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

type workflowLogResult struct {
	Agent       string             `json:"agent,omitempty"`
	Path        string             `json:"path,omitempty"`
	Diagnostics string             `json:"diagnostics,omitempty"`
	Failure     *stageFailure      `json:"failure,omitempty"`
	Events      []transcript.Event `json:"events,omitempty"`
	Next        int                `json:"next,omitempty"`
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
	return sharedRead("", "Read prepared transcript events for an exact "+workflow+" run and stage. Page through with offset and limit.",
		properties{"project": textProperty, "run": textProperty, "stage": textProperty, "agent": enumProperty("claude", "codex"), "offset": offsetProperty, "limit": limitProperty(100)},
		required, func(_ context.Context, root string, q request) (workflowLogResult, error) {
			if _, err := qualifiedTarget(q.Project, q.Run); err != nil {
				return workflowLogResult{}, err
			}
			if q.Stage == "" {
				q.Stage = defaultStage
			}
			out, err := readWorkflowLog(root, workflow, q.workflowLogRequest)
			if err != nil {
				return out, err
			}
			if q.Limit == 0 {
				q.Limit = 20
			}
			start := min(q.Offset, len(out.Events))
			end := start + min(q.Limit, len(out.Events)-start)
			if end < len(out.Events) {
				out.Next = end
			}
			out.Events = out.Events[start:end]
			return out, nil
		})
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
