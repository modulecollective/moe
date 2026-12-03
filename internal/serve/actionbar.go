package serve

// Where actions live: an action on a thing lives in the action bar of that
// thing's page. This file holds the shapes the bar and the settings rows
// render — segmented controls, switches and slots — and the run page's slot
// set, which comes from one function of the run's kind so the bar does not
// change shape with state. An action that applies to the kind but not to the
// run right now renders disabled with its reason; one that does not apply to
// the kind is never there.

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
)

func strconvItoa(n int) string { return strconv.Itoa(n) }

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
// on the run's kind — capture (idea or intent), a staged workflow with or
// without controls, or a kind the web has no actions for — and each slot's
// availability on the run's state.
func (s *Server) runSlots(projectID, slug, nextStage string, md *run.Metadata, status runStatusVM) []slotVM {
	base := "/run/" + projectID + "/" + slug
	open := md.Status == run.StatusInProgress
	notOpen := "This run is " + sentenceLower(md.Status) + "."
	if dash.IsCapture(md.Workflow) {
		noun := md.Workflow
		edit := slotVM{ID: "edit", Label: "Edit", Kind: "link", Href: base + "/edit", Title: editTip, Primary: true}
		if !open {
			edit.Reason = "Only an open " + noun + " can be edited."
		}
		out := []slotVM{edit}
		if md.Workflow == dash.IdeaWorkflow {
			out = append(out, s.tagSlot(base, md))
		}
		closeSlot := slotVM{ID: "close", Label: "Close", Kind: "post", Href: base + "/close", Title: closeCaptureTip, Destructive: true}
		switch md.Status {
		case run.StatusInProgress:
		case run.StatusClosed:
			closeSlot.Label, closeSlot.Href, closeSlot.Destructive = "Reopen", base+"/reopen", false
			closeSlot.Title = reopenIdeaTip
			if md.Workflow == dash.IntentWorkflow {
				closeSlot.Title = reopenIntentTip
			}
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
			adv.Title = advanceTip(nextStage)
		} else {
			adv.Title = "Approve the current stage's canvas so the next pickup starts at the following stage."
		}
		out = append(out, adv)
	}
	if ui.Control {
		out = append(out, controlSlots(base, status)...)
	}
	if ui.Close && !ui.Perpetual {
		c := slotVM{ID: "close", Label: "Close", Kind: "post", Href: base + "/close", Title: closeRunTip, Destructive: true}
		if !open {
			c.Reason = notOpen
		}
		out = append(out, c)
	}
	return out
}

func sentenceLower(s string) string { return strings.ReplaceAll(s, "_", " ") }

// tagSlot is an idea's licence: a menu of the workflows it may be tagged
// for, with or without the design-only narrowing, and Untag once tagged.
func (s *Server) tagSlot(base string, md *run.Metadata) slotVM {
	slot := slotVM{ID: "tag", Label: "Tag", Kind: "menu", Title: "License the machine to start this idea."}
	if md.PromoteTo != "" {
		slot.Label = "Tagged"
		slot.Title = "Tagged " + md.PromoteTo
		if md.DesignOnly {
			slot.Title += ", design only"
		}
	}
	if md.Status != run.StatusInProgress {
		slot.Reason = "Only an open idea can be tagged."
		return slot
	}
	if len(s.opts.TagWorkflows) == 0 && md.PromoteTo == "" {
		slot.Reason = "No workflow accepts tagged ideas."
		return slot
	}
	for _, wf := range s.opts.TagWorkflows {
		current := wf == md.PromoteTo
		if !current || md.DesignOnly {
			slot.Menu = append(slot.Menu, menuItemVM{Label: wf, Href: base + "/tag?workflow=" + url.QueryEscape(wf), Title: tagTip(wf)})
		}
		if !current || !md.DesignOnly {
			slot.Menu = append(slot.Menu, menuItemVM{Label: wf + ", design only", Href: base + "/tag?workflow=" + url.QueryEscape(wf) + "&design_only=1", Title: tagDesignOnlyTip})
		}
	}
	if md.PromoteTo != "" {
		slot.Menu = append(slot.Menu, menuItemVM{Label: "Untag", Href: base + "/untag", Title: untagTip})
	}
	return slot
}

// controlSlots are the run-control positions: pause or resume, hand off,
// park, finish, and hold or release merge. Availability is the observation's
// own action list; everything else is disabled with its reason.
func controlSlots(base string, st runStatusVM) []slotVM {
	var actions []string
	reason := "This run is not live."
	if st.Control != nil {
		actions = st.Control.Actions
		reason = "Not available in this run's state."
	}
	has := func(a string) bool { return slices.Contains(actions, a) }
	form := func(id, label, action, title string) slotVM {
		slot := slotVM{ID: id, Label: label, Kind: "post", Href: st.ControlURL, Title: title}
		if st.Control == nil {
			return slot
		}
		reqID := st.ControlID
		if action == "hold-merge" || action == "release-merge" {
			reqID += "-" + action
		}
		slot.Hidden = []hiddenField{{"action", action}, {"id", reqID}, {"revision", strconvItoa(st.Control.Revision)}}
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
	park := form("park", "Park", "park", tip("park"))
	if !has("park") {
		park.Reason = reason
		if st.Control != nil && !has("resume") {
			park.Reason = "No owner is working this run."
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
	return []slotVM{pause, handoff, park, finish, merge}
}
