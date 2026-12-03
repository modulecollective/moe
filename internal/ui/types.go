// Package ui is moe ui's terminal console: a board pane with selection
// and panes for selected details/editing and recent messages, plus a
// command line. It owns the event loop, selection, panes, the key
// decoder and the text buffer, and nothing else: what is on the board,
// what an item's details say and what an action does all come from the
// caller (internal/cli) as plain data and one callback. The package
// imports no workflow policy, and no terminal type leaves it.
//
// One goroutine owns the model and is the only writer to the terminal.
// Input, board refreshes and mutation results arrive on channels as
// complete values; mutations run one at a time on a worker so the board
// stays live while a write waits on the repository lock.
package ui

import (
	"strings"
	"time"
)

// ItemKind is what a board entry is.
type ItemKind int

const (
	ItemRun ItemKind = iota
	ItemIdea
	ItemIntent
	ItemChore
)

// Item is one selectable board entry. Project, Run and Bucket identify
// the occurrence: a capture with an open edit session appears twice,
// once per bucket.
type Item struct {
	Project, Run string
	Bucket       int
	Kind         ItemKind
	// Line is the board line the item is painted on.
	Line int
	// Detail is what the detail pane shows, one fact per line. Plain
	// text; the console makes it safe to paint.
	Detail []string
	// Body is a capture's canvas (ideas and intents), or a chore's
	// definition in its editable text form.
	Body string
	// Status is an intent's status.md, kept by the pulse beside the
	// operator's canvas. Shown under the canvas, never part of Body:
	// Body seeds the edit draft, and status is not the operator's text.
	Status string
	// Editable: an open capture whose body can be edited, closed and —
	// for ideas — tagged; or a chore whose definition can be edited,
	// deleted and opened now.
	Editable bool
	// Notes: the run takes operator notes.
	Notes bool
	// Controls: run controls (pause, handoff, park, finish, resume) apply.
	Controls bool
	// PushedPR is eligible for automatic merge controls.
	PushedPR    bool
	MergeHoldID string
	// Question is the open question the operator would answer, if any.
	Question *Question
	// Generation is the live owner's generation when one answered; a
	// park and a terminal reveal are bound to it.
	Generation string
	// HoldRevision is the hold a resume is rendered against.
	HoldRevision int
	// Terminal: the live owner reported a Rex terminal to reveal.
	Terminal bool
}

// Label is the item's project/run.
func (it Item) Label() string { return it.Project + "/" + it.Run }

// Question is an open operator question, by its id in the input record.
type Question struct {
	ID   int
	Text string
}

// Art is a bounded set of frames for a span of the pinned overview: the
// activity chart, whose live star changes from frame to frame. One frame
// never animates.
type Art struct {
	Start, Height int        // explicit zero-based line span in the overview
	Frames        [][]string // identical dimensions; already styled by the renderer
}

// Board is one complete board: its painted lines and the items on them,
// ordered by Line.
type Board struct {
	// OverridesRevision is the one revision of the overrides record behind
	// both the sweep switch and the agent default.
	OverridesRevision int
	PauseSummary      string
	PauseError        string
	// AgentLabel is optional Console metadata for a set global default.
	AgentLabel   string
	AgentSummary string
	AgentError   string
	// Banner, Clock and Overview are trusted renderer output, separate
	// from scrolling lines. The title row puts Clock at its right edge.
	Banner string
	Clock  string
	// Overview renders the pinned overview for a terminal cols wide: its
	// lines and the animated span within them. The console calls it when
	// a board arrives and on resize, and keeps the result; it never needs
	// to know what the overview is. nil means no overview.
	Overview func(cols int) ([]string, Art)
	Lines    []string
	Items    []Item
	// Issues are current observation failures, without captured text. Unchanged issues are logged once.
	Issues                        []string
	ProjectFilter, WorkflowFilter string
	// Header is board context (filters, observation time and subscriptions).
	Header string
	// Seq increases with every board the caller builds; the console
	// ignores an older one arriving late.
	Seq uint64
	At  time.Time
}

// ActionKind is a mutation the console asks the caller to make.
type ActionKind int

const (
	ActNote ActionKind = iota
	ActAnswer
	ActControl
	ActCreate
	ActEdit
	ActClose
	ActTag
	ActReveal
	// The chore actions. ActChoreEdit carries Expected, the text form
	// the editor opened; ActChoreOpen opens the chore's run and starts
	// nothing.
	ActChoreCreate
	ActChoreEdit
	ActChoreDelete
	ActChoreOpen
	ActAgent
	ActServePause
)

// Action is one mutation, bound to the identity it was captured against
// when the operator committed to it. The console never retargets it.
type Action struct {
	Pause bool
	Agent string
	// OverridesRevision is the overrides revision the board showed.
	OverridesRevision int
	Kind              ActionKind
	Project, Run      string
	// Text is a note, answer or capture body.
	Text string
	// QuestionID binds an answer to the question it answers.
	QuestionID int
	// Control is pause, handoff, park, finish or resume; RequestID is
	// kept across an uncertain outcome so a retry reads back rather than
	// asking twice.
	Control   string
	RequestID string
	// Generation binds a park (and a reveal) to the owner it addressed;
	// HoldRevision binds a resume to the hold that was shown.
	Generation   string
	HoldRevision int
	MergeHoldID  string
	Reason       string
	// Expected is the capture body, or the chore text form, an edit
	// started from.
	Expected string
	// Workflow is the capture workflow to create (idea, intent), or the
	// tag's workflow ("" untags). DesignOnly narrows an sdlc tag.
	Workflow   string
	DesignOnly bool
	// Client is the Rex app client a reveal targets, once chosen.
	Client string
}

// Result is what became of an Action.
type Result struct {
	OK bool
	// Uncertain: the outcome is unknown. Lines carry the readback; the
	// console keeps the draft and asks before a new submission.
	Uncertain bool
	// Changed: a capture edit refused because the canvas moved on.
	Changed bool
	Message string
	Lines   []string
	// Choices asks the operator to pick a Rex client for a reveal.
	Choices []Choice
	// RequestID is the control request id used, for a retry.
	RequestID string
	// Opened is the run an ActChoreOpen created, to select it.
	Opened string
}

// Choice is one option in a pick list.
type Choice struct{ ID, Label string }

func outcomeWord(r Result) string {
	switch {
	case r.OK:
		return "done"
	case r.Uncertain:
		return "outcome unknown"
	}
	return "failed"
}

func (a Action) describe() string {
	target := a.Project + "/" + a.Run
	switch a.Kind {
	case ActNote:
		return "note to " + target
	case ActAnswer:
		return "answer to " + target
	case ActControl:
		return a.Control + " " + target
	case ActCreate:
		return "create " + a.Workflow + " " + target
	case ActEdit:
		return "edit " + target
	case ActClose:
		return "close " + target
	case ActTag:
		return strings.TrimSpace(tagLabel(a.Workflow, a.DesignOnly) + " " + target)
	case ActReveal:
		return "reveal " + target
	case ActChoreCreate:
		return "add chore " + target
	case ActChoreEdit:
		return "edit chore " + target
	case ActChoreDelete:
		return "delete chore " + target
	case ActChoreOpen:
		return "open a run for chore " + target
	case ActServePause:
		return "set global automatic sweep pause"
	case ActAgent:
		return "set global default agent: " + a.Agent
	}
	return target
}
