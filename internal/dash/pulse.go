package dash

import (
	"fmt"
	"io"
	"time"

	"github.com/modulecollective/moe/internal/cliout"
)

// PulseWorkflow is the survey's workflow id, as BuildRows records it on
// a row.
const PulseWorkflow = "pulse"

// Clock is the board's top-line timestamp in the box's local zone:
// "Thu 26 Nov 14:07". Both dashes' first line is the logo and this.
func Clock(now time.Time) string {
	return now.Local().Format("Mon 2 Jan 15:04")
}

// Pulse is the survey state and last sweep. The caller supplies serve
// status; the board supplies the last sweep.
type Pulse struct {
	// Status is the serve cluster line; empty renders "serve not running".
	Status string
	Quota  string
	// Last is the newest pulse run on the board, if any.
	Last *Row
}

// LastPulse returns the newest pulse run among rows. Rows carry each
// run's last journal activity, so this is the sweep the operator most
// recently heard from. That activity has one-second resolution, so two
// sweeps can tie; the later-minted slug wins a tie.
func LastPulse(rows []Row) *Row {
	var last *Row
	for i := range rows {
		r := &rows[i]
		if r.Workflow != PulseWorkflow {
			continue
		}
		if last == nil || r.When.After(last.When) ||
			r.When.Equal(last.When) && mintedAfter(r.Run, last.Run) {
			last = r
		}
	}
	return last
}

// mintedAfter reports whether pulse slug a was minted after b. Slugs are
// pulse-YYYY-MM-DD, then -2, -3, … for the same day, so the later date
// wins, then the longer slug (-10 after -9), then byte order.
func mintedAfter(a, b string) bool {
	const head = len("pulse-2006-01-02")
	if len(a) >= head && len(b) >= head && a[:head] != b[:head] {
		return a[:head] > b[:head]
	}
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return a > b
}

// RenderPulse writes the PULSE section the terminal boards open with:
// the serve state, quota admission and last completed sweep.
func RenderPulse(w io.Writer, now time.Time, p Pulse) {
	cliout.Printf(w, "PULSE\n")
	status := p.Status
	if status == "" {
		status = "serve not running"
	}
	if p.Last != nil {
		status += fmt.Sprintf(" · last pulse %s (%s)", HumanAgo(now, p.Last.When), p.Last.Run)
	}
	fmt.Fprintf(w, "  %s\n", status)
	if p.Quota != "" {
		fmt.Fprintf(w, "  %s\n", p.Quota)
	}
	fmt.Fprintln(w)
}
