package serve

// Hover help for the web UI's controls: one sentence each on what a
// press does, rendered as a native title attribute so nothing shows
// until asked for. TestEveryActionChipHasATitle keeps every control wired.

// tips is keyed by the control's bare word. The three families — run
// controls, the docket, ship routes — share no words, and the
// controls arrive from the CLI as opaque strings, so an unknown word
// renders an empty title rather than failing the page.
var tips = map[string]string{
	// Run controls (internal/runcontrol's kinds).
	"pause":   "Stop this run after its current step. It stays stopped until you resume it.",
	"handoff": "Stop this run after its current step so you can take it over in a terminal. This page then shows the command to continue it.",
	"finish":  "Run the remaining stages unattended and ship. Takes effect after the current step; does not start an idle run.",
	"resume":  "Let this run continue. It starts again at the next docket ride, not right away.",

	"hold-merge":    "Keep this run's PR from merging automatically until you release it.",
	"release-merge": "Let this run's PR merge automatically again.",

	// Ship routes (project.Ships).
	"pr":    "Finished runs open a pull request and wait for it to merge.",
	"merge": "Finished runs merge straight into the default branch.",

	// The Board's Docket entries; the run page's slot uses the same words.
	"undocket": undocketTip,

	// Operator input; the run page's input box.
	"input": "Give the run input it reads on its next turn. When it is waiting for input, this answers it. Input does not stop the run.",
}

// hints are the run header's More panel lines: what an enabled control
// does, short enough for a phone row. Keyed like tips.
var hints = map[string]string{
	"pause":         "Stop after this step until you resume.",
	"resume":        "Continue at the next docket ride.",
	"handoff":       "Pause so you can continue in a terminal.",
	"finish":        "Run remaining stages unattended and ship.",
	"hold-merge":    "Keep the PR from merging automatically.",
	"release-merge": "Let the PR merge automatically again.",
}

// tip is the template func behind title="{{tip .}}".
func tip(name string) string { return tips[name] }

// Advance's title names the stage it approves, so it is built beside the
// slot in runSlots rather than looked up.

func advanceTip(stage string) string {
	return "Approve the " + stage + " stage as it stands. The run moves on to the next stage the next time it is picked up."
}

// advanceAnyTip is Advance's title when the next stage is not one the web
// can approve, so there is no stage name to put in it.
const advanceAnyTip = "Approve the current stage as it stands. The run moves on to the next stage the next time it is picked up."

const (
	closeRunTip     = "Close this run without shipping."
	closeCaptureTip = "Close this and take it off the board."
	reopenIntentTip = "Put this closed intent back on the board. Work linked to it stays linked."
	reopenRunTip    = "Open a new parked run from this design. This run stays in Closed."
	editTip         = "Edit the text."
	editBriefTip    = "Edit the brief. Open while the run is in progress, design is still next and no session holds the run."
	docketTip       = "Put this on the docket: the machine starts docketed work in order."
	undocketTip     = "Take this off the docket. A ride in flight keeps going."
)
