package contextuse

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
)

// RenderHygiene is the default view: who reads what, then what the
// steering offers that nobody opens and whether the twin fits through
// the result cap. Lore read counts come from sessions, so they are only
// bureaucracy-wide when sessions spans every project.
func RenderHygiene(w io.Writer, sessions []Session, inv Inventory, projects []string) {
	rateTable(w, len(sessions), adoptionRows(sessions, false), false)

	loreReads := counts(sessions, func(s Session) []string { return s.Lore })
	// Count inventory entries, not distinct read keys: a glob ("*") or a
	// scratch board's lore file a test-stage drive opened is a read key
	// with no entry behind it.
	read := 0
	for _, name := range inv.Lore {
		if loreReads[name] > 0 || loreReads[strings.TrimSuffix(name, ".md")] > 0 {
			read++
		}
	}
	fmt.Fprintf(w, "\nLORE  %d entries, %d read by these sessions\n", len(inv.Lore), read)
	unreadAndTop(w, inv.Lore, loreReads)

	for _, p := range projects {
		var ps []Session
		for _, s := range sessions {
			if s.Project == p {
				ps = append(ps, s)
			}
		}
		if topics := inv.Knowledge[p]; len(topics) > 0 || inv.IndexLines[p] > 0 {
			reads := counts(ps, func(s Session) []string { return s.Topics })
			own := map[string]int{}
			for k, n := range reads {
				if name, ok := strings.CutPrefix(k, p+"/"); ok {
					own[name] = n
				}
			}
			index := 0
			for _, s := range ps {
				if s.Index {
					index++
				}
			}
			fmt.Fprintf(w, "\nKNOWLEDGE  %s: index %d lines, read in %d of %d sessions; %d topics\n",
				p, inv.IndexLines[p], index, len(ps), len(topics))
			unreadAndTop(w, topics, own)
		}
		if docs := inv.Twin[p]; len(docs) > 0 {
			total := 0
			for _, d := range docs {
				total += d.Tokens()
			}
			fmt.Fprintf(w, "\nTWIN  %s: ~%s tokens across %d docs; codex result cap ~%s\n",
				p, kTokens(total), len(docs), kTokens(CodexResultCapTokens))
			tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			for _, d := range docs {
				fmt.Fprintf(tw, "  %s\t%d lines\t~%s tokens", d.Name, d.Lines, kTokens(d.Tokens()))
				if d.Tokens() > CodexResultCapTokens {
					fmt.Fprint(tw, "\tover the cap")
				}
				fmt.Fprintln(tw)
			}
			tw.Flush()
		}
	}
}

type BackendReport struct {
	Sessions int         `json:"session_count"`
	Rows     []Adoption  `json:"rows"`
	Misses   []NamedMiss `json:"named_misses"`
}

type NamedMiss struct {
	Agent string `json:"agent"`
	Path  string `json:"path"`
	Count int    `json:"count"`
}

// ByBackend groups adoption by backend and local calendar month.
func ByBackend(sessions []Session) BackendReport {
	report := BackendReport{Sessions: len(sessions), Rows: adoptionRows(sessions, true)}
	type miss struct{ agent, path string }
	misses := map[miss]int{}
	for _, s := range sessions {
		for _, path := range s.Misses {
			misses[miss{s.Agent, path}]++
		}
	}
	for k, n := range misses {
		report.Misses = append(report.Misses, NamedMiss{k.agent, k.path, n})
	}
	sort.Slice(report.Misses, func(i, j int) bool {
		a, b := report.Misses[i], report.Misses[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Agent != b.Agent {
			return a.Agent < b.Agent
		}
		return a.Path < b.Path
	})
	return report
}

func RenderByBackend(w io.Writer, report BackendReport) {
	rateTable(w, report.Sessions, report.Rows, true)
	if len(report.Misses) == 0 {
		return
	}
	fmt.Fprintf(w, "\nNAMED MISSES  (path as written; most frequent first)\n")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for i, r := range report.Misses {
		if i == 20 {
			fmt.Fprintf(tw, "  …\t%d more\t\n", len(report.Misses)-20)
			break
		}
		fmt.Fprintf(tw, "  %s\t%d\t%s\n", r.Agent, r.Count, r.Path)
	}
	tw.Flush()
}

// RenderSessions writes one JSON object per session, for hand review.
func RenderSessions(w io.Writer, sessions []Session) error {
	enc := json.NewEncoder(w)
	for _, s := range sessions {
		if err := enc.Encode(s); err != nil {
			return err
		}
	}
	return nil
}

// Adoption records counts of sessions reaching each context kind.
// Truncated is measured over Reads, not Sessions.
type Adoption struct {
	Agent     string `json:"agent"`
	Kind      string `json:"kind"`
	Period    string `json:"period,omitempty"`
	Sessions  int    `json:"sessions"`
	Skill     int    `json:"skill"`
	Any       int    `json:"any"`
	Index     int    `json:"index"`
	Topic     int    `json:"topic"`
	Lore      int    `json:"lore"`
	Twin      int    `json:"twin"`
	Intent    int    `json:"intent"`
	Prior     int    `json:"prior"`
	Truncated int    `json:"truncated"`
	Reads     int    `json:"reads"`
	Miss      int    `json:"miss"`
}

func adoptionRows(sessions []Session, byPeriod bool) []Adoption {
	type key struct{ agent, period, kind string }
	groups := map[key][]Session{}
	for _, s := range sessions {
		k := key{agent: s.Agent, kind: "stage"}
		if s.Pulse() {
			k.kind = "pulse"
		}
		if byPeriod {
			k.period = "untimed"
			if !s.When.IsZero() {
				k.period = s.When.Local().Format("2006-01")
			}
		}
		groups[k] = append(groups[k], s)
	}
	keys := make([]key, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.agent != b.agent {
			return a.agent < b.agent
		}
		if a.kind != b.kind {
			return a.kind > b.kind // stage before pulse
		}
		return a.period < b.period
	})

	rows := make([]Adoption, 0, len(keys))
	for _, k := range keys {
		ss := groups[k]
		count := func(pred func(Session) bool) int {
			n := 0
			for _, s := range ss {
				if pred(s) {
					n++
				}
			}
			return n
		}
		reads, trunc := 0, 0
		for _, s := range ss {
			reads += s.Reads
			trunc += s.Truncated
		}
		rows = append(rows, Adoption{
			Agent: k.agent, Kind: k.kind, Period: k.period, Sessions: len(ss),
			Skill:     count(func(s Session) bool { return s.Skill }),
			Any:       count(Session.DeepRead),
			Index:     count(func(s Session) bool { return s.Index }),
			Topic:     count(func(s Session) bool { return len(s.Topics) > 0 }),
			Lore:      count(func(s Session) bool { return len(s.Lore) > 0 }),
			Twin:      count(func(s Session) bool { return len(s.Twin) > 0 }),
			Intent:    count(func(s Session) bool { return len(s.Intents) > 0 }),
			Prior:     count(func(s Session) bool { return len(s.PriorRuns) > 0 }),
			Truncated: trunc, Reads: reads,
			Miss: count(func(s Session) bool { return len(s.Misses) > 0 }),
		})
	}
	return rows
}

func rateTable(w io.Writer, total int, rows []Adoption, byPeriod bool) {
	fmt.Fprintf(w, "SESSIONS  %d transcripts; share reading each kind of context at least once\n", total)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	head := "AGENT\tKIND\t"
	if byPeriod {
		head += "PERIOD\t"
	}
	fmt.Fprintln(tw, head+"N\tSKILL\tANY\tINDEX\tTOPIC\tLORE\tTWIN\tINTENT\tPRIOR\tTRUNC\tMISS\t")
	for _, r := range rows {
		prefix := r.Agent + "\t" + r.Kind + "\t"
		if byPeriod {
			prefix += r.Period + "\t"
		}
		n := r.Sessions
		fmt.Fprintf(tw, "%s%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t\n", prefix, n,
			pct(r.Skill, n), pct(r.Any, n), pct(r.Index, n), pct(r.Topic, n), pct(r.Lore, n),
			pct(r.Twin, n), pct(r.Intent, n), pct(r.Prior, n), pct(r.Truncated, r.Reads), pct(r.Miss, n))
	}
	tw.Flush()
}

// counts is how many sessions touched each key.
func counts(sessions []Session, keys func(Session) []string) map[string]int {
	out := map[string]int{}
	for _, s := range sessions {
		for _, k := range keys(s) {
			out[k]++
		}
	}
	return out
}

// unreadAndTop lists what nobody read (the prune candidates) and the
// ten most-read entries. A "*" key — a glob read — is not an entry.
func unreadAndTop(w io.Writer, inventory []string, reads map[string]int) {
	var unread []string
	for _, name := range inventory {
		if reads[name] == 0 && reads[strings.TrimSuffix(name, ".md")] == 0 {
			unread = append(unread, name)
		}
	}
	fmt.Fprintf(w, "  unread (%d):\n", len(unread))
	for _, name := range unread {
		fmt.Fprintf(w, "    %s\n", name)
	}
	type row struct {
		name string
		n    int
	}
	var top []row
	for name, n := range reads {
		if name != "*" {
			top = append(top, row{name, n})
		}
	}
	sort.Slice(top, func(i, j int) bool {
		if top[i].n != top[j].n {
			return top[i].n > top[j].n
		}
		return top[i].name < top[j].name
	})
	if len(top) > 10 {
		top = top[:10]
	}
	if len(top) > 0 {
		fmt.Fprintf(w, "  most read (sessions):\n")
	}
	for _, r := range top {
		fmt.Fprintf(w, "    %5d  %s\n", r.n, r.name)
	}
}

func pct(n, of int) string {
	if of == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(of))
}

func kTokens(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}
