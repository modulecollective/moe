package serve

// Where actions live: an action on a thing lives in the action bar of that
// thing's page. This file holds the shapes the bar and the settings rows
// render — segmented controls, switches and slots — and the run page's slot
// set, which comes from one function of the run's kind so the bar does not
// change shape with state. An action that applies to the kind but not to the
// run right now renders disabled with its reason; one that does not apply to
// the kind is never there.

import (
	"slices"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
)

type hiddenField struct{ Name, Value string }

// segmentedVM is a one-of-few setting: one form, a submit button per
// option. The current option is the filled segment and posts nothing.
type segmentedVM struct {
	ID      string
	Name    string
	Action  string
	Field   string
	Hidden  []hiddenField
	Options []segmentVM
	Help    string
	// Small draws the compact control a page header carries.
	Small bool
}

type segmentVM struct {
	Value, Label, Title string
	Current             bool
}

func (s *segmentedVM) add(value, label, current, title string) {
	s.Options = append(s.Options, segmentVM{Value: value, Label: label, Title: title, Current: value == current})
}

// switchVM is an on/off setting: one form whose single button flips it.
type switchVM struct {
	ID       string
	Name     string
	On       bool
	Action   string
	Title    string
	Hidden   []hiddenField
	Help     string
	Note     string
	Disabled bool
}

// slotVM is one fixed position in an action bar.
type slotVM struct {
	ID    string
	Label string
	// Kind is "post" (a one-button form), "link", "menu" (a disclosure of
	// choices, each a form) or "text" (a disclosure holding a form with a
	// text field and a submit).
	Kind   string
	Href   string
	Hidden []hiddenField
	Title  string
	// Hint is the short line the run header's More panel shows under an
	// enabled action's label; a disabled one shows its Reason there.
	Hint string
	// Reason is why a disabled slot cannot act now; empty means enabled.
	Reason      string
	Destructive bool
	Primary     bool
	Menu        []menuItemVM
	// TextName / TextLabel are the text field a "text" slot asks for.
	TextName, TextLabel string
}

func (s slotVM) Disabled() bool { return s.Reason != "" }

type menuItemVM struct {
	Label, Href, Title string
}

// runSlots is the run page's action bar. The set and its order depend only
// on the run's kind — an intent, a staged workflow with or without
// controls, or a kind the web has no actions for — and each slot's
// availability on the run's state. A staged run ends on one action: Close
// while it is open or pushed, Reopen once it is closed or merged and its
// workflow declares reopen.
func (s *server) runSlots(projectID, slug, nextStage string, md *run.Metadata, status runStatusVM) []slotVM {
	base := "/run/" + projectID + "/" + slug
	open := md.Status == run.StatusInProgress
	notOpen := "This run is " + strings.ReplaceAll(md.Status, "_", " ") + "."
	if dash.IsCapture(md.Workflow) {
		noun := md.Workflow
		edit := slotVM{ID: "edit", Label: "Edit", Kind: "link", Href: base + "/edit", Title: editTip, Primary: true}
		if !open {
			edit.Reason = "Only an open " + noun + " can be edited."
		}
		out := []slotVM{edit}
		if slot, ok := s.runDocketSlot(projectID, slug, md); ok {
			out = append(out, slot)
		}
		closeSlot := slotVM{ID: "close", Label: "Close", Kind: "post", Href: base + "/close", Title: closeCaptureTip, Destructive: true}
		switch md.Status {
		case run.StatusInProgress:
		case run.StatusClosed:
			closeSlot.Label, closeSlot.Href, closeSlot.Destructive = "Reopen", base+"/reopen", false
			closeSlot.Title = reopenIntentTip
		default:
			closeSlot.Reason = notOpen
		}
		return append(out, closeSlot)
	}
	if md.Workflow == dash.ChainWorkflow || s.opts.WorkflowUI == nil {
		return nil
	}
	ui, ok := s.opts.WorkflowUI(md.Workflow)
	if !ok {
		return nil
	}
	var out []slotVM
	if len(ui.Stages) > 0 {
		adv := slotVM{ID: "advance", Label: "Advance", Kind: "post", Href: base + "/advance", Primary: true}
		markable := slices.Contains(ui.Stages, nextStage)
		switch {
		case !open:
			adv.Reason = notOpen
		case !markable:
			adv.Reason = "No stage here the web can approve."
		case !s.stageWorked(projectID, slug, nextStage):
			adv.Reason = sentence(nextStage) + " has no finished turn yet."
		case !s.stageGateOK(projectID, slug, nextStage, md):
			adv.Reason = sentence(nextStage) + "'s gate is not ready."
		}
		if markable {
			adv.Title, adv.Hint = advanceTip(nextStage), "Approve "+nextStage+" as it stands."
		} else {
			adv.Title, adv.Hint = advanceAnyTip, "Approve the current stage as it stands."
		}
		out = append(out, adv)
	}
	if ui.Control {
		out = append(out, controlSlots(status)...)
	}
	if slot, ok := s.runDocketSlot(projectID, slug, md); ok {
		out = append(out, slot)
	}
	switch {
	case s.reopenable(md):
		out = append(out, s.reopenSlot(projectID, slug))
	case ui.Close:
		c := slotVM{ID: "close", Label: "Close", Kind: "post", Href: base + "/close", Title: closeRunTip}
		if !open {
			c.Reason = notOpen
		}
		out = append(out, c)
	}
	return out
}

// ReopensFrom reports the statuses the run page reopens from: a staged run
// that closed or merged. Both sit in Closed. The page offers Reopen and the
// reopen route accepts it on the same rule, and the cli's reopen re-asks it
// under the repository lock.
func ReopensFrom(status string) bool {
	return status == run.StatusClosed || status == run.StatusMerged
}

// reopenable reports that md's run page offers Reopen: the run closed or
// merged, its workflow declared reopen, and the cli wired the reopen in.
// Missing any of the three, the page offers none and the route refuses.
func (s *server) reopenable(md *run.Metadata) bool {
	if !ReopensFrom(md.Status) || s.opts.WorkflowUI == nil || s.opts.ReopenRun == nil {
		return false
	}
	ui, ok := s.opts.WorkflowUI(md.Workflow)
	return ok && ui.Reopen
}

// reopenSlot is a closed or merged run's last action. Its form carries
// the run's reopen revision — a digest of its direct successors as the
// page saw them — so a replayed form, or one a CLI reopen overtook, is
// refused rather than opening a second successor unseen. A history that
// cannot be read disables the slot: an empty one is never assumed.
func (s *server) reopenSlot(projectID, slug string) slotVM {
	slot := slotVM{ID: "reopen", Label: "Reopen", Kind: "post", Href: "/run/" + projectID + "/" + slug + "/reopen", Title: reopenRunTip, Hint: reopenRunTip}
	idx, err := run.BuildJournalIndex(s.opts.Root)
	if err != nil {
		s.logf("reopen slot %s/%s: journal index: %v", projectID, slug, err)
		slot.Reason = "The run's history could not be read."
		return slot
	}
	slot.Hidden = []hiddenField{{reopenRevisionField, run.ReopenRevision(idx, projectID, slug)}}
	return slot
}

// reopenRevisionField is the reopen form's revision field.
const reopenRevisionField = "successors"

// controlSlots are the run-control positions: pause or resume, hand off,
// finish, and hold or release merge. Availability is the observation's
// own action list; everything else is disabled with its reason.
func controlSlots(st runStatusVM) []slotVM {
	var actions []string
	reason := "This run is not live."
	if st.Control != nil {
		actions = st.Control.Actions
		reason = "Not available in this run's state."
	}
	has := func(a string) bool { return slices.Contains(actions, a) }
	form := func(id, label, action, title string) slotVM {
		slot := slotVM{ID: id, Label: label, Kind: "post", Href: st.ControlURL, Title: title, Hint: hints[action]}
		if st.Control == nil {
			return slot
		}
		reqID := st.ControlID
		if action == "hold-merge" || action == "release-merge" {
			reqID += "-" + action
		}
		slot.Hidden = []hiddenField{{"action", action}, {"id", reqID}, {"revision", strconv.Itoa(st.Control.Revision)}}
		if action == "release-merge" {
			slot.Hidden = append(slot.Hidden, hiddenField{"merge_hold_id", st.Control.MergeHoldID})
		}
		return slot
	}
	pause := form("pause", "Pause", "pause", tip("pause"))
	switch {
	case has("resume"):
		pause = form("pause", "Resume", "resume", tip("resume"))
	case !has("pause"):
		pause.Reason = reason
	}
	handoff := form("handoff", "Hand off", "handoff", tip("handoff"))
	if !has("handoff") {
		handoff.Reason = reason
		if has("resume") {
			handoff.Reason = "The run is already held."
		}
	}
	finish := form("finish", "Finish", "finish", tip("finish"))
	if !has("finish") {
		finish.Reason = reason
	}
	merge := form("merge", "Hold merge", "hold-merge", tip("hold-merge"))
	merge.Kind, merge.TextName, merge.TextLabel = "text", "reason", "Reason"
	switch {
	case has("release-merge"):
		merge = form("merge", "Release merge", "release-merge", tip("release-merge"))
	case !has("hold-merge"):
		merge.Reason = "Only while the run's PR is open."
	}
	return []slotVM{pause, handoff, finish, merge}
}

// runActionsVM is a staged run's header: runSlots grouped once by ID. Lead
// holds Docket or Undocket, More the stage and control slots behind one
// disclosure, and Tail the last action, Close or Reopen. Every slot lands
// in exactly one group, in runSlots' order.
type runActionsVM struct {
	Lead, More, Tail []slotVM
}

// groupRunActions groups a staged run's slots for its header.
func groupRunActions(slots []slotVM) *runActionsVM {
	g := &runActionsVM{}
	for _, slot := range slots {
		switch slot.ID {
		case "docket":
			g.Lead = append(g.Lead, slot)
		case "close", "reopen":
			g.Tail = append(g.Tail, slot)
		default:
			g.More = append(g.More, slot)
		}
	}
	return g
}
