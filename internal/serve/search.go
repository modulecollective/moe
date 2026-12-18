package serve

// Search over names and titles: every board row by project/run and its note
// (an intent's title lives there), project ids, lore titles,
// knowledge topics and twin doc names. Bodies are not searched; conversation
// text belongs to `moe archive --text`. A plain GET, so it works without
// script; with ?fragment=1 it returns the top results bare, for the nav's
// dropdown.

import (
	"cmp"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/twin"
)

const (
	searchCap      = 50
	searchDropdown = 8
)

type searchHit struct {
	Kind  string // "Run", "Intent", "Chore", "Project", "Lore", "Knowledge", "Twin"
	Label string // the slug-like name the hit is known by
	Title string // the human title, when it has one beyond the label
	URL   string
	// Row is a board hit's row as the board draws it, set for the results
	// page only; nil on library hits, which keep label and title.
	Row   *dashRowVM
	board *dash.Row // the board row a Run, Intent or Chore hit came from
	slug  string    // what slug matching reads, lowercased
	text  string    // everything matching reads, lowercased
	live  bool
	when  time.Time
	rank  int
}

type searchGroupVM struct {
	Kind string
	Hits []searchHit
}

// Runs is whether the group lists runs (runs and intents), which draw as
// run cards; chore registrations and every other kind stay plain rows.
func (g searchGroupVM) Runs() bool {
	return len(g.Hits) > 0 && g.Hits[0].Row != nil && g.Hits[0].board.Bucket != dash.BucketChores
}

type searchVM struct {
	Query  string
	Groups []searchGroupVM
	Total  int
	Rest   int
}

// searchItems is the corpus: the snapshot's rows and the library's names.
func (s *server) searchItems(now time.Time) []searchHit {
	var items []searchHit
	for _, r := range s.boardSnapshot(now).rows {
		key := r.Project + "/" + r.Run
		h := searchHit{Label: key, Title: r.Note, URL: rowURL(r), when: r.When, board: &r}
		switch r.Bucket {
		case dash.BucketActiveRuns:
			h.Kind, h.live = "Run", true
		case dash.BucketCompletedRuns, dash.BucketBacklog:
			h.Kind = "Run"
		case dash.BucketIntents:
			h.Kind = "Intent"
		case dash.BucketChores:
			h.Kind = "Chore"
		default:
			continue
		}
		items = append(items, h)
	}
	mds, _, _ := project.List(s.opts.Root)
	for _, md := range mds {
		items = append(items, searchHit{Kind: "Project", Label: md.ID, URL: "/projects/" + md.ID})
		for _, name := range listMarkdown(s.knowledgeTopicsDir(md.ID)) {
			topic := strings.TrimSuffix(name, ".md")
			items = append(items, searchHit{Kind: "Knowledge", Label: md.ID + "/" + topic, URL: "/projects/" + md.ID + "/knowledge/" + topic})
		}
		for _, name := range listMarkdown(twin.Dir(s.opts.Root, md.ID)) {
			doc := strings.TrimSuffix(name, ".md")
			items = append(items, searchHit{Kind: "Twin", Label: md.ID + "/" + doc, URL: "/projects/" + md.ID + "/twin/" + doc})
		}
	}
	dir := lore.Dir(s.opts.Root)
	for _, name := range listMarkdown(dir) {
		slug := strings.TrimSuffix(name, ".md")
		front, _ := splitFrontmatter(readFileString(filepath.Join(dir, name)))
		items = append(items, searchHit{Kind: "Lore", Label: slug, Title: front["title"], URL: "/lore/" + slug})
	}
	for i := range items {
		items[i].slug = strings.ToLower(items[i].Label)
		items[i].text = items[i].slug + " " + strings.ToLower(items[i].Title)
	}
	return items
}

// searchFor matches every whitespace-separated term, case-insensitively,
// and orders slug-prefix matches first, then other slug matches, then
// title-only matches; within each, live work first, then newest.
func searchFor(items []searchHit, q string) []searchHit {
	terms := strings.Fields(strings.ToLower(q))
	if len(terms) == 0 {
		return nil
	}
	var out []searchHit
	for _, it := range items {
		ok := true
		for _, t := range terms {
			if !strings.Contains(it.text, t) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		it.rank = 2
		for _, t := range terms {
			leaf := it.slug[strings.LastIndexByte(it.slug, '/')+1:]
			switch {
			case strings.HasPrefix(it.slug, t) || strings.HasPrefix(leaf, t):
				it.rank = 0
			case strings.Contains(it.slug, t) && it.rank > 1:
				it.rank = 1
			}
		}
		out = append(out, it)
	}
	slices.SortStableFunc(out, func(a, b searchHit) int {
		if c := cmp.Compare(a.rank, b.rank); c != 0 {
			return c
		}
		if a.live != b.live {
			if a.live {
				return -1
			}
			return 1
		}
		if c := b.when.Compare(a.when); c != 0 {
			return c
		}
		return cmp.Compare(a.Label, b.Label)
	})
	return out
}

func (s *server) handleSearch(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	hits := searchFor(s.searchItems(now), q)
	if r.URL.Query().Get("fragment") != "" {
		w.Header().Set("Cache-Control", "no-store")
		s.render(w, r, "search_fragment.html", struct {
			Query string
			Hits  []searchHit
			More  bool
		}{q, hits[:min(len(hits), searchDropdown)], len(hits) > searchDropdown})
		return
	}
	vm := searchVM{Query: q, Total: len(hits)}
	if len(hits) > searchCap {
		vm.Rest = len(hits) - searchCap
		hits = hits[:searchCap]
	}
	// Grouped by kind, in the order the first hit of each kind ranked.
	for _, h := range hits {
		if h.board != nil {
			row := newDashRowVM(now, *h.board)
			h.Row = &row
		}
		i := slices.IndexFunc(vm.Groups, func(g searchGroupVM) bool { return g.Kind == h.Kind })
		if i < 0 {
			vm.Groups = append(vm.Groups, searchGroupVM{Kind: h.Kind})
			i = len(vm.Groups) - 1
		}
		vm.Groups[i].Hits = append(vm.Groups[i].Hits, h)
	}
	s.renderPage(w, r, "search.html", pageMeta{Title: "Search", Current: "search"}, vm)
}
