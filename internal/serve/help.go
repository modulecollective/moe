package serve

// Hover help for the web UI's action chips: one sentence each on what a
// press does, rendered as a native title attribute so nothing shows
// until asked for. TestEveryActionChipHasATitle keeps every chip wired.

// tips is keyed by the chip's bare word. The three families — run
// controls, project modes, ship routes — share no words, and the
// controls arrive from the CLI as opaque strings, so an unknown word
// renders an empty title rather than failing the page.
var tips = map[string]string{
	// Run controls (internal/runcontrol's kinds).
	"pause":   "Stop this run after its current step. It stays stopped until you resume it.",
	"handoff": "Stop this run after its current step so you can take it over in a terminal. This page then shows the command to continue it.",
	"park":    "Ask the agent to stop after its current step. The run is not held, so a later sweep may pick it up again.",
	"finish":  "Run the remaining stages unattended and ship. Takes effect after the current step; does not start an idle run.",
	"resume":  "Let this run continue. It starts again at the next sweep, not right away.",

	"hold-merge":    "Keep this run's PR from merging automatically until you release it.",
	"release-merge": "Let this run's PR merge automatically again.",

	// Project modes (project.Modes).
	"paused": "MoE starts no new work in this project.",
	"auto":   "MoE may start this project's next piece of work on its own. The default.",

	// Ship routes (project.Ships).
	"pr":    "Finished runs open a pull request and wait for it to merge.",
	"merge": "Finished runs merge straight into the default branch.",

	// Operator input; answer renders in two templates.
	"answer": "Answer the open question. The run reads it on its next turn.",
}

// tip is the template func behind title="{{tip .}}".
func tip(name string) string { return tips[name] }

// The run page's chips carry composed labels ("advance past build",
// "tag sdlc, design only"), so their titles are built beside the label
// at each runAction construction site rather than looked up.

func advanceTip(stage string) string {
	return "Approve the " + stage + " stage as it stands. The run moves on to the next stage the next time it is picked up."
}

// advanceAnyTip is Advance's title when the next stage is not one the web
// can approve, so there is no stage name to put in it.
const advanceAnyTip = "Approve the current stage as it stands. The run moves on to the next stage the next time it is picked up."

func tagTip(wf string) string {
	return "Let MoE start this idea as a " + wf + " run on its own and carry it through to shipping."
}

const (
	closeRunTip      = "Close this run without shipping. Its followups and feedback are still collected."
	closeCaptureTip  = "Close this and take it off the board."
	reopenIdeaTip    = "Put this closed idea back on the board."
	reopenIntentTip  = "Put this closed intent back on the board. Work linked to it stays linked."
	editTip          = "Edit the text."
	tagMenuTip       = "Let MoE start this idea on its own."
	untagTip         = "Take back that permission. MoE will not start this idea on its own."
	tagDesignOnlyTip = "Let MoE run the design stage on its own, then wait for you."
)
