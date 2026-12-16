// Package serve — the yearly token calendar on the Usage page.
//
// One square per server-local day for the last year, shaded by the day's
// whole token count. The data is usage.Report.ByDay, the same per-day
// totals the CLI prints as BY DAY; nothing here reads a transcript.
package serve

import (
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/modulecollective/moe/internal/usage"
)

// calWeeks is the calendar's width: 52 complete weeks and the current one.
const calWeeks = 53

// calWeekdays labels the rows, Sunday first. Only every other row carries
// a label, as on GitHub's calendar.
var calWeekdays = [7]string{"", "Mon", "", "Wed", "", "Fri", ""}

// Calendar states. Ready carries the grid; pending is the placeholder the
// page script fills from ?fragment=calendar; failed is a gather that
// could not answer, which shows no squares rather than zero squares.
const (
	calReady   = "ready"
	calPending = "pending"
	calFailed  = "failed"
)

type usageCalendarVM struct {
	State string
	// Heading is the comma-grouped sum of the displayed days.
	Heading string
	Total   int64
	// Range is the inclusive span the grid covers, start to today.
	Range  string
	Months []usageCalMonthVM
	Rows   []usageCalRowVM
	// Untimed is how many transcripts in scope have no date and so sit on
	// no square.
	Untimed int
	// Src is the fragment URL the page script fetches while pending; Link
	// is the script-free full page that renders the grid inline.
	Src  string
	Link string
}

// usageCalMonthVM is one month label over Span week columns. An empty
// Label still takes its columns, so the labels after it stay aligned.
type usageCalMonthVM struct {
	Label string
	Span  int
}

// usageCalRowVM is one weekday across all 53 weeks.
type usageCalRowVM struct {
	Label string
	Cells []usageCalCellVM
}

// usageCalCellVM is one square. A blank (a future day in the current
// week) has no Date and renders inert.
type usageCalCellVM struct {
	Date   string
	Tokens int64
	Level  int
	Label  string
	Today  bool
}

// calendarStart is local midnight on the Sunday 52 weeks before the
// Sunday of now's week, in now's location. Dates are walked as civil
// dates so a DST change never moves a square.
func calendarStart(now time.Time) time.Time {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return today.AddDate(0, 0, -int(today.Weekday())-7*(calWeeks-1))
}

// newUsageCalendar lays byDay out on the year ending at now. Keys outside
// the year are ignored and a missing day is zero.
func newUsageCalendar(byDay map[string]usage.Day, untimed int, now time.Time) usageCalendarVM {
	start := calendarStart(now)
	todayKey := now.Format("2006-01-02")
	vm := usageCalendarVM{State: calReady, Untimed: untimed}
	vm.Rows = make([]usageCalRowVM, 7)
	for i := range vm.Rows {
		vm.Rows[i] = usageCalRowVM{Label: calWeekdays[i], Cells: make([]usageCalCellVM, calWeeks)}
	}

	var positive []int64
	done := false
	for w := range calWeeks {
		for d := range 7 {
			if done {
				continue
			}
			day := start.AddDate(0, 0, 7*w+d)
			key := day.Format("2006-01-02")
			tokens := usage.Tokens(byDay[key].Usage)
			vm.Rows[d].Cells[w] = usageCalCellVM{
				Date:   key,
				Tokens: tokens,
				Label:  tokenCount(tokens) + " on " + day.Format("January 2, 2006"),
				Today:  key == todayKey,
			}
			vm.Total += tokens
			if tokens > 0 {
				positive = append(positive, tokens)
			}
			done = key == todayKey
		}
	}

	// Four relative shades: a day's level is the share of active days at
	// or below it, in quarters, so one outlier cannot wash out the rest.
	slices.Sort(positive)
	n := len(positive)
	for d := range vm.Rows {
		for w := range vm.Rows[d].Cells {
			c := &vm.Rows[d].Cells[w]
			if c.Tokens <= 0 {
				continue
			}
			r, _ := slices.BinarySearch(positive, c.Tokens+1)
			c.Level = (4*r + n - 1) / n
		}
	}

	vm.Heading = tokenCount(vm.Total) + " in the last year"
	vm.Range = start.Format("Jan 2, 2006") + " – " + now.Format("Jan 2, 2006")
	vm.Months = calendarMonths(start)
	return vm
}

// calendarMonths labels each month above its first Sunday, plus the
// partial month the grid opens in. A label with fewer than two columns
// of room is left blank rather than crowding its neighbour.
func calendarMonths(start time.Time) []usageCalMonthVM {
	var out []usageCalMonthVM
	for w := range calWeeks {
		sunday := start.AddDate(0, 0, 7*w)
		if w == 0 || sunday.Day() <= 7 {
			out = append(out, usageCalMonthVM{Label: sunday.Format("Jan")})
		}
		out[len(out)-1].Span++
	}
	for i := range out {
		if out[i].Span < 2 {
			out[i].Label = ""
		}
	}
	return out
}

// pendingUsageCalendar is the placeholder for a report whose window does
// not reach back a year: the page script fetches the grid, and the link
// renders it inline without script.
func pendingUsageCalendar(projectID, since string, failed bool) usageCalendarVM {
	src := url.Values{"fragment": {"calendar"}}
	link := url.Values{"since": {since}, "calendar": {"1"}}
	if projectID != "" {
		src.Set("project", projectID)
		link.Set("project", projectID)
	}
	vm := usageCalendarVM{State: calPending, Src: "/usage?" + src.Encode(), Link: "/usage?" + link.Encode()}
	if failed {
		vm.State = calFailed
	}
	return vm
}

// tokenCount is n comma-grouped with its noun: "1 token", "18,652,134
// tokens".
func tokenCount(n int64) string {
	if n == 1 {
		return "1 token"
	}
	return groupDigits(n) + " tokens"
}

func groupDigits(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := s[0] == '-'
	if neg {
		s = s[1:]
	}
	var out []byte
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}
