package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runsock"
)

type runTargetRequest struct {
	Project string `json:"project"`
	Run     string `json:"run"`
}

func registerRunDiagnosis(g *commandGroup) {
	g.Register(&command{Name: "diagnose", Summary: "show run stage, gate, session, owner and wait evidence", argKind: argProjectRun,
		Shared: []sharedOperation{sharedRead("", "Diagnose the exact run using current stage, gate, question, ownership and launch evidence.",
			properties{"project": textProperty, "run": textProperty}, []string{"project", "run"}, diagnoseRun)},
		Run: runDiagnose})
}

type runDiagnosis struct {
	Run         *run.Metadata         `json:"run"`
	Stage       string                `json:"stage,omitempty"`
	Gate        []string              `json:"gate_problems,omitempty"`
	Question    *input.Entry          `json:"question,omitempty"`
	Control     runcontrol.File       `json:"control"`
	Owned       bool                  `json:"owned"`
	Live        *runsock.Status       `json:"live,omitempty"`
	Sessions    []sessionEvidence     `json:"sessions"`
	Launches    []conversation.Launch `json:"launches,omitempty"`
	Quota       []run.QuotaRetry      `json:"quota_waits,omitempty"`
	LastTurn    string                `json:"last_turn,omitempty"`
	ObservedAt  time.Time             `json:"observed_at"`
	Uncertainty []string              `json:"uncertainty,omitempty"`
}

func diagnoseRun(ctx context.Context, root string, q runTargetRequest) (runDiagnosis, error) {
	ref, err := qualifiedTarget(q.Project, q.Run)
	if err != nil {
		return runDiagnosis{}, err
	}
	md, err := run.Load(root, q.Project, q.Run)
	if err != nil {
		return runDiagnosis{}, err
	}
	now := time.Now().UTC()
	o := ObserveRuns(root, []*run.Metadata{md}, now)[ref]
	out := runDiagnosis{Run: md, Stage: o.Progress.Stage, Gate: o.Progress.GateProblems, Control: o.Control, Owned: o.Owned, Live: o.Live, ObservedAt: now}
	for _, err := range []error{o.ProgressErr, o.ControlErr, o.OwnerErr, o.LiveErr, o.UnrecordedErr} {
		if err != nil {
			out.Uncertainty = append(out.Uncertainty, err.Error())
		}
	}
	f, err := input.Load(root, q.Project, q.Run)
	if err != nil {
		out.Uncertainty = append(out.Uncertainty, err.Error())
	} else if question, ok := f.OpenPing(); ok {
		out.Question = &question
	}
	out.Sessions, err = readSessionEvidence(ctx, root, sessionListRequest{Target: ref})
	if err != nil {
		out.Uncertainty = append(out.Uncertainty, err.Error())
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		out.Uncertainty = append(out.Uncertainty, err.Error())
	} else {
		for _, quota := range idx.QuotaRetries {
			if slices.ContainsFunc(quota.Targets, func(t run.QuotaTarget) bool { return t.Project == q.Project && t.Run == q.Run }) {
				out.Quota = append(out.Quota, quota)
			}
		}
		slices.SortFunc(out.Quota, func(a, b run.QuotaRetry) int {
			return strings.Compare(a.Token, b.Token)
		})
	}
	out.Launches, err = (&conversation.Store{Root: root}).LaunchHistory(ref)
	if err != nil && !errors.Is(err, conversation.ErrNotFound) {
		out.Uncertainty = append(out.Uncertainty, err.Error())
	}
	if md.LastTurn != nil {
		sha, _, err := run.LatestWorkTurnSHA(root, q.Project, q.Run, md.LastTurn.Stage)
		if err != nil {
			out.Uncertainty = append(out.Uncertainty, err.Error())
		} else {
			out.LastTurn = sha
		}
	}
	return out, nil
}

func runDiagnose(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		moePrintln(stderr, "usage: moe run diagnose <project>/<run>")
		return 2
	}
	project, run, err := splitProjectRun(args[0])
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	result, err := diagnoseRun(context.Background(), root, runTargetRequest{Project: project, Run: run})
	if err == nil {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(result)
	}
	if err != nil {
		fmt.Fprintf(stderr, "run diagnose: %v\n", err)
		return 1
	}
	return 0
}
