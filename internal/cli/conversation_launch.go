package cli

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
)

func init() {
	Register(&Command{Name: "conversation-launch", Hidden: true, Run: runConversationLaunch})
}

// This is process-local invocation state, like the existing ride mode and held
// run guard. The bounded conversation worker never sets it or runs coding work.
var currentConversationLaunch struct{ root, id, target, hold, holdStage string }

func recordConversationHold(root string, md *run.Metadata, stage, detail string) {
	if currentConversationLaunch.root == root && currentConversationLaunch.target == md.Project+"/"+md.ID {
		currentConversationLaunch.holdStage = stage
		currentConversationLaunch.hold = detail
	}
}

func launchHas(l conversation.Launch, kind string) bool {
	for _, event := range l.Events {
		if event.Kind == kind {
			return true
		}
	}
	return false
}

func runConversationLaunch(args []string, stdout, stderr io.Writer) (code int) {
	if len(args) != 1 {
		moePrintln(stderr, "conversation-launch requires one recorded launch ID")
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	root, err = conversation.LiveRoot(root)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	store := &conversation.Store{Root: root}
	l, err := store.ReadLaunch(args[0])
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if !launchHas(l, conversation.LaunchDispatching) {
		moePrintln(stderr, "launch has not been dispatched by its recorded host")
		return 1
	}
	if launchHas(l, conversation.LaunchClaimed) || launchHas(l, conversation.LaunchOwnerBusy) || launchHas(l, conversation.LaunchFinished) || launchHas(l, conversation.LaunchExited) || launchHas(l, conversation.LaunchSpawnFailed) {
		moePrintln(stdout, "launch already spent; no execution repeated")
		return 0
	}
	previous := currentConversationLaunch
	currentConversationLaunch.root, currentConversationLaunch.id = root, l.ID
	currentConversationLaunch.target = l.Target
	currentConversationLaunch.hold, currentConversationLaunch.holdStage = "", ""
	defer func() { currentConversationLaunch = previous }()
	projectID, runID, _ := strings.Cut(l.Target, "/")
	acquired := time.Now()
	release, err := ownRun(root, projectID, runID, true)
	if err != nil {
		if runowner.IsBusy(err) {
			detail, occupyingLaunch := conversationBusyOwner(context.Background(), root, projectID, runID)
			// A duplicate process may race the original child for this launch.
			// Only an independent owner can refuse this launch on its behalf.
			if occupyingLaunch == l.ID {
				moePrintln(stdout, "launch already owns the run; no execution repeated")
				return 0
			}
			_, receiptErr := store.AppendLaunch(l.ID, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchOwnerBusy, Detail: detail})
			if errors.Is(receiptErr, conversation.ErrLaunchSpent) {
				moePrintln(stdout, "launch already spent; no execution repeated")
				return 0
			}
			if receiptErr != nil {
				moePrintf(stderr, "launch admission receipt: %v\n", receiptErr)
				return 1
			}
			moePrintln(stderr, detail)
			return 1
		}
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	defer func() {
		if err := release(); err != nil {
			moePrintf(stderr, "%v\n", err)
			code = 1
		}
	}()
	endpoint := runEndpoint(root, projectID, runID)
	owner := endpoint.Snapshot().Generation
	l, err = store.AppendLaunch(l.ID, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchClaimed, Owner: owner})
	if err != nil {
		if errors.Is(err, conversation.ErrLaunchSpent) {
			moePrintln(stdout, "launch already claimed; no execution repeated")
			return 0
		}
		moePrintf(stderr, "%v\n", err)
		return 1
	}

	defer func() {
		// Finish work and release its owner before recording the local result.
		// Only the job host can subsequently prove that this process exited.
		if err := release(); err != nil {
			moePrintf(stderr, "%v\n", err)
			code = 1
		}
		release = func() error { return nil }
		fresh, err := store.ReadLaunch(l.ID)
		if err != nil {
			moePrintf(stderr, "launch exit receipt: %v\n", err)
			code = 1
			return
		}
		outcome := "failed"
		switch {
		case code == exitYielded || code == exitParked || (code == 0 && currentConversationLaunch.holdStage != ""):
			outcome = "held"
		case code == 0 && launchHas(fresh, conversation.LaunchAdmitted):
			outcome = "completed"
		case code == 0:
			outcome = "not started"
		case code == exitNotStarted || code == exitQuotaDeferred:
			outcome = "not started"
		case code == exitInterrupted:
			outcome = "interrupted"
		}
		if _, err := store.AppendLaunch(l.ID, conversation.LaunchEvent{
			At: time.Now().UTC(), Kind: conversation.LaunchFinished, Owner: owner,
			ExitCode: &code, Outcome: outcome, Stage: currentConversationLaunch.holdStage, Detail: currentConversationLaunch.hold,
		}); err != nil {
			moePrintf(stderr, "launch exit receipt: %v\n", err)
			code = 1
		}
	}()
	execution := l.ExecutionMode()
	if execution.Kind == conversation.LaunchPulse {
		if l.Scope == "dynamic" {
			defer withRideMode(rideDynamic)()
		}
		code, interrupted := runPulse(root, "", stdout, stderr)
		if interrupted {
			return exitInterrupted
		}
		return code
	}

	md, err := run.Load(root, projectID, runID)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if workflow := execution.Workflow; execution.Kind == conversation.LaunchClose {
		registration, ok := lookupCloseRegistration(workflow)
		if !ok {
			moePrintf(stderr, "no close registration for %s\n", workflow)
			return 1
		}
		if err := recordConversationLaunchAdmission(root, md, "close", ""); err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
		origin, err := l.Origin.Bind(l.Action)
		if err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
		if err := closeRunPreparedOwned(heldRun(root, projectID, runID), root, workflow, registration.subject, registration.cleanup, nil, nil, projectID, runID, stderr, origin); err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
		moePrintf(stdout, "closed %s %s\n", workflow, l.Target)
		return 0
	}
	if _, entryCode := admitStageEntry(root, md, "conversation launch", true, false, acquired, stderr); entryCode != 0 {
		return entryCode
	}
	if stage := execution.Stage; execution.Kind == conversation.LaunchStage {
		reason, err := exactStageHold(root, md, stage)
		if err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
		if reason != "" {
			currentConversationLaunch.hold, currentConversationLaunch.holdStage = reason, stage
			moePrintln(stderr, reason)
			return exitParked
		}
		defer withRideMode(rideNone)()
		res, code := cascadeFromGate(stage, "", stage != "push", md, stdout, stderr)
		if summary := renderCascadeSummary(l.Target, res); summary != "" {
			moePrintln(stdout, summary)
		}
		wf, err := LookupWorkflow(md.Workflow)
		if err != nil {
			moePrintln(stderr, err.Error())
			return 1
		}
		return rideParked(root, wf, md, res, code, stderr)
	}

	stageHold, err := conversationStageHold(root, md, l.Scope)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if stageHold != "" {
		currentConversationLaunch.hold = stageHold
		moePrintln(stderr, stageHold)
		return exitParked
	}
	destination := ""
	switch l.Scope {
	case "design":
		destination = "build"
	case "build":
		destination = "push"
	}
	return rideRunTo(root, projectID, runID, rideNone, false, destination, stdout, stderr)
}

// The owning stage records quota waits and admission before model execution.
// This keeps the wait visible across serve restarts and between polling ticks.
func recordConversationLaunchAdmission(root string, md *run.Metadata, stage, wait string) error {
	if currentConversationLaunch.id == "" || currentConversationLaunch.root != root {
		return nil
	}
	store := &conversation.Store{Root: root}
	l, err := store.ReadLaunch(currentConversationLaunch.id)
	if err != nil {
		return err
	}
	ownerProject, ownerRun := md.Project, md.ID
	execution := l.ExecutionMode()
	if execution.Kind == conversation.LaunchPulse {
		if md.Workflow != pulseWorkflow || stage != pulseDoc {
			// A dynamic pulse's selected ride has its own ordinary owner.
			return nil
		}
		ownerProject, ownerRun, _ = strings.Cut(l.Target, "/")
	} else {
		if l.Target != md.Project+"/"+md.ID {
			return errors.New("conversation launch target changed")
		}
		exact := execution.Stage
		if (exact != "" && exact != "push" && stage != exact) || (l.Scope == "design" && stage != "design") || (l.Scope == "build" && stage == "push") {
			return errors.New("stage exceeds the recorded conversation launch scope")
		}
	}
	kind := conversation.LaunchWaiting
	if wait == "" {
		kind = conversation.LaunchAdmitted
		for _, event := range slices.Backward(l.Events) {
			if event.Kind == conversation.LaunchWaiting {
				break
			}
			if event.Kind == conversation.LaunchAdmitted {
				return nil
			}
		}
	}
	endpoint := runEndpoint(root, ownerProject, ownerRun)
	if endpoint == nil {
		return errors.New("conversation launch has no execution owner endpoint")
	}
	if kind == conversation.LaunchAdmitted && execution.Kind == conversation.LaunchPulse {
		wait = md.Project + "/" + md.ID
	}
	_, err = store.AppendLaunch(l.ID, conversation.LaunchEvent{At: time.Now().UTC(), Kind: kind, Owner: endpoint.Snapshot().Generation, Stage: stage, Detail: wait})
	return err
}
