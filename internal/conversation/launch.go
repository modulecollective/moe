package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

const (
	LaunchPrepared    = "prepared"
	LaunchDispatching = "dispatching"
	LaunchHostReceipt = "host_receipt"
	LaunchSpawnFailed = "spawn_failed"
	LaunchClaimed     = "claimed"
	LaunchOwnerBusy   = "owner_busy"
	LaunchWaiting     = "waiting_for_quota"
	LaunchAdmitted    = "admitted"
	LaunchFinished    = "finished"
	LaunchExited      = "exited"
	LaunchUnknown     = "unknown"
	LaunchObserved    = "owner_observed"
)

var ErrLaunchSpent = errors.New("conversation: launch already claimed or dispatched")

// Launch separates durable intent, the host's acknowledgment and actual child
// admission. Its append-only evidence survives the reply and server that asked
// for it. Neither a host receipt nor a run's existence is model admission.
type Launch struct {
	Version   int                 `json:"version"`
	ID        string              `json:"id"`
	Origin    actionorigin.Origin `json:"origin"`
	Action    Action              `json:"action"`
	Target    string              `json:"target"`
	Scope     string              `json:"scope"`
	Execution *LaunchExecution    `json:"execution,omitempty"`
	Events    []LaunchEvent       `json:"events"`
}

type LaunchEvent struct {
	Sequence uint64    `json:"sequence"`
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"`
	Host     string    `json:"host,omitempty"`
	Job      string    `json:"job,omitempty"`
	Owner    string    `json:"owner,omitempty"`
	Stage    string    `json:"stage,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	ExitCode *int      `json:"exit_code,omitempty"`
	Outcome  string    `json:"outcome,omitempty"`
}

func LaunchID(origin *actionorigin.Origin) string {
	body, _ := json.Marshal(origin)
	return "launch-" + textDigest(string(body))
}

func launchPath(id string) string { return Directory + "/launches/" + id + ".json" }

const ManualPulseTarget = "_cabinet/manual-pulse"

type StageTarget struct {
	Project string `json:"project"`
	Run     string `json:"run"`
}

type PulseRequest struct {
	Mode string `json:"mode"`
}

// LaunchExecution is chosen by the registered operation and recorded with
// the receipt so recovery and the child need no parallel tool-name catalog.
type LaunchExecution struct {
	Kind     string `json:"kind"`
	Stage    string `json:"stage,omitempty"`
	Workflow string `json:"workflow,omitempty"`
}

const (
	LaunchRun   = "run"
	LaunchStage = "stage"
	LaunchClose = "close"
	LaunchPulse = "pulse"
)

// ExecutionMode also decodes receipts written before execution was recorded.
func (l Launch) ExecutionMode() LaunchExecution {
	if l.Execution != nil {
		return *l.Execution
	}
	switch l.Action.Kind {
	case "start_run":
		return LaunchExecution{Kind: LaunchRun}
	case "pulse_new":
		return LaunchExecution{Kind: LaunchPulse}
	case "sdlc_design", "sdlc_build", "sdlc_review", "sdlc_push":
		return LaunchExecution{Kind: LaunchStage, Stage: strings.TrimPrefix(l.Action.Kind, "sdlc_")}
	case "sdlc_close", "chat_close", "pulse_close":
		return LaunchExecution{Kind: LaunchClose, Workflow: strings.TrimSuffix(l.Action.Kind, "_close")}
	}
	return LaunchExecution{}
}

func LaunchScopeForStage(stage string) string {
	switch stage {
	case "design":
		return "design"
	case "push":
		return "ship"
	case "build", "review":
		return "build"
	default:
		return ""
	}
}

func (l Launch) validateRequest(projectID, runID string) error {
	execution := l.ExecutionMode()
	switch execution.Kind {
	case LaunchPulse:
		if execution.Stage != "" || execution.Workflow != "" {
			return ErrConflict
		}
		var q PulseRequest
		if err := decode(l.Action.Arguments, &q); err != nil {
			return err
		}
		if l.Target != ManualPulseTarget || l.Action.Target != l.Target || (q.Mode != "survey" && q.Mode != "dynamic") || q.Mode != l.Scope {
			return ErrConflict
		}
		return nil
	case LaunchClose:
		if execution.Stage != "" || !run.ValidID(execution.Workflow) {
			return ErrConflict
		}
		var q StageTarget
		if err := decode(l.Action.Arguments, &q); err != nil {
			return err
		}
		if q.Project != projectID || q.Run != runID || l.Target != l.Action.Target || l.Scope != "close" {
			return ErrConflict
		}
		return nil
	case LaunchStage:
		scope := LaunchScopeForStage(execution.Stage)
		if scope == "" || execution.Workflow != "" {
			return ErrConflict
		}
		var q StageTarget
		if err := decode(l.Action.Arguments, &q); err != nil {
			return err
		}
		if q.Project != projectID || q.Run != runID || l.Target != l.Action.Target || l.Scope != scope {
			return ErrConflict
		}
		return nil
	case LaunchRun:
		if execution.Stage != "" || execution.Workflow != "" {
			return ErrConflict
		}
	default:
		return fmt.Errorf("%w: launch execution", ErrMalformed)
	}
	var q struct {
		Project string `json:"project"`
		Slug    string `json:"slug"`
		Source  string `json:"source"`
		Scope   string `json:"scope"`
		Brief   string `json:"brief,omitempty"`
	}
	if err := decode(l.Action.Arguments, &q); err != nil {
		return err
	}
	if q.Scope != l.Scope || q.Project != projectID || !run.ValidID(q.Slug) || l.Action.Target != q.Project+"/"+q.Slug || !slices.Contains([]string{"new", "idea", "run"}, q.Source) || (q.Source == "run" && q.Slug != runID) {
		return fmt.Errorf("%w: launch differs from requested target/scope", ErrConflict)
	}
	if !slices.Contains([]string{"design", "build", "ship"}, l.Scope) {
		return ErrConflict
	}
	return nil
}

func (l Launch) validate() error {
	p, r, ok := strings.Cut(l.Target, "/")
	if l.Version != Version || !idPattern.MatchString(l.ID) || l.ID != LaunchID(&l.Origin) || !ok || !project.ValidID(p) || !run.ValidID(r) || l.Action.ID != l.Origin.Action || l.Action.MessageID != l.Origin.Message || l.Action.Outcome != "" || l.Action.Reference != "" || l.Action.Detail != "" {
		return fmt.Errorf("%w: launch identity", ErrMalformed)
	}
	if _, err := l.Origin.Bind(l.Action); err != nil {
		return err
	}
	if len(l.Events) == 0 || l.Events[0].Kind != LaunchPrepared {
		return fmt.Errorf("%w: missing launch intent", ErrMalformed)
	}
	if _, err := NewEvent(l.Origin.Turn, 1, l.Events[0].At, ActionIntent, l.Action); err != nil {
		return err
	}
	if err := l.validateRequest(p, r); err != nil {
		return err
	}
	dispatched, claimed, admitted, terminal := false, "", false, false
	host, job := "", ""
	finished, exited, busy := false, false, false
	waitStage := ""
	for i, e := range l.Events {
		if e.Sequence != uint64(i+1) || e.At.IsZero() || e.At.Location() != time.UTC {
			return fmt.Errorf("%w: launch event envelope", ErrMalformed)
		}
		switch e.Kind {
		case LaunchPrepared:
			if i != 0 {
				return ErrConflict
			}
		case LaunchDispatching:
			if dispatched || terminal || (e.Host != "rex" && e.Host != "local-pty") {
				return ErrLaunchSpent
			}
			dispatched, host = true, e.Host
		case LaunchHostReceipt:
			if !dispatched || e.Job == "" || job != "" || (e.Host != "" && e.Host != host) {
				return fmt.Errorf("%w: host acknowledgment", ErrMalformed)
			}
			job = e.Job
		case LaunchClaimed:
			if !dispatched || claimed != "" || busy || terminal || !idPattern.MatchString(e.Owner) {
				return ErrLaunchSpent
			}
			claimed = e.Owner
		case LaunchOwnerBusy:
			if !dispatched || claimed != "" || busy || terminal {
				return ErrLaunchSpent
			}
			if e.Detail == "" {
				return fmt.Errorf("%w: competing owner needs a reason", ErrMalformed)
			}
			busy = true
		case LaunchWaiting, LaunchAdmitted:
			if claimed == "" || e.Owner != claimed || terminal {
				return fmt.Errorf("%w: child admission", ErrMalformed)
			}
			if e.Kind == LaunchWaiting {
				if e.Stage == "" || e.Detail == "" {
					return fmt.Errorf("%w: quota wait requires stage and reason", ErrMalformed)
				}
				waitStage = e.Stage
			} else {
				if admitted && (waitStage == "" || waitStage != e.Stage) {
					return fmt.Errorf("%w: repeated admission without a stage wait", ErrMalformed)
				}
				admitted, waitStage = true, ""
			}
		case LaunchSpawnFailed:
			if !dispatched || claimed != "" || busy || terminal || e.Detail == "" {
				return fmt.Errorf("%w: spawn failure", ErrMalformed)
			}
			terminal = true
		case LaunchFinished, LaunchExited:
			if !dispatched || e.ExitCode == nil || *e.ExitCode < 0 || *e.ExitCode > 255 || (e.Owner != "" && e.Owner != claimed) ||
				(e.Kind == LaunchFinished && (terminal || claimed == "" || e.Owner != claimed)) ||
				(e.Kind == LaunchExited && (exited || (terminal && !finished))) {
				return fmt.Errorf("%w: launch exit", ErrMalformed)
			}
			if e.Outcome != "" && !slices.Contains([]string{"held", "already running", "not started", "completed", "failed", "interrupted"}, e.Outcome) {
				return fmt.Errorf("%w: exit outcome", ErrMalformed)
			}
			if e.Outcome == "completed" && !admitted {
				return fmt.Errorf("%w: completion without admission", ErrMalformed)
			}
			terminal = true
			if e.Kind == LaunchFinished {
				finished = true
			} else {
				exited = true
			}
		case LaunchUnknown, LaunchObserved:
			if exited || (terminal && !finished) || e.Detail == "" || (e.Kind == LaunchObserved && (!dispatched || e.Owner == "" || e.Owner != claimed)) {
				return fmt.Errorf("%w: unknown launch evidence", ErrMalformed)
			}
		default:
			return fmt.Errorf("%w: launch event kind", ErrMalformed)
		}
	}
	return nil
}

// Settled requires a proven host exit or a known failure before spawning.
// The child's own finished receipt alone cannot prove its process has exited.
func (l Launch) Settled() bool {
	for _, e := range l.Events {
		if e.Kind == LaunchExited || e.Kind == LaunchSpawnFailed {
			return true
		}
	}
	return false
}

func (l Launch) Report() ActionResult {
	r := ActionResult{State: "launching", Reference: l.Target, Detail: l.ID}
	admitted := false
	var work LaunchEvent
	var busyDetail string
	progress := r
	for _, e := range l.Events {
		switch e.Kind {
		case LaunchDispatching:
			r.State, r.Detail = "launching", l.ID+": dispatching through "+e.Host
		case LaunchClaimed:
			r.State, r.Detail = "launching", l.ID+": claimed by owner "+e.Owner
		case LaunchOwnerBusy:
			busyDetail = e.Detail
			r.State, r.Detail = "already running", l.ID+": "+busyDetail
		case LaunchWaiting:
			r.State, r.Detail = "waiting for quota", l.ID+": "+e.Stage+": "+e.Detail
		case LaunchAdmitted:
			if l.ExecutionMode().Kind == LaunchPulse && e.Detail != "" {
				r.Reference = e.Detail
			}
			admitted = true
			r.State, r.Detail = "started", l.ID+": admitted by owner "+e.Owner
		case LaunchSpawnFailed:
			r.State, r.Detail = "launch failed", l.ID+": "+e.Detail
		case LaunchFinished, LaunchExited:
			r.State = "completed"
			if !admitted {
				r.State = "not started"
			}
			if *e.ExitCode != 0 {
				r.State = "failed"
			}
			if e.Outcome != "" {
				r.State = e.Outcome
			} else if work.ExitCode != nil && *work.ExitCode == *e.ExitCode && work.Outcome != "" {
				r.State = work.Outcome
			}
			r.Detail = fmt.Sprintf("%s: exit %d; %s", l.ID, *e.ExitCode, e.Detail)
			if e.Kind == LaunchFinished {
				work = e
				r.Detail = fmt.Sprintf("%s: guarded ride finished with code %d; host exit not yet observed", l.ID, *e.ExitCode)
			}
			if busyDetail != "" {
				r.State = "already running"
				r.Detail += "; " + busyDetail
			}
			if work.Outcome == "held" && work.Detail != "" {
				r.Detail += "; " + work.Detail
			}
		case LaunchUnknown:
			if !l.Settled() {
				r.State, r.Detail = "launch status unknown", l.ID+": "+e.Detail
				if busyDetail != "" {
					r.Detail += "; " + busyDetail
				}
			}
		case LaunchObserved:
			r = progress
			r.Detail += "; " + e.Detail
		}
		if e.Kind != LaunchUnknown && e.Kind != LaunchObserved && e.Kind != LaunchHostReceipt {
			progress = r
		}
	}
	r.Detail += fmt.Sprintf(" (launch event %d)", len(l.Events))
	return r
}

func readLaunch(root, head, id string) (Launch, error) {
	body, err := git.Output(root, "show", head+":"+launchPath(id))
	if err != nil {
		return Launch{}, err
	}
	var l Launch
	if err := decode([]byte(body), &l); err != nil {
		return Launch{}, err
	}
	if l.ID != id {
		return Launch{}, ErrConflict
	}
	return l, l.validate()
}

func (s *Store) ReadLaunch(id string) (Launch, error) {
	head, state, err := s.snapshot()
	if err != nil {
		return Launch{}, err
	}
	if !slices.Contains(state.Launches, id) {
		return Launch{}, ErrNotFound
	}
	l, err := readLaunch(s.Root, head, id)
	if err == nil && l.Origin.Conversation != state.ID {
		return Launch{}, ErrConflict
	}
	return l, err
}

// ErrLaunchTarget reports a known eligibility refusal before recording a launch.
var ErrLaunchTarget = errors.New("conversation: ineligible launch target")

// PrepareLaunch requires the already-committed action intent. Repeating the
// exact identity returns its receipt; changing scope or target never rebinds it.
func (s *Store) PrepareLaunch(action Action, origin *actionorigin.Origin, target, scope string, execution LaunchExecution, at time.Time) (Launch, error) {
	if origin == nil {
		return Launch{}, ErrExpired
	}
	l := Launch{Version: Version, ID: LaunchID(origin), Origin: *origin, Action: action, Target: target, Scope: scope, Execution: &execution,
		Events: []LaunchEvent{{Sequence: 1, At: at.UTC(), Kind: LaunchPrepared}}}
	if err := l.validate(); err != nil {
		return Launch{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := repolock.With(s.Root, repolock.Options{Purpose: "conversation-launch-prepare", Run: target}, func() error {
		head, state, err := s.snapshot()
		if err != nil {
			return err
		}
		if slices.Contains(state.Launches, l.ID) {
			prior, err := readLaunch(s.Root, head, l.ID)
			if err != nil {
				return err
			}
			check := prior
			check.Events = l.Events
			if prior.ExecutionMode() == execution {
				check.Execution = l.Execution
			}
			if !sameJSON(check, l) {
				return ErrConflict
			}
			l = prior
			return nil
		}
		if state.ID != origin.Conversation {
			return ErrExpired
		}
		for _, id := range state.Launches {
			prior, err := readLaunch(s.Root, head, id)
			if err != nil {
				return err
			}
			if prior.Target == target && !prior.Settled() {
				return ErrUnresolved
			}
		}
		var ref Reference
		for _, candidate := range state.Turns {
			if candidate.ID == origin.Turn {
				ref = candidate
				break
			}
		}
		if ref.ID == "" || ref.Kind == Recovery {
			return ErrExpired
		}
		turn, err := readTurn(s.Root, head, ref)
		if err != nil {
			return err
		}
		if turn.Sealed() {
			return ErrExpired
		}
		found := false
		for _, event := range turn.Events {
			if event.Kind != ActionIntent {
				continue
			}
			var intent Action
			_ = json.Unmarshal(event.Payload, &intent)
			if sameJSON(intent, action) {
				found = true
				break
			}
		}
		if !found {
			return ErrExpired
		}
		if execution.Kind != LaunchPulse {
			p, r, _ := strings.Cut(target, "/")
			md, err := run.Load(s.Root, p, r)
			if errors.Is(err, run.ErrRunNotFound) {
				return refusal.Mark(fmt.Errorf("%w: %s", ErrLaunchTarget, err))
			}
			if err != nil {
				return err
			}
			workflow := "sdlc"
			statusOK := md.Status == run.StatusInProgress
			switch execution.Kind {
			case LaunchStage:
				statusOK = run.StatusAllowsPush(md.Status)
			case LaunchClose:
				workflow = execution.Workflow
			}
			if md.Workflow != workflow || !statusOK {
				return refusal.Mark(fmt.Errorf("%w: %s cannot act on a %s %s run", ErrLaunchTarget, action.Kind, md.Status, md.Workflow))
			}
		}
		state.Launches = append(state.Launches, l.ID)
		body, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return err
		}
		launch, err := json.MarshalIndent(l, "", "  ")
		if err != nil {
			return err
		}
		return commitFiles(s.Root, launchSubject(l, LaunchPrepared), []fileUpdate{{statePath, append(body, '\n')}, {launchPath(l.ID), append(launch, '\n')}})
	})
	return l, err
}

// AppendLaunch preserves a child's faster admission/exit if a delayed host
// acknowledgment arrives afterwards. The event grammar prevents re-dispatch or
// another child claim, including after the first owner has exited.
func (s *Store) AppendLaunch(id string, event LaunchEvent) (Launch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result Launch
	err := repolock.With(s.Root, repolock.Options{Purpose: "conversation-launch-event"}, func() error {
		head, state, err := s.snapshot()
		if err != nil {
			return err
		}
		if !slices.Contains(state.Launches, id) {
			return ErrNotFound
		}
		result, err = readLaunch(s.Root, head, id)
		if err != nil {
			return err
		}
		// Exact observations may be retried after a lost checkpoint ACK.
		observations := result.Events
		if event.Kind == LaunchUnknown || event.Kind == LaunchObserved {
			observations = nil
			for i := len(result.Events) - 1; i >= 0; i-- {
				if result.Events[i].Kind != LaunchHostReceipt {
					observations = result.Events[i : i+1]
					break
				}
			}
		} else if event.Kind == LaunchWaiting || event.Kind == LaunchAdmitted {
			observations = nil
			for i := len(result.Events) - 1; i >= 0; i-- {
				if kind := result.Events[i].Kind; kind == LaunchWaiting || kind == LaunchAdmitted {
					observations = result.Events[i : i+1]
					break
				}
			}
		}
		for _, prior := range observations {
			check := event
			check.Sequence, check.At = prior.Sequence, prior.At
			if sameJSON(check, prior) {
				return nil
			}
		}
		event.Sequence, event.At = uint64(len(result.Events)+1), event.At.UTC()
		result.Events = append(result.Events, event)
		if err := result.validate(); err != nil {
			return err
		}
		body, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return err
		}
		return commitFiles(s.Root, launchSubject(result, event.Kind), []fileUpdate{{launchPath(id), append(body, '\n')}})
	})
	return result, err
}

func launchSubject(l Launch, kind string) string {
	p, r, _ := strings.Cut(l.Target, "/")
	return "Record conversation launch " + kind + " for " + l.Target + "\n\n" + (trailers.Block{
		Conversation: l.Origin.Conversation, ConversationTurn: l.Origin.Turn, ConversationMessage: l.Origin.Message,
		ConversationLaunch: l.ID, Project: p, Run: r, Workflow: "sdlc",
	}).String()
}

// LaunchHistory pins the committed launch index while reading the most recent
// evidence for one run. It performs no host calls.
func (s *Store) LaunchHistory(target string) ([]Launch, error) {
	head, state, err := s.snapshot()
	if err != nil {
		return nil, err
	}
	var recent []Launch
	for i := len(state.Launches) - 1; i >= 0 && len(recent) < 5; i-- {
		l, err := readLaunch(s.Root, head, state.Launches[i])
		if err != nil {
			return nil, err
		}
		if l.Origin.Conversation != state.ID {
			return nil, ErrConflict
		}
		if l.Target == target {
			recent = append(recent, l)
		}
	}
	return recent, nil
}
