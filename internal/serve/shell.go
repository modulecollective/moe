package serve

// The shell every full page renders inside: the side nav (search, the
// create gesture, destinations, projects, library, recents, and a read-only
// serve status foot) and the page header. Its dynamic sections come from one
// nav snapshot serve keeps, so a page render pays for at most one board
// gather and a non-board page usually pays for none.

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
)

// recentCount is how many runs the nav's Recents lists.
const recentCount = 8

// pageMeta is what a page tells the shell about itself.
type pageMeta struct {
	// Title is the page heading and the document title.
	Title string
	// Crumbs is the path above the title; the last crumb is the page itself
	// and carries no link. Empty for a top-level destination.
	Crumbs []crumb
	// Current is the nav key that gets aria-current: "chat", "board",
	// "input", "projects", "lore", "usage", "serve", "search", "new", or
	// "project:<id>" for a hub.
	Current string
	// Chat loads the conversation client; Composer loads the page composer.
	Chat     bool
	Composer bool
}

// shellVM is the shell's template input.
type shellVM struct {
	pageMeta
	Nav        navVM
	Clock      string
	ClockTitle string
	Query      string
	RootKey    string
}

type navVM struct {
	InputCount int
	Projects   []navProjectVM
	Recents    []navRecentVM
	Serve      navServeVM
}

type navProjectVM struct {
	ID      string
	Live    bool
	Badge   string
	Current bool
}

type navRecentVM struct {
	ID    string
	URL   string
	Mark  string // "blocked", "asking" or ""
	Title string // the row note, as a hover
}

type navServeVM struct {
	State  string // "Armed" or "Unarmed"
	Dot    string // status dot class
	Detail string // "Next sweep 4m"
	Paused string // "Sweeps paused until Tue 14:02"
	Agent  string // "Claude until Tue 14:02" while a temporary default holds
}

// navSnapshot is the board as the nav last saw it. The sampler refreshes it
// on every observed change; a render older than the cadence refreshes it on
// demand.
type navSnapshot struct {
	at             time.Time
	rows           []dash.Row
	projectCount   int
	activeProjects int
	err            error
	nav            navVM
}

type navCache struct {
	mu   sync.Mutex
	snap *navSnapshot
	// gathers counts board gathers, for tests.
	gathers int
}

// boardSnapshot returns the nav snapshot, gathering the board when the held
// one is older than the sampler cadence. This is every page's only board
// gather.
func (s *Server) boardSnapshot(now time.Time) *navSnapshot {
	s.navCache.mu.Lock()
	defer s.navCache.mu.Unlock()
	if snap := s.navCache.snap; snap != nil && now.Sub(snap.at) < boardCadence && snap.err == nil {
		return snap
	}
	return s.gatherSnapshotLocked(now)
}

// refreshSnapshot regathers unconditionally: the sampler saw a change.
func (s *Server) refreshSnapshot() {
	s.navCache.mu.Lock()
	defer s.navCache.mu.Unlock()
	s.gatherSnapshotLocked(time.Now())
}

// staleSnapshot makes the next read regather: a write just landed.
func (s *Server) staleSnapshot() {
	s.navCache.mu.Lock()
	defer s.navCache.mu.Unlock()
	if s.navCache.snap != nil {
		s.navCache.snap.at = time.Time{}
	}
}

func (s *Server) gatherSnapshotLocked(now time.Time) *navSnapshot {
	snap := &navSnapshot{at: now}
	if s.opts.GatherDash != nil {
		s.navCache.gathers++
		snap.rows, snap.projectCount, snap.activeProjects, _, snap.err = s.opts.GatherDash("")
		if snap.err != nil {
			s.logf("nav gather: %v", snap.err)
		}
	}
	snap.nav = s.buildNav(now, snap.rows)
	s.navCache.snap = snap
	return snap
}

func (s *Server) gatherCount() int {
	s.navCache.mu.Lock()
	defer s.navCache.mu.Unlock()
	return s.navCache.gathers
}

// buildNav derives the nav's dynamic sections from one board snapshot.
func (s *Server) buildNav(now time.Time, rows []dash.Row) navVM {
	var nav navVM
	asking := map[string]bool{}
	waiting, errs := input.Scan(s.opts.Root, "")
	for _, err := range errs {
		s.logf("nav input: %v", err)
	}
	for _, wt := range waiting {
		if wt.Entry.Open() {
			nav.InputCount++
			asking[wt.Project+"/"+wt.Run] = true
		}
	}
	live := map[string]bool{}
	for _, r := range rows {
		if r.Bucket == dash.BucketActiveRuns && r.RunningDoc != "" {
			live[r.Project] = true
		}
	}
	if mds, _, err := project.List(s.opts.Root); err == nil {
		for _, md := range mds {
			if md.ID == project.RootID {
				continue
			}
			p := navProjectVM{ID: md.ID, Live: live[md.ID]}
			if m := project.ModeOf(md); m != project.ModeAuto {
				p.Badge = sentence(string(m))
			}
			nav.Projects = append(nav.Projects, p)
		}
	}
	var recent []dash.Row
	for _, r := range rows {
		if r.Bucket == dash.BucketActiveRuns || r.Bucket == dash.BucketCompletedRuns {
			recent = append(recent, r)
		}
	}
	slices.SortStableFunc(recent, func(a, b dash.Row) int { return b.When.Compare(a.When) })
	for _, r := range recent[:min(len(recent), recentCount)] {
		key := r.Project + "/" + r.Run
		item := navRecentVM{ID: key, URL: "/run/" + key, Title: r.Note}
		switch {
		case asking[key]:
			item.Mark = "asking"
		case r.StageBlocked:
			item.Mark = "blocked"
		}
		nav.Recents = append(nav.Recents, item)
	}
	return nav
}

// navServe is the foot's read-only status: armed or not, the next sweep, a
// sweep pause, a temporary agent default.
func (s *Server) navServe(now time.Time) navServeVM {
	panel := s.activity.panel(now.UTC())
	vm := navServeVM{State: "Unarmed", Dot: "dot-idle"}
	if panel.Armed {
		vm.State, vm.Dot = "Armed", "dot-live"
		if panel.NextSweep != "" {
			vm.Detail = "Next sweep " + panel.NextSweep
		}
	}
	if ex := serveExceptions(panel); len(ex) > 0 {
		vm.Dot = "dot-warn"
		vm.Detail = strings.TrimPrefix(vm.Detail+" · ", " · ") + sentence(strings.Join(ex, " · "))
	}
	if panel.Pause.Active {
		vm.Paused = "Sweeps paused until " + panel.Pause.Until
		vm.Dot = "dot-warn"
	}
	if a := defaultAgentView(s.opts.Root, now); a.Current != "reset" && a.Current != "" {
		vm.Agent = sentence(a.Current) + " until " + a.Until
	}
	return vm
}

// rootKey names this bureaucracy for browser storage keys.
func (s *Server) rootKey() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s.opts.Root)))
}

// shell assembles the shell for one render, marking the current project.
func (s *Server) shell(r *http.Request, meta pageMeta) shellVM {
	now := time.Now()
	nav := s.boardSnapshot(now).nav
	projects := slices.Clone(nav.Projects)
	for i := range projects {
		projects[i].Current = meta.Current == "project:"+projects[i].ID
	}
	nav.Projects = projects
	// The serve status is read per render: it is in-process state and the
	// agent record, cheap next to the board gather the snapshot saves.
	nav.Serve = s.navServe(now)
	return shellVM{
		pageMeta:   meta,
		Nav:        nav,
		Clock:      now.Local().Format("15:04"),
		ClockTitle: dash.Clock(now),
		Query:      r.URL.Query().Get("q"),
		RootKey:    s.rootKey(),
	}
}

// renderPage renders a full page inside the shell. With ?live=1 it renders
// only the live regions: the nav's, then the page's own when the page
// defines "<name>:live". Same view model, smaller wire.
func (s *Server) renderPage(w http.ResponseWriter, r *http.Request, name string, meta pageMeta, page any) {
	data := struct {
		Shell shellVM
		Page  any
	}{s.shell(r, meta), page}
	if r.URL.Query().Get("live") == "1" {
		var buf bytes.Buffer
		if err := s.tmpl.ExecuteTemplate(&buf, "nav_live", data.Shell); err != nil {
			s.logf("template nav_live: %v", err)
		}
		if t := s.tmpl.Lookup(name + ":live"); t != nil {
			if err := t.Execute(&buf, data); err != nil {
				s.logf("template %s:live: %v", name, err)
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(buf.Bytes())
		return
	}
	s.render(w, r, name, data)
}

// --- words ------------------------------------------------------------

// sentence capitalises the first letter and turns underscores into spaces.
func sentence(s string) string {
	s = strings.ReplaceAll(s, "_", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// relTime is a time as the pages print it: a relative form under a week
// ("now", "3m", "2h", "Tue"), else a date ("Nov 15, 2025"). title is the
// exact local time for the hover.
func relTime(now, t time.Time) (text, title string) {
	if t.IsZero() {
		return "", ""
	}
	t, now = t.Local(), now.Local()
	title = t.Format("Mon Jan 2, 2006 15:04")
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "now", title
	case d < time.Hour:
		return itoa(int(d.Minutes())) + "m", title
	case d < 24*time.Hour:
		return itoa(int(d.Hours())) + "h", title
	case d < 7*24*time.Hour:
		return t.Format("Mon"), title
	}
	return t.Format("Jan 2, 2006"), title
}

// until is a future deadline as helper text: "Tue 14:02".
func until(t time.Time) string {
	return t.Local().Format("Mon 15:04")
}

func itoa(n int) string { return strconv.Itoa(n) }

// statusVM is one status as the pages show it: a one- or two-word label, a
// dot colour, and the rest of the detail in muted text.
type statusVM struct {
	Label  string
	Dot    string
	Detail string
}

// phaseWords maps every phase and state the control overlay, the owner
// report and the run record can emit to its label and dot. Matched as a
// prefix of the summary's first part; the remainder becomes detail.
var phaseWords = []struct {
	prefix, label, dot string
}{
	{"waiting for operator", "Waiting", "dot-warn"},
	{"awaiting operator", "Waiting", "dot-warn"},
	{"agent running", "Running", "dot-live"},
	{"admission", "Starting", "dot-live"},
	{"quota wait", "Quota wait", "dot-warn"},
	{"settling", "Settling", "dot-live"},
	{"between stages", "Between stages", "dot-idle"},
	{"shipping", "Shipping", "dot-live"},
	{"handed off", "Handed off", "dot-warn"},
	{"held", "Held", "dot-warn"},
	{"pause pending", "Pausing", "dot-warn"},
	{"handoff pending", "Handing off", "dot-warn"},
	{"finish pending", "Finishing", "dot-live"},
	{"finishing", "Finishing", "dot-live"},
	{"park pending", "Parking", "dot-warn"},
	{"recovery required", "Recovery", "dot-fail"},
	{"owner unreachable", "Unreachable", "dot-fail"},
	{"owner unknown", "Unknown", "dot-fail"},
	{"owned", "Owned", "dot-idle"},
	{"control record unreadable", "Unreadable", "dot-fail"},
	{"local receipts unreadable", "Unreadable", "dot-fail"},
	{"automatic merge held", "Merge held", "dot-warn"},
	{"merge held", "Merge held", "dot-warn"},
	{"in_progress", "Active", "dot-idle"},
	{"pushed", "Pushed", "dot-live"},
	{"merged", "Merged", "dot-done"},
	{"closed", "Closed", "dot-done"},
	{"promoted", "Promoted", "dot-done"},
	{"blocked", "Blocked", "dot-fail"},
}

// displayStatus turns a raw status summary ("agent running build 3m ago ·
// held") into its label, dot and detail. An unknown phase prints in words,
// underscores as spaces, with a neutral dot.
func displayStatus(raw string) statusVM {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "_", " "))
	if raw == "" {
		return statusVM{}
	}
	first, rest, _ := strings.Cut(raw, " · ")
	for _, p := range phaseWords {
		prefix := strings.ReplaceAll(p.prefix, "_", " ")
		if first != prefix && !strings.HasPrefix(first, prefix+" ") {
			continue
		}
		detail := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(first[len(prefix):]), "—"))
		if rest != "" {
			if detail != "" {
				detail += " · "
			}
			detail += rest
		}
		return statusVM{Label: p.label, Dot: p.dot, Detail: detail}
	}
	return statusVM{Label: sentence(first), Dot: "dot-idle", Detail: rest}
}

// dict builds a map from alternating keys and values, so a partial can take
// more than one argument.
func dict(kv ...any) (map[string]any, error) {
	if len(kv)%2 != 0 {
		return nil, fmt.Errorf("dict: odd argument count")
	}
	m := make(map[string]any, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict: key %v is not a string", kv[i])
		}
		m[k] = kv[i+1]
	}
	return m, nil
}
