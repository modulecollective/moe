package serve

// The shell every full page renders inside: the side nav (search, the
// create gesture, destinations, recents, and a read-only serve status foot)
// and the page header. Its dynamic sections come from one nav snapshot
// serve keeps, so a page render pays for at most one board gather and a
// non-board page usually pays for none.

import (
	"bytes"
	"cmp"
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
)

// The nav's Recents list is runs and ideas, newest first: recentCap rows
// by default, and each Show more asks for recentStep more through the
// page's ?recents=N.
const (
	recentCap  = 20
	recentStep = 20
)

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
	// Chat loads the conversation client.
	Chat bool
}

// shellVM is the shell's template input.
type shellVM struct {
	pageMeta
	Nav navVM
	// InProjects marks the nav's Projects entry current on the index and on
	// every project's own pages.
	InProjects bool
	Clock      string
	ClockTitle string
	Query      string
	RootKey    string
}

type navVM struct {
	InputCount int
	// Recents is every recent row in the snapshot; shell cuts it to the
	// page's cap.
	Recents []navRecentVM
	// More is the Show more link: this page with a longer Recents list.
	// Empty when every row shows.
	More  string
	Serve navServeVM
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
	Detail string // "Next ride 4m"
	Paused string // "Rides paused"
	Agent  string // "Claude default" while a global default is set
	// Title is the link's tooltip: the state and every line set below it,
	// so the collapsed rail, which shows only the dot, still says it.
	Title string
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
	var recent []dash.Row
	for _, r := range rows {
		switch r.Bucket {
		case dash.BucketActiveRuns, dash.BucketBacklog, dash.BucketCompletedRuns:
			recent = append(recent, r)
		}
	}
	slices.SortStableFunc(recent, func(a, b dash.Row) int { return b.When.Compare(a.When) })
	for _, r := range recent {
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
// sweep pause, a global agent default.
func (s *Server) navServe(now time.Time) navServeVM {
	panel := s.activity.panel(now.UTC())
	vm := navServeVM{State: "Unarmed", Dot: "dot-idle"}
	if panel.Armed {
		vm.State, vm.Dot = "Armed", "dot-live"
		if panel.NextRide != "" {
			vm.Detail = "Next ride " + panel.NextRide
		}
	}
	if ex := serveExceptions(panel); len(ex) > 0 {
		vm.Dot = "dot-warn"
		vm.Detail = strings.TrimPrefix(vm.Detail+" · ", " · ") + sentence(strings.Join(ex, " · "))
	}
	if panel.Pause.Active {
		vm.Paused = "Rides paused"
		vm.Dot = "dot-warn"
	}
	if a := defaultAgentView(s.opts.Root); a.Current != "reset" && a.Current != "" {
		vm.Agent = sentence(a.Current) + " default"
	}
	vm.Title = vm.State
	for _, line := range []string{vm.Detail, vm.Paused, vm.Agent} {
		if line != "" {
			vm.Title += " · " + line
		}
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
	// The serve status is read per render: it is in-process state and the
	// agent record, cheap next to the board gather the snapshot saves.
	nav.Serve = s.navServe(now)
	if n := recentsCap(r); len(nav.Recents) > n {
		nav.Recents = nav.Recents[:n]
		// A page rendered in answer to a POST (a conflict screen) may have
		// no GET at its URL to ask again.
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			nav.More = moreURL(r, "recents", n+recentStep)
		}
	}
	return shellVM{
		pageMeta:   meta,
		Nav:        nav,
		InProjects: meta.Current == "projects" || strings.HasPrefix(meta.Current, "project:"),
		Clock:      now.Local().Format("15:04"),
		ClockTitle: dash.Clock(now),
		Query:      r.URL.Query().Get("q"),
		RootKey:    s.rootKey(),
	}
}

// recentsCap reads the page's ?recents=N. Absent, unparseable or below one
// falls back to the default; there is no upper clamp, as with
// completedCap.
func recentsCap(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("recents"))
	if err != nil || n < 1 {
		return recentCap
	}
	return n
}

// moreURL is this page asking for n rows of one capped list: the path and
// query kept, key set to n, and live and fragment dropped so neither a live
// response nor a show-more fragment hands back a link to itself. Recents
// asks with "recents", the Closed section with "completed".
func moreURL(r *http.Request, key string, n int) string {
	q := r.URL.Query()
	q.Del("live")
	q.Del("fragment")
	q.Set(key, strconv.Itoa(n))
	return r.URL.EscapedPath() + "?" + q.Encode()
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

func itoa(n int) string { return strconv.Itoa(n) }

// statusVM is one status as the pages show it: a one- or two-word label, a
// dot colour, and the rest of the detail in muted text.
type statusVM struct {
	Label  string
	Dot    string
	Detail string
	// Title is the whole account behind the word, for hover: every part's
	// phrase, where Detail shows at most one short reason.
	Title string
}

// The four status words a live run shows, most urgent last. Every phase,
// hold and request the control overlay, the owner report and the run
// record can emit folds into one of them; the specific phrase stays as
// muted detail.
const (
	wordStopped  = "Stopped"   // nothing runs it and nothing asks
	wordRunning  = "Running"   // an owner is working and will carry on by itself
	wordNeedsYou = "Needs you" // it cannot move until the operator acts
	wordBroken   = "Broken"    // moe cannot tell what is happening
	// wordParked is an open idea's word: captured, waiting to be promoted
	// or docketed, with no stages of its own to run.
	wordParked = "Parked"
	// wordClosed is every finished row's word on the Board: merged,
	// promoted, closed or abandoned alike; its stage says which.
	wordClosed = "Closed"
)

// statusRank orders the words by urgency: a summary with parts of several
// kinds shows the most urgent.
var statusRank = map[string]int{wordStopped: 1, wordRunning: 2, wordNeedsYou: 3, wordBroken: 4}

// statusDot is each word's dot.
var statusDot = map[string]string{wordParked: "dot-idle", wordStopped: "dot-idle", wordRunning: "dot-live", wordNeedsYou: "dot-warn", wordBroken: "dot-fail"}

// phaseWords maps every phrase the control overlay, the owner report and
// the run record can emit to its word and the plain detail it leaves.
// Matched as a prefix of one " · " part; the remainder joins the detail.
// A record state that is not a live state (pushed, merged, closed,
// promoted) keeps its own word.
var phaseWords = []struct {
	prefix, label, detail string
}{
	{"waiting for operator", wordNeedsYou, "asking to continue"},
	{"awaiting operator", wordNeedsYou, "asking to continue"},
	{"agent running", wordRunning, ""},
	{"admission", wordRunning, "starting"},
	{"quota wait", wordRunning, "waiting for quota"},
	{"settling", wordRunning, "saving the turn"},
	{"between stages", wordRunning, "between stages"},
	{"shipping", wordRunning, "shipping"},
	{"handed off", wordNeedsYou, "handed off"},
	{"held", wordNeedsYou, "paused"},
	{"pause pending", wordRunning, "pausing after this turn"},
	{"handoff pending", wordRunning, "handing off after this turn"},
	{"finish pending", wordRunning, "finishing through push"},
	{"finishing", wordRunning, "finishing through push"},
	{"park pending", wordRunning, "stopping after this turn"},
	{"recovery required", wordNeedsYou, "recovery required"},
	{"owner unreachable", wordBroken, "owner unreachable"},
	{"owner unknown", wordBroken, "owner unknown"},
	{"owned", wordRunning, "owned"},
	{"control record unreadable", wordBroken, "control record unreadable"},
	{"local receipts unreadable", wordBroken, "local receipts unreadable"},
	{"automatic merge held", wordNeedsYou, "merge held"},
	{"merge held", wordNeedsYou, "merge held"},
	{"blocked", wordNeedsYou, "blocked"},
	{"in_progress", wordStopped, ""},
	{"pushed", "Pushed", ""},
	{"merged", "Merged", ""},
	{"closed", "Closed", ""},
	{"promoted", "Promoted", ""},
}

// recordDot is the dot of a record state that keeps its own word.
var recordDot = map[string]string{"Pushed": "dot-live", "Merged": "dot-done", "Closed": "dot-done", "Promoted": "dot-done"}

// displayStatus turns a raw status summary ("finish pending · agent running
// build 3m ago") into one of the four words and its dot. The line stays
// glanceable: Detail is one short reason, and only for Needs you and
// Broken, where it says what to do; Title carries every part's phrase
// ("finishing through push · build 3m ago"). An unknown phrase prints as
// its own word, underscores as spaces.
func displayStatus(raw string) statusVM {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "_", " "))
	if raw == "" {
		return statusVM{}
	}
	var out statusVM
	var full []string
	short := ""
	for _, part := range strings.Split(raw, " · ") {
		label, brief, detail := "", "", part
		for _, p := range phaseWords {
			prefix := strings.ReplaceAll(p.prefix, "_", " ")
			if part != prefix && !strings.HasPrefix(part, prefix+" ") {
				continue
			}
			label, brief = p.label, p.detail
			after := strings.TrimSpace(part[len(prefix):])
			rest := strings.TrimSpace(strings.TrimPrefix(after, "—"))
			switch {
			case p.detail == "":
				detail = rest
			case rest == "":
				detail = p.detail
			case strings.HasPrefix(after, "—"):
				detail = p.detail + " — " + rest
			default:
				detail = p.detail + " " + rest
			}
			break
		}
		if label == "" && out.Label == "" && len(full) == 0 {
			// Nothing recognised leads: say what it said, not a guess.
			label, detail = sentence(part), ""
		}
		if statusRank[label] > statusRank[out.Label] || (out.Label == "" && label != "") {
			out.Label, short = label, brief
		}
		if detail != "" && !slices.Contains(full, detail) {
			full = append(full, detail)
		}
	}
	out.Dot = cmp.Or(statusDot[out.Label], recordDot[out.Label], "dot-idle")
	if out.Label == wordNeedsYou || out.Label == wordBroken {
		out.Detail = short
	}
	out.Title = strings.Join(full, " · ")
	return out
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
