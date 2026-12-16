package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
)

// CanvasGate is the parsed gate metadata visible to the canvas and Diff.
type CanvasGate struct {
	Status      string
	ReviewFiles []rundiff.ReviewFile
}

type diffNomination struct{ Stage, Path, Reason string }

func (s *server) diffNominations(md *run.Metadata) []diffNomination {
	if s.opts.CanvasCheckout == nil || s.opts.CanvasGate == nil || md.Workflow != "sdlc" {
		return nil
	}
	var out []diffNomination
	seen := map[diffNomination]bool{}
	for _, source := range []struct{ stage, file string }{{"design", ""}, {"build", "code.md"}, {"review", ""}} {
		checkout, err := s.opts.CanvasCheckout(md.Project, md.ID, source.stage)
		if err != nil {
			continue
		}
		files, err := run.ReadCanvasFiles(checkout, md.Project, md.ID, source.stage)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.Name != source.file {
				continue
			}
			for _, item := range s.opts.CanvasGate(source.stage, f.Name, string(f.Body)).ReviewFiles {
				n := diffNomination{source.stage, item.Path, item.Reason}
				if !seen[n] {
					out, seen[n] = append(out, n), true
				}
			}
		}
	}
	return out
}

type diffIndexVM struct {
	Rows                          []*diffIndexRow
	Changed, Nominated, Commented int
	URL, SearchURL, Selected      string
	Fields                        []diffQueryField
}

type diffIndexRow struct {
	Path, OldPath, Href, BaseURL, Status, Word string
	Added, Removed, Comments                   int
	Binary, Selected, Omitted                  bool
	Reasons                                    []diffNomination
}

type diffQueryField struct{ Name, Value string }

type baseReaderVM struct {
	Path, Commit, Blob, Short, Lang, Note string
	Writable                              bool
	Back, BackLabel, Next                 string
	Rows                                  []rundiff.BaseLine
}

func diffPageQuery(r *http.Request) url.Values {
	q := r.URL.Query()
	for key := range q {
		switch key {
		case "at", "comment", "full", "view":
		default:
			q.Del(key)
		}
	}
	return q
}

func diffHref(p string, q url.Values) string {
	if enc := q.Encode(); enc != "" {
		return p + "?" + enc
	}
	return p
}

func baseFileHref(p string, q url.Values, file string, line, id int) string {
	params := make(url.Values, len(q)+2)
	for k, v := range q {
		params[k] = v
	}
	params.Set("file", file)
	if line > 1 {
		params.Set("line", strconv.Itoa(line))
	}
	href := diffHref(p, params)
	if id > 0 {
		href += fmt.Sprintf("#comment-%d", id)
	}
	return href
}

func baseCommentHref(p string, q url.Values, file string, line, id int) string {
	params := make(url.Values, len(q)+1)
	for k, v := range q {
		params[k] = v
	}
	params.Set("comment", strconv.Itoa(id))
	return baseFileHref(p, params, file, line, id)
}

func diffFilesIndex(r *http.Request, vm diffVM, d *rundiff.Diff, nominations []diffNomination) *diffIndexVM {
	q := diffPageQuery(r)
	idx := &diffIndexVM{URL: r.URL.Path, SearchURL: diffHref(r.URL.Path, q), Selected: r.URL.Query().Get("file"), Changed: len(d.Files)}
	for _, name := range []string{"at", "comment", "full", "view"} {
		for _, v := range q[name] {
			idx.Fields = append(idx.Fields, diffQueryField{name, v})
		}
	}

	old, next := map[string]*diffIndexRow{}, map[string]*diffIndexRow{}
	commentStarts := map[string]int{}
	comments := []*commentVM{}
	if vm.Comments != nil {
		for _, list := range [][]commentVM{vm.Comments.Items, vm.Comments.Away} {
			for i := range list {
				comments = append(comments, &list[i])
			}
		}
		slices.SortFunc(comments, func(a, b *commentVM) int { return a.ID - b.ID })
		for _, c := range comments {
			if c.Side == rundiff.Base && !c.Withdrawn {
				if _, ok := commentStarts[c.Path]; !ok {
					commentStarts[c.Path] = c.Start
				}
			}
		}
	}
	for i, f := range d.Files {
		row := &diffIndexRow{Path: f.Path(), Status: string(f.Status), Word: statusWord(f), Binary: f.Binary,
			Added: f.Added, Removed: f.Removed, Omitted: i >= rundiff.MaxFiles}
		if f.OldPath != "" {
			if f.OldPath != row.Path {
				row.OldPath = f.OldPath
			}
			if old[f.OldPath] == nil {
				old[f.OldPath] = row
			}
			row.BaseURL = baseFileHref(r.URL.Path, q, f.OldPath, commentStarts[f.OldPath], 0)
			row.Selected = idx.Selected == f.OldPath
		}
		if f.NewPath != "" {
			next[f.NewPath] = row
		}
		if !row.Omitted {
			row.Href = fmt.Sprintf("#file-%d", i)
			if idx.Selected != "" {
				row.Href = idx.SearchURL + row.Href
			}
		}
		idx.Rows = append(idx.Rows, row)
	}

	extra := map[string]*diffIndexRow{}
	add := func(p string) *diffIndexRow {
		if row := extra[p]; row != nil {
			return row
		}
		row := &diffIndexRow{Path: p, Href: baseFileHref(r.URL.Path, q, p, commentStarts[p], 0), Selected: idx.Selected == p}
		extra[p] = row
		idx.Rows = append(idx.Rows, row)
		return row
	}
	nominated := map[string]bool{}
	for _, n := range nominations {
		nominated[n.Path] = true
		row := old[n.Path]
		if row == nil {
			row = next[n.Path]
		}
		if row == nil {
			row = add(n.Path)
		}
		row.Reasons = append(row.Reasons, n)
	}
	idx.Nominated = len(nominated)

	commented := map[*diffIndexRow]bool{}
	for _, c := range comments {
		if c.Withdrawn {
			continue
		}
		row := next[c.Path]
		if c.Side == rundiff.Base {
			row = old[c.Path]
			if row == nil {
				row = add(c.Path)
			}
		}
		if row != nil {
			row.Comments++
			commented[row] = true
		}
	}
	idx.Commented = len(commented)
	return idx
}

type baseWindowKey struct {
	dir, base, path string
	start           int
}

type baseWindowEntry struct {
	file   rundiff.BaseFile
	window rundiff.BaseWindow
}

func (c *diffCache) baseWindow(ctx context.Context, key baseWindowKey) (baseWindowEntry, error) {
	c.mu.Lock()
	entry, ok := c.windows[key]
	c.mu.Unlock()
	if ok {
		return entry, nil
	}
	f, err := rundiff.ResolveBase(ctx, key.dir, key.base, key.path)
	if err != nil {
		return entry, err
	}
	c.mu.Lock()
	var w rundiff.BaseWindow
	for k, prior := range c.windows {
		if k.dir == key.dir && k.start == key.start && prior.file.Blob == f.Blob && prior.file.Mode == f.Mode {
			w, ok = prior.window, true
			break
		}
	}
	c.mu.Unlock()
	if !ok {
		w, err = rundiff.ReadBaseWindow(ctx, key.dir, f, key.start)
	}

	if err != nil {
		return entry, err
	}
	entry = baseWindowEntry{f, w}
	c.mu.Lock()
	if len(c.windows) >= 16 {
		for oldest := range c.windows {
			delete(c.windows, oldest)
			break
		}
	}
	if c.windows == nil {
		c.windows = make(map[baseWindowKey]baseWindowEntry)
	}
	c.windows[key] = entry
	c.mu.Unlock()
	return entry, nil
}

type inventoryKey struct{ dir, base string }
type baseInventory struct {
	done  chan struct{}
	names string
	err   error
}

func (c *diffCache) inventory(ctx context.Context, key inventoryKey) (string, error) {
	c.mu.Lock()
	if c.inventories == nil {
		c.inventories = make(map[inventoryKey]*baseInventory)
	}
	if entry := c.inventories[key]; entry != nil {
		c.mu.Unlock()
		select {
		case <-entry.done:
			return entry.names, entry.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if len(c.inventories) >= 4 {
		for k, entry := range c.inventories {
			select {
			case <-entry.done:
				delete(c.inventories, k)
			default:
			}
			if len(c.inventories) < 4 {
				break
			}
		}
		if len(c.inventories) >= 4 {
			c.mu.Unlock()
			return "", fmt.Errorf("file search is busy")
		}
	}
	entry := &baseInventory{done: make(chan struct{})}
	c.inventories[key] = entry
	c.mu.Unlock()
	bounded, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	entry.names, entry.err = git.Inspect(bounded, key.dir, 8<<20, "ls-tree", "-r", "-z", "--name-only", key.base)
	c.mu.Lock()
	if entry.err != nil {
		delete(c.inventories, key)
	}
	close(entry.done)
	c.mu.Unlock()
	return entry.names, entry.err
}

type diffSearchReply struct {
	Base  string   `json:"base"`
	Paths []string `json:"paths"`
	More  bool     `json:"more"`
	Error string   `json:"error,omitempty"`
}

func (s *server) diffSearch(w http.ResponseWriter, r *http.Request, shown diffShown) {
	result := diffSearchReply{Paths: []string{}}
	if shown.d == nil {
		result.Error = "The base is unavailable."
	} else {
		result.Base = shown.d.Base
		q := strings.ToLower(r.URL.Query().Get("find"))
		if q != "" {
			names, err := s.diffs.inventory(r.Context(), inventoryKey{shown.dir, shown.d.Base})
			if err != nil {
				result.Error = "File suggestions are unavailable. Exact paths still work."
			} else {
				result.Paths, result.More = findBasePaths(names, q)
			}
		}
	}
	writeDiffJSON(w, result)
}

func findBasePaths(names, q string) ([]string, bool) {
	const limit = 20
	var groups [3][]string
	matches := 0
	for name := range strings.SplitSeq(names, "\x00") {
		lower := strings.ToLower(name)
		rank := 2
		switch {
		case lower == q:
			rank = 0
		case strings.Contains(path.Base(lower), q):
			rank = 1
		case strings.Contains(lower, q):
		default:
			continue
		}
		matches++
		if len(groups[rank]) < limit {
			groups[rank] = append(groups[rank], name)
		}
	}
	out := make([]string, 0, min(matches, limit))
	for _, group := range groups {
		out = append(out, group[:min(len(group), limit-len(out))]...)
	}
	return out, matches > limit
}

func writeDiffJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(value)
}

func diffWorktreeStatus(w http.ResponseWriter, r *http.Request, shown diffShown, src rundiff.Source) {
	if !shown.live || shown.d == nil {
		http.NotFound(w, r)
		return
	}
	dirty, err := rundiff.WorktreeDirty(r.Context(), src)
	if err != nil {
		http.Error(w, "Working-tree status is unavailable.", http.StatusServiceUnavailable)
		return
	}
	writeDiffJSON(w, struct {
		Pair  string `json:"pair"`
		Dirty bool   `json:"dirty"`
	}{shown.d.Identity(), dirty})
}

func (s *server) openBaseReader(r *http.Request, shown diffShown, vm *diffVM) baseWindowEntry {
	path := r.URL.Query().Get("file")
	start, _ := strconv.Atoi(r.URL.Query().Get("line"))
	start = max(1, start)
	q := diffPageQuery(r)
	back := diffPageQuery(r)
	if back.Get("at") == "" {
		back.Del("comment")
	}
	backLabel := "Back to changes"
	if vm.State == "empty" {
		backLabel = "Back to files"
	}
	vm.Reader = &baseReaderVM{Path: path, Commit: shown.d.Base, Short: vm.BaseShort,
		Back: diffHref(r.URL.Path, back), BackLabel: backLabel, Lang: diffLang(path)}
	if len(r.URL.Query()["file"]) != 1 {
		vm.Reader.Note = "Enter one repository-relative filename."
		return baseWindowEntry{}
	}
	if comment, _ := strconv.Atoi(q.Get("comment")); comment > 0 && r.URL.Query().Get("window") != "1" {
		if f, err := input.Load(s.opts.Root, vm.Project, vm.Slug); err == nil {
			for _, e := range f.Notes {
				a := e.Anchor
				if e.ID != comment || a == nil || a.Side != rundiff.Base || a.Path != path || a.Start < 1 {
					continue
				}
				if file, err := rundiff.ResolveBase(r.Context(), shown.dir, shown.d.Base, path); err == nil && file.Blob != a.Blob {
					start = max(1, s.diffs.baseRange(r.Context(), shown.dir, file, *a).start)
				}
				break
			}
		}
	}

	entry, err := s.diffs.baseWindow(r.Context(), baseWindowKey{shown.dir, shown.d.Base, path, start})
	if err != nil {
		vm.Reader.Note = fmt.Sprintf("Cannot open this file at the base. %v", err)
		return entry
	}
	vm.Reader.Blob, vm.Reader.Rows, vm.Reader.Note = entry.file.Blob, entry.window.Rows, entry.window.Note
	vm.Reader.Writable = vm.Live
	if entry.window.Next != 0 {
		if q.Get("at") == "" {
			q.Del("comment")
		} else {
			// The ID also disambiguates the historical pair. Keep it
			// while allowing the explicit window to take precedence.
			q.Set("window", "1")
		}
		vm.Reader.Next = baseFileHref(r.URL.Path, q, path, entry.window.Next, 0)
	}
	return entry
}

type baseRangeKey struct {
	dir, blob, mode, quote string
	start, end             int
}

type baseRange struct {
	start, end int
	changed    bool
}

func (c *diffCache) baseRange(ctx context.Context, dir string, f rundiff.BaseFile, a input.Anchor) baseRange {
	key := baseRangeKey{dir, f.Blob, f.Mode, a.Quote, a.Start, a.End}
	c.mu.Lock()
	rng, ok := c.baseRanges[key]
	c.mu.Unlock()
	if ok {
		return rng
	}
	start, end, changed, err := rundiff.LocateBaseRange(ctx, dir, f, a.Quote, a.Start, a.End)
	if err != nil {
		return baseRange{a.Start, a.End, true}
	}
	rng = baseRange{start, end, changed}
	c.mu.Lock()
	if len(c.baseRanges) >= 128 || c.baseRanges == nil {
		c.baseRanges = make(map[baseRangeKey]baseRange)
	}
	c.baseRanges[key] = rng
	c.mu.Unlock()
	return rng
}

func (s *server) placeBaseComment(ctx context.Context, dir string, c *commentVM, a input.Anchor, entry baseWindowEntry) bool {
	if a.Side != rundiff.Base || a.Path != entry.file.Path {
		return false
	}
	if a.IsWholeFile() {
		c.Row = "base:file"
		c.Changed = a.Blob != entry.file.Blob
		return true
	}
	rows := entry.window.Rows
	if len(rows) == 0 {
		return false
	}
	rng := baseRange{a.Start, a.End, false}
	if a.Blob != entry.file.Blob {
		rng = s.diffs.baseRange(ctx, dir, entry.file, a)
	}
	if rng.start < rows[0].Number || rng.start > rows[len(rows)-1].Number {
		return false
	}
	c.Start, c.End, c.Changed = rng.start, rng.end, rng.changed
	c.Row = fmt.Sprintf("base:o:%d", c.Start)
	return true
}
