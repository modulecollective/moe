package cli

import (
	"context"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/contextuse"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/usage"
)

// Tool replies name a known run the way tool calls take it: one `run`
// string, `<project>/<run>`. These views wrap the records the CLI prints
// unchanged. A view embeds its record and shadows the split identity
// fields; a nil `hidden` field drops the record's own key from the JSON.
// Prose, paths, journal bodies and observed mentions stay as recorded.
type hidden = *struct{}

// runAddress is the one formatter for a known run identity.
func runAddress(projectID, runID string) string { return projectID + "/" + runID }

type runMetadataView struct {
	run.Metadata
	ID       hidden `json:"id,omitempty"`
	Project  hidden `json:"project,omitempty"`
	Run      string `json:"run,omitempty"`
	ReopenOf string `json:"reopen_of,omitempty"`
}

// metadataView qualifies the run and its reopen lineage, which stays in
// the run's project. Intent is already `<project>/<slug>`.
func metadataView(md *run.Metadata) *runMetadataView {
	if md == nil {
		return nil
	}
	v := &runMetadataView{Metadata: *md, Run: runAddress(md.Project, md.ID)}
	if md.ReopenOf != "" {
		v.ReopenOf = runAddress(md.Project, md.ReopenOf)
	}
	return v
}

func metadataViews(mds []*run.Metadata) []*runMetadataView {
	out := make([]*runMetadataView, 0, len(mds))
	for _, md := range mds {
		out = append(out, metadataView(md))
	}
	return out
}

// boardRowView is a board row. A chore row's Run holds the chore's name,
// so it reads as the project and chore the chore tools take instead.
type boardRowView struct {
	dash.Row
	SplitProject hidden `json:"Project,omitempty"`
	SplitRun     hidden `json:"Run,omitempty"`
	Run          string `json:"run,omitempty"`
	Project      string `json:"project,omitempty"`
	Chore        string `json:"chore,omitempty"`
}

func boardRow(row dash.Row) boardRowView {
	if row.Bucket == dash.BucketChores {
		return boardRowView{Row: row, Project: row.Project, Chore: row.Run}
	}
	return boardRowView{Row: row, Run: runAddress(row.Project, row.Run)}
}

func boardRows(rows []dash.Row) []boardRowView {
	out := make([]boardRowView, 0, len(rows))
	for _, row := range rows {
		out = append(out, boardRow(row))
	}
	return out
}

type stateItemView struct {
	conversationStateItem
	Row      boardRowView     `json:"row"`
	Metadata *runMetadataView `json:"metadata,omitempty"`
}

type statePageView struct {
	conversationStatePage
	Items []stateItemView `json:"items"`
}

func statePage(p conversationStatePage) statePageView {
	v := statePageView{conversationStatePage: p, Items: make([]stateItemView, 0, len(p.Items))}
	for _, item := range p.Items {
		v.Items = append(v.Items, stateItemView{conversationStateItem: item, Row: boardRow(item.Row), Metadata: metadataView(item.Metadata)})
	}
	return v
}

type waitingView struct {
	input.Waiting
	Project  hidden `json:"Project,omitempty"`
	SplitRun hidden `json:"Run,omitempty"`
	Run      string `json:"run"`
}

func waitingViews(ws []input.Waiting) []waitingView {
	out := make([]waitingView, 0, len(ws))
	for _, w := range ws {
		out = append(out, waitingView{Waiting: w, Run: runAddress(w.Project, w.Run)})
	}
	return out
}

type inputListView struct {
	inputListResult
	Questions []waitingView `json:"questions"`
	Pending   []waitingView `json:"pending"`
}

func inputListOf(r inputListResult) inputListView {
	return inputListView{inputListResult: r, Questions: waitingViews(r.Questions), Pending: waitingViews(r.Pending)}
}

type reviewView struct {
	reviewRecord
	Project hidden `json:"project,omitempty"`
	Run     string `json:"run"`
}

func reviewOf(r reviewRecord) reviewView {
	return reviewView{reviewRecord: r, Run: runAddress(r.Project, r.Run)}
}

type intentWorkView struct {
	Live   []*runMetadataView
	Landed []*runMetadataView
	Other  []*runMetadataView
}

func intentWorkOf(g intentWorkGroups) intentWorkView {
	return intentWorkView{Live: metadataViews(g.Live), Landed: metadataViews(g.Landed), Other: metadataViews(g.Other)}
}

type usageRunView struct {
	usage.Run
	Project hidden `json:"Project,omitempty"`
	ID      hidden `json:"ID,omitempty"`
	Address string `json:"run"`
}

type usageReportView struct {
	usage.Report
	Runs []usageRunView
}

func usageReportOf(r usage.Report) usageReportView {
	v := usageReportView{Report: r, Runs: make([]usageRunView, 0, len(r.Runs))}
	for _, one := range r.Runs {
		v.Runs = append(v.Runs, usageRunView{Run: one, Address: runAddress(one.Project, one.ID)})
	}
	return v
}

// contextSessionView keeps the session's observed prior-run and intent
// mentions as recorded: they carry no project to qualify them with.
type contextSessionView struct {
	contextuse.Session
	Project hidden `json:"project,omitempty"`
	Run     string `json:"run"`
}

type contextUseView struct {
	contextUseReport
	Sessions []contextSessionView `json:"sessions,omitempty"`
}

func contextUseOf(r contextUseReport) contextUseView {
	v := contextUseView{contextUseReport: r}
	for _, s := range r.Sessions {
		v.Sessions = append(v.Sessions, contextSessionView{Session: s, Run: runAddress(s.Project, s.Run)})
	}
	return v
}

// choreStateView qualifies a chore's open run, which lives in the
// chore's project. The chore itself keeps its project and name.
type choreStateView struct {
	chore.State
	OpenRun string `json:"OpenRun"`
}

func choreStateOf(s chore.State) choreStateView {
	v := choreStateView{State: s}
	if s.OpenRun != "" {
		v.OpenRun = runAddress(s.Definition.Project, s.OpenRun)
	}
	return v
}

func choreStates(states []chore.State) []choreStateView {
	out := make([]choreStateView, 0, len(states))
	for _, s := range states {
		out = append(out, choreStateOf(s))
	}
	return out
}

type choreCheckView struct {
	choreStateView
	Spec     string `json:"spec"`
	Revision string `json:"revision"`
}

func choreChecks(results []choreCheckResult) []choreCheckView {
	out := make([]choreCheckView, 0, len(results))
	for _, r := range results {
		out = append(out, choreCheckView{choreStateOf(r.State), r.Spec, r.Revision})
	}
	return out
}

type liveIdentityView struct {
	Root string `json:"root"`
	Run  string `json:"run"`
}

type liveStatusView struct {
	runsock.Status
	Identity liveIdentityView `json:"identity"`
}

type quotaTargetView struct {
	run.QuotaTarget
	Project hidden `json:"project,omitempty"`
	Run     string `json:"run"`
}

type quotaRetryView struct {
	run.QuotaRetry
	Targets []quotaTargetView `json:"targets,omitempty"`
}

// launchView shows a launch's requested and actual run without its
// recorded operation arguments, which are not a tool's input grammar.
type launchView struct {
	ID        string                        `json:"id"`
	Origin    actionorigin.Origin           `json:"origin"`
	Kind      string                        `json:"kind"`
	Requested string                        `json:"requested"`
	Target    string                        `json:"target"`
	Scope     string                        `json:"scope"`
	Execution *conversation.LaunchExecution `json:"execution,omitempty"`
	Events    []conversation.LaunchEvent    `json:"events"`
}

type diagnosisView struct {
	runDiagnosis
	Run      string           `json:"run"`
	Metadata *runMetadataView `json:"metadata,omitempty"`
	Live     *liveStatusView  `json:"live,omitempty"`
	Launches []launchView     `json:"launches,omitempty"`
	Quota    []quotaRetryView `json:"quota_waits,omitempty"`
}

// diagnosisOf is run_diagnose's and control_show's reply: the run as one
// string, the rest of its record under metadata.
func diagnosisOf(d runDiagnosis) diagnosisView {
	v := diagnosisView{runDiagnosis: d, Metadata: metadataView(d.Run)}
	if v.Metadata != nil {
		v.Run, v.Metadata.Run = v.Metadata.Run, ""
	}
	if d.Live != nil {
		v.Live = &liveStatusView{Status: *d.Live, Identity: liveIdentityView{Root: d.Live.Identity.Root, Run: runAddress(d.Live.Identity.Project, d.Live.Identity.Run)}}
	}
	for _, l := range d.Launches {
		v.Launches = append(v.Launches, launchView{ID: l.ID, Origin: l.Origin, Kind: l.Action.Kind, Requested: l.Action.Target, Target: l.Target, Scope: l.Scope, Execution: l.Execution, Events: l.Events})
	}
	for _, q := range d.Quota {
		retry := quotaRetryView{QuotaRetry: q}
		for _, t := range q.Targets {
			retry.Targets = append(retry.Targets, quotaTargetView{QuotaTarget: t, Run: runAddress(t.Project, t.Run)})
		}
		v.Quota = append(v.Quota, retry)
	}
	return v
}

// viewed gives a shared read its tool reply view; the CLI keeps read's
// own record.
func viewed[Q, R, V any](read func(context.Context, string, Q) (R, error), view func(R) V) func(context.Context, string, Q) (V, error) {
	return func(ctx context.Context, root string, q Q) (V, error) {
		r, err := read(ctx, root, q)
		if err != nil {
			var zero V
			return zero, err
		}
		return view(r), nil
	}
}
