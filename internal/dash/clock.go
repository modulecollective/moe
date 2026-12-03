package dash

import (
	"time"
)

// PulseWorkflow is the retired pulse workflow's id, as BuildRows records it on
// a row.
const PulseWorkflow = "pulse"

// Clock is the board's top-line timestamp in the box's local zone:
// "Thu 26 Nov 14:07".
func Clock(now time.Time) string {
	return now.Local().Format("Mon 2 Jan 15:04")
}
