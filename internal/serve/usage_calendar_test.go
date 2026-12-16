package serve

import (
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/transcript"
	"github.com/modulecollective/moe/internal/usage"
)

// calZone is a zone with both DST changes inside every calendar year, so
// a walk that added 24-hour durations instead of civil days would skip or
// repeat a square.
func calZone(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	return loc
}

func calAt(t *testing.T, y int, m time.Month, d, hour int) time.Time {
	return time.Date(y, m, d, hour, 30, 0, 0, calZone(t))
}

func dayOf(tokens int64) usage.Day {
	return usage.Day{Usage: transcript.ModelUsage{Output: tokens}}
}

// cells walks the grid in date order — column by column, Sunday first —
// and returns the real squares and the count of blanks after them.
func cells(t *testing.T, vm usageCalendarVM) (real []usageCalCellVM, blanks int) {
	t.Helper()
	if len(vm.Rows) != 7 {
		t.Fatalf("rows = %d, want 7", len(vm.Rows))
	}
	for w := range calWeeks {
		for d := range 7 {
			if len(vm.Rows[d].Cells) != calWeeks {
				t.Fatalf("row %d has %d weeks, want %d", d, len(vm.Rows[d].Cells), calWeeks)
			}
			c := vm.Rows[d].Cells[w]
			if c.Date == "" {
				blanks++
				continue
			}
			if blanks > 0 {
				t.Fatalf("real day %s after a blank", c.Date)
			}
			real = append(real, c)
		}
	}
	return real, blanks
}

// TestCalendarSpanEndsOnEachWeekday: the year starts on the Sunday 52
// weeks before this week's, runs through today, and blanks only the rest
// of today's week — whichever weekday today is.
func TestCalendarSpanEndsOnEachWeekday(t *testing.T) {
	for _, tc := range []struct {
		name               string
		now                time.Time
		start, end         string
		realCells, blanks  int
		todayRow, todayCol int
	}{
		{"wednesday", calAt(t, 2026, time.December, 16, 9), "2025-12-14", "2026-12-16", 368, 3, 3, 52},
		{"sunday", calAt(t, 2026, time.December, 13, 0), "2025-12-14", "2026-12-13", 365, 6, 0, 52},
		{"saturday", calAt(t, 2026, time.December, 19, 23), "2025-12-14", "2026-12-19", 371, 0, 6, 52},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := calendarStart(tc.now)
			if got := start.Format("2006-01-02"); got != tc.start || start.Hour() != 0 || start.Weekday() != time.Sunday {
				t.Errorf("start = %v, want local midnight on Sunday %s", start, tc.start)
			}
			vm := newUsageCalendar(nil, 0, tc.now)
			real, blanks := cells(t, vm)
			if len(real) != tc.realCells || blanks != tc.blanks {
				t.Errorf("%d real cells and %d blanks, want %d and %d", len(real), blanks, tc.realCells, tc.blanks)
			}
			if real[0].Date != tc.start || real[len(real)-1].Date != tc.end {
				t.Errorf("grid runs %s to %s, want %s to %s", real[0].Date, real[len(real)-1].Date, tc.start, tc.end)
			}
			today := vm.Rows[tc.todayRow].Cells[tc.todayCol]
			if !today.Today || today.Date != tc.end {
				t.Errorf("today's square = %+v", today)
			}
			n := 0
			for _, c := range real {
				if c.Today {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%d squares marked today", n)
			}
		})
	}
}

// TestCalendarWalksCivilDays: every square is the day after the one
// before it, across both DST changes, month ends and a leap day, and each
// lands on its own weekday row.
func TestCalendarWalksCivilDays(t *testing.T) {
	for _, now := range []time.Time{
		calAt(t, 2026, time.December, 16, 9), // spring-forward March 8 and fall-back November 1, 2026
		calAt(t, 2028, time.March, 15, 1),    // February 29, 2028
	} {
		vm := newUsageCalendar(nil, 0, now)
		real, _ := cells(t, vm)
		seen := map[string]bool{}
		prev := time.Time{}
		for _, c := range real {
			d, err := time.Parse("2006-01-02", c.Date)
			if err != nil {
				t.Fatal(err)
			}
			if !prev.IsZero() && !d.Equal(prev.AddDate(0, 0, 1)) {
				t.Errorf("%s follows %s", c.Date, prev.Format("2006-01-02"))
			}
			prev = d
			seen[c.Date] = true
		}
		for d := range 7 {
			for _, c := range vm.Rows[d].Cells {
				if c.Date == "" {
					continue
				}
				day, _ := time.Parse("2006-01-02", c.Date)
				if int(day.Weekday()) != d {
					t.Errorf("%s is a %s on row %d", c.Date, day.Weekday(), d)
				}
			}
		}
		for _, want := range []string{"2026-03-08", "2026-11-01", "2028-02-29"} {
			if now.Year() == 2026 && want == "2028-02-29" || now.Year() == 2028 && want != "2028-02-29" {
				continue
			}
			if !seen[want] {
				t.Errorf("year to %s has no square for %s", now.Format("2006-01-02"), want)
			}
		}
	}
}

// TestCalendarMonthLabels: each month sits over its first Sunday, the
// partial opening month gets a label when it has two columns, and a
// month with one column of room gets none.
func TestCalendarMonthLabels(t *testing.T) {
	type seg = usageCalMonthVM
	for _, tc := range []struct {
		name string
		now  time.Time
		want []seg
	}{
		{"mockup year", calAt(t, 2026, time.December, 16, 9), []seg{
			{"Dec", 3}, {"Jan", 4}, {"Feb", 4}, {"Mar", 5}, {"Apr", 4}, {"May", 5}, {"Jun", 4},
			{"Jul", 4}, {"Aug", 5}, {"Sep", 4}, {"Oct", 4}, {"Nov", 5}, {"Dec", 2},
		}},
		// The grid opens on Sunday November 30, 2025 and December's first
		// Sunday is the next column, so November has one column and no label.
		{"one-column start", calAt(t, 2026, time.December, 1, 9), []seg{
			{"", 1}, {"Dec", 4}, {"Jan", 4}, {"Feb", 4}, {"Mar", 5}, {"Apr", 4}, {"May", 5},
			{"Jun", 4}, {"Jul", 4}, {"Aug", 5}, {"Sep", 4}, {"Oct", 4}, {"Nov", 5},
		}},
		// Today is the first Sunday of a month: the last column opens it
		// alone, so it gets no label either.
		{"one-column end", calAt(t, 2026, time.November, 1, 9), []seg{
			{"Nov", 5}, {"Dec", 4}, {"Jan", 4}, {"Feb", 4}, {"Mar", 5}, {"Apr", 4}, {"May", 5},
			{"Jun", 4}, {"Jul", 4}, {"Aug", 5}, {"Sep", 4}, {"Oct", 4}, {"", 1},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newUsageCalendar(nil, 0, tc.now).Months
			total := 0
			for _, m := range got {
				total += m.Span
			}
			if total != calWeeks {
				t.Errorf("months span %d columns, want %d", total, calWeeks)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("months = %v\nwant %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("months = %v\nwant %v", got, tc.want)
					break
				}
			}
		})
	}
}

func levelsOf(t *testing.T, vm usageCalendarVM) map[string]int {
	t.Helper()
	real, _ := cells(t, vm)
	out := map[string]int{}
	for _, c := range real {
		out[c.Date] = c.Level
	}
	return out
}

// TestCalendarLevelsAndSums: levels are relative ranks in quarters among
// active days; zero stays zero, ties share, a lone day is the top shade,
// and an outlier cannot flatten the rest. Days outside the year are not
// drawn and not summed.
func TestCalendarLevelsAndSums(t *testing.T) {
	now := calAt(t, 2026, time.December, 16, 9)

	t.Run("empty", func(t *testing.T) {
		vm := newUsageCalendar(map[string]usage.Day{}, 0, now)
		if vm.Heading != "0 tokens in the last year" || vm.Total != 0 {
			t.Errorf("heading %q total %d", vm.Heading, vm.Total)
		}
		for date, l := range levelsOf(t, vm) {
			if l != 0 {
				t.Errorf("%s level %d on an empty year", date, l)
			}
		}
	})

	t.Run("lone day", func(t *testing.T) {
		vm := newUsageCalendar(map[string]usage.Day{"2026-03-08": dayOf(1)}, 0, now)
		lv := levelsOf(t, vm)
		if lv["2026-03-08"] != 4 {
			t.Errorf("lone day level %d, want 4", lv["2026-03-08"])
		}
		if vm.Heading != "1 token in the last year" {
			t.Errorf("heading %q", vm.Heading)
		}
		for _, c := range vm.Rows[0].Cells {
			if c.Date == "2026-03-08" && c.Label != "1 token on March 8, 2026" {
				t.Errorf("label %q", c.Label)
			}
		}
	})

	t.Run("ranks, ties and an outlier", func(t *testing.T) {
		byDay := map[string]usage.Day{
			"2026-01-05": dayOf(10),
			"2026-01-06": dayOf(20),
			"2026-01-07": dayOf(20),
			"2026-01-08": dayOf(30),
			"2026-01-09": dayOf(40),
			"2026-01-10": dayOf(40),
			"2026-01-11": dayOf(50),
			"2026-01-12": dayOf(1_000_000_000_000),
			// Outside the year: neither drawn nor summed nor ranked.
			"2025-12-13": dayOf(5),
			"2026-12-17": dayOf(5),
			"untimed":    dayOf(5),
		}
		vm := newUsageCalendar(byDay, 3, now)
		lv := levelsOf(t, vm)
		// n = 8 active days; level = ceil(4r/8) where r counts days at or
		// below the value.
		want := map[string]int{
			"2026-01-05": 1, // r=1
			"2026-01-06": 2, // r=3, tie
			"2026-01-07": 2,
			"2026-01-08": 2, // r=4
			"2026-01-09": 3, // r=6, tie
			"2026-01-10": 3,
			"2026-01-11": 4, // r=7 → ceil(3.5)
			"2026-01-12": 4,
			"2026-01-13": 0,
		}
		for date, l := range want {
			if lv[date] != l {
				t.Errorf("%s level %d, want %d", date, lv[date], l)
			}
		}
		seen := map[int]bool{}
		for _, l := range lv {
			seen[l] = true
		}
		for l := range 5 {
			if !seen[l] {
				t.Errorf("no square at level %d", l)
			}
		}
		const sum = 10 + 20 + 20 + 30 + 40 + 40 + 50 + 1_000_000_000_000
		if vm.Total != sum || vm.Heading != "1,000,000,000,210 tokens in the last year" {
			t.Errorf("total %d heading %q", vm.Total, vm.Heading)
		}
		if vm.Untimed != 3 {
			t.Errorf("untimed = %d", vm.Untimed)
		}
		if vm.Range != "Dec 14, 2025 – Dec 16, 2026" {
			t.Errorf("range %q", vm.Range)
		}
	})

	t.Run("whole count", func(t *testing.T) {
		// Input, both cache buckets and output all count, priced or not.
		u := transcript.ModelUsage{Input: 1, CacheWrite: 20, CacheRead: 300, Output: 4000}
		vm := newUsageCalendar(map[string]usage.Day{"2026-09-19": {Usage: u, Unpriced: 4321}}, 0, now)
		if vm.Total != 4321 {
			t.Errorf("total = %d, want every bucket", vm.Total)
		}
		for _, c := range vm.Rows[6].Cells {
			if c.Date == "2026-09-19" && c.Label != "4,321 tokens on September 19, 2026" {
				t.Errorf("label %q", c.Label)
			}
		}
	})
}

func TestGroupDigits(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0", 7: "7", 999: "999", 1000: "1,000", 18652134: "18,652,134",
		2261759088: "2,261,759,088", -1234: "-1,234",
	} {
		if got := groupDigits(n); got != want {
			t.Errorf("groupDigits(%d) = %q, want %q", n, got, want)
		}
	}
}
