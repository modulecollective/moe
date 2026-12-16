// Package serve — the token-spend report as a page.
//
// Same report `moe usage` prints, same package behind it
// (internal/usage): the totals strip, the workflow/stage/model buckets,
// and one row per run linking to that run's page. Read-only, so it
// serves on an unarmed serve like the rest of the browse routes.
//
// internal/usage is imported directly rather than crossing the seam as
// an Options callback, the same way input and runopen are: the report
// needs nothing from the workflow registry, so a callback would only be
// indirection.
package serve

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/usage"
)

// defaultUsageWindow matches `moe usage --since`'s default, so the page
// and the terminal answer the same question when neither is told
// otherwise.
const defaultUsageWindow = "30d"

// usageNum is one numeric table cell: the humanized string a reader sees, and
// the raw value the sort script compares. They are separate on purpose —
// the script never parses "147.3M", so the display can stay compact
// without the column sorting lexically. V is empty where there is no
// number to give (an unpriced dash, an untimed run), and those cells
// sort to the bottom whichever way the column points.
type usageNum struct {
	Text string
	V    string
}

func usageTokens(n int64) usageNum {
	return usageNum{Text: usage.HumanTokens(n), V: strconv.FormatInt(n, 10)}
}

func usageCount(n int) usageNum {
	return usageNum{Text: strconv.Itoa(n), V: strconv.Itoa(n)}
}

// usageNotional pairs a rendered cost string with the figure behind it. A
// dash means nothing in the row was priced, so there is no value to
// sort on; a starred figure is partial but still sortable.
func usageNotional(text string, dollars float64) usageNum {
	if text == "—" {
		return usageNum{Text: text}
	}
	return usageNum{Text: text, V: strconv.FormatFloat(dollars, 'f', 2, 64)}
}

// usageWhen renders a run's last activity as a date, sorting on unix
// seconds. An untimed run — nothing in the journal dates it — shows a
// dash and sorts last, which is where run order already puts it.
func usageWhen(t time.Time) usageNum {
	if t.IsZero() {
		return usageNum{Text: "—"}
	}
	return usageNum{Text: t.Local().Format("2006-01-02"), V: strconv.FormatInt(t.Unix(), 10)}
}

type usageVM struct {
	// Project is the current filter, empty for the board-wide view; it
	// drives the crumb and the select's current option.
	Project  string
	Projects []string
	// Since is the window as the operator typed it, echoed back into the
	// form so a reload keeps it.
	Since       string
	Transcripts int

	Totals   usageTotalsVM
	Buckets  []usageBucketVM
	Runs     []usageRunVM
	Unpriced []usageUnpricedVM
	Untimed  int
	Starred  bool

	Calendar usageCalendarVM
}

type usageTotalsVM struct {
	Steps    usageNum
	Input    usageNum
	Output   usageNum
	Total    usageNum
	Notional usageNum
}

type usageBucketVM struct {
	Workflow string
	Stage    string
	Model    string
	Runs     usageNum
	Steps    usageNum
	CacheW   usageNum
	CacheR   usageNum
	Output   usageNum
	Notional usageNum
}

type usageRunVM struct {
	Key      string
	URL      string
	Workflow string
	Stages   usageNum
	Steps    usageNum
	Input    usageNum
	Output   usageNum
	Total    usageNum
	Notional usageNum
	Last     usageNum
}

type usageUnpricedVM struct {
	Model  string
	Tokens string
}

// handleUsage renders the spend report. Both query params are optional
// and both mirror the CLI's flags: ?project scopes it (the project hub
// links here that way, which is the whole per-project story — there is
// no separate page), ?since sets the report window in the same grammar
// --since takes. A malformed window is a 400 rather than a silent
// zero-length window, matching the CLI's exit 2.
//
// The yearly calendar above the report always covers the last year,
// whatever the window. A report whose window already reaches the
// calendar's start feeds it directly; a shorter one leaves a placeholder
// the page script fills from ?fragment=calendar, so the ordinary 30-day
// page never waits on a year of transcripts. ?calendar=1 renders the year
// inline for a browser without script.
func (s *server) handleUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	projectID := q.Get("project")
	if projectID != "" {
		if !s.requireProject(w, r, projectID) {
			return
		}
	}
	now := time.Now()
	calStart := calendarStart(now)
	if q.Get("fragment") == "calendar" {
		w.Header().Set("Cache-Control", "no-store")
		cal, err := s.usageCalendar(projectID, now, calStart)
		if err != nil {
			s.logf("usage: calendar: %v", err)
			http.Error(w, "Couldn't load the yearly heatmap.", http.StatusInternalServerError)
			return
		}
		s.render(w, r, "usage_calendar", cal)
		return
	}
	since := q.Get("since")
	if since == "" {
		since = defaultUsageWindow
	}
	window, err := chore.ParseDuration(since)
	if err != nil {
		http.Error(w, "usage: since "+since+": "+err.Error(), http.StatusBadRequest)
		return
	}
	meta := pageMeta{Title: "Usage", Current: "usage"}
	if projectID != "" {
		meta.Crumbs = projectCrumbs(projectID, crumb{Label: "Usage"})
	}
	// The shell's live refresh swaps only the nav here: the page defines
	// no live region, so the report — and above all the year — would be
	// gathered for nothing.
	if q.Get("live") == "1" {
		s.renderPage(w, r, "usage.html", meta, nil)
		return
	}

	cutoff := now.Add(-window)
	rep, err := usage.Gather(s.opts.Root,
		usage.Filter{Project: projectID, Cutoff: cutoff}, s.syncWriter())
	if err != nil {
		http.Error(w, "usage: "+err.Error(), http.StatusInternalServerError)
		return
	}
	vm := s.newUsageVM(rep, projectID, since)
	switch {
	case !cutoff.After(calStart):
		vm.Calendar = newUsageCalendar(rep.ByDay, rep.Untimed, now)
	case q.Get("calendar") == "1":
		cal, err := s.usageCalendar(projectID, now, calStart)
		if err != nil {
			s.logf("usage: calendar: %v", err)
			cal = pendingUsageCalendar(projectID, since, true)
		}
		vm.Calendar = cal
	default:
		vm.Calendar = pendingUsageCalendar(projectID, since, false)
	}
	s.renderPage(w, r, "usage.html", meta, vm)
}

// usageCalendar gathers the year back to calStart for one scope. The
// scan memo makes a repeat cheap, and widening from the report's window
// re-parses only transcripts the memo has not seen.
func (s *server) usageCalendar(projectID string, now, calStart time.Time) (usageCalendarVM, error) {
	rep, err := usage.Gather(s.opts.Root,
		usage.Filter{Project: projectID, Cutoff: calStart}, s.syncWriter())
	if err != nil {
		return usageCalendarVM{}, err
	}
	return newUsageCalendar(rep.ByDay, rep.Untimed, now), nil
}

func (s *server) newUsageVM(rep usage.Report, projectID, since string) usageVM {
	unpriced := rep.UnpricedTokens()
	vm := usageVM{
		Project:     projectID,
		Projects:    s.projectIDs(),
		Since:       since,
		Transcripts: rep.Transcripts,
		Totals: usageTotalsVM{
			Steps:    usageCount(rep.Total.Steps),
			Input:    usageTokens(usage.Input(rep.Total)),
			Output:   usageTokens(rep.Total.Output),
			Total:    usageTokens(usage.Tokens(rep.Total)),
			Notional: usageNotional(usage.Notional(rep.Dollars, rep.Total, unpriced), rep.Dollars),
		},
		Untimed: rep.Untimed,
		Starred: rep.Starred(),
	}
	for _, b := range rep.Buckets {
		cost, _ := usage.NotionalCost(b.Model, b.Usage)
		vm.Buckets = append(vm.Buckets, usageBucketVM{
			Workflow: b.Workflow,
			Stage:    b.Stage,
			Model:    b.Model,
			Runs:     usageCount(b.Runs),
			Steps:    usageCount(b.Usage.Steps),
			CacheW:   usageTokens(b.Usage.CacheWrite),
			CacheR:   usageTokens(b.Usage.CacheRead),
			Output:   usageTokens(b.Usage.Output),
			Notional: usageNotional(usage.ModelNotional(b.Model, b.Usage), cost),
		})
	}
	// rep.Runs is already in run order — last activity, newest first —
	// which is the page's default. A click on a header re-sorts in the
	// browser; nothing here reorders.
	for _, rn := range rep.Runs {
		vm.Runs = append(vm.Runs, usageRunVM{
			Key:      rn.Key(),
			URL:      "/run/" + rn.Project + "/" + rn.ID,
			Workflow: rn.Workflow,
			Stages:   usageCount(rn.Stages),
			Steps:    usageCount(rn.Usage.Steps),
			Input:    usageTokens(usage.Input(rn.Usage)),
			Output:   usageTokens(rn.Usage.Output),
			Total:    usageTokens(usage.Tokens(rn.Usage)),
			Notional: usageNotional(usage.Notional(rn.Dollars, rn.Usage, rn.Unpriced), rn.Dollars),
			Last:     usageWhen(rn.Last),
		})
	}
	for _, model := range slices.Sorted(maps.Keys(rep.Unpriced)) {
		vm.Unpriced = append(vm.Unpriced, usageUnpricedVM{
			Model:  model,
			Tokens: usage.HumanTokens(rep.Unpriced[model]),
		})
	}
	return vm
}

// projectIDs backs the filter select. A project.List failure leaves the
// select with nothing but "all projects" and a log line — the page's job
// is the report, and a broken registry shouldn't take it down.
func (s *server) projectIDs() []string {
	mds, _, err := project.List(s.opts.Root)
	if err != nil {
		s.logf("usage: project list: %v", err)
		return nil
	}
	out := make([]string, 0, len(mds))
	for _, p := range mds {
		out = append(out, p.ID)
	}
	return out
}
