package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	// Start and End are the gate's JSON fence in the canvas source,
	// 1-based and inclusive of its markers, as the rendered block's
	// data-lines reads; zero when the gate is missing or malformed.
	Start, End int
}

type diffNomination struct{ Stage, Path, Reason string }

// nominationSources are the canvas files whose gates nominate files for
// the Diff's Files list, in its order: an sdlc run's design canvas,
// build's code.md and review's canvas.
var nominationSources = []struct{ stage, file string }{{"design", ""}, {"build", "code.md"}, {"review", ""}}

// nominates reports whether a workflow's stage canvas file is one of the
// nominationSources.
func nominates(workflow, stage, file string) bool {
	if workflow != "sdlc" {
		return false
	}
	for _, source := range nominationSources {
		if source.stage == stage && source.file == file {
			return true
		}
	}
	return false
}

// reviewPathCount is the number of distinct literal paths a gate
// nominates: the count a Review link names.
func reviewPathCount(files []rundiff.ReviewFile) int {
	paths := map[string]bool{}
	for _, n := range files {
		paths[n.Path] = true
	}
	return len(paths)
}

func (s *server) diffNominations(md *run.Metadata) []diffNomination {
	if s.opts.CanvasCheckout == nil || s.opts.CanvasGate == nil || md.Workflow != "sdlc" {
		return nil
	}
	var out []diffNomination
	seen := map[diffNomination]bool{}
	for _, source := range nominationSources {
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
	// Run is "<project>/<slug>", the scope of the rows' Read marks.
	Run string
	// old finds a changed file's row by its path at the base.
	old map[string]*diffIndexRow
}

type diffIndexRow struct {
	Path, OldPath, Href, BaseURL, Status, Word string
	Added, Removed, Comments                   int
	Binary, Selected, Omitted                  bool
	Reasons                                    []diffNomination
	Read                                       readMarkVM
}

// readMarkVM is one eye: the file revision it marks (readID) and the
// path it is labelled with. A Files row and the card showing the same
// revision carry the same one, so diff.js keeps them in step.
type readMarkVM struct{ ID, Label string }

// readID names one file revision for the browser's Read mark, a hash of a
// tagged, NUL-separated tuple. A change is its two sides from the raw diff
// — path, mode and object — each marked present or absent; a file the diff
// leaves alone is its path at the full merge base. Position, text, reasons
// and counts stay out, so a reorder or an unrelated head keeps a mark and
// a changed comparison for the file, or a new base, starts unchecked.
func readID(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// changeReadID is readID for a change in the diff.
func changeReadID(f *rundiff.File) string {
	side := func(path, mode, blob string) []string {
		if path == "" {
			return []string{"absent"}
		}
		return []string{"present", path, mode, blob}
	}
	fields := append([]string{"change", "old"}, side(f.OldPath, f.OldMode, f.OldBlob)...)
	fields = append(fields, "new")
	return readID(append(fields, side(f.NewPath, f.NewMode, f.NewBlob)...)...)
}

// baseReadMark marks a file shown as it is at the merge base alone.
func baseReadMark(path, base string) readMarkVM {
	return readMarkVM{ID: readID("base", path, base), Label: path}
}

// readMarkAtBase is the mark for the file at path on the base side: the
// changed file's own when the diff changes it, renames and deletions
// included, else the base file's, listed or not.
func (idx *diffIndexVM) readMarkAtBase(path, base string) readMarkVM {
	if row := idx.old[path]; row != nil {
		return row.Read
	}
	return baseReadMark(path, base)
}

type diffQueryField struct{ Name, Value string }

type baseReaderVM struct {
	Path, Commit, Blob, Short, Lang, Note, LocationNote string
	Writable                                            bool
	Back, BackLabel, Next                               string
	Rows                                                []rundiff.BaseLine
	// Read is the eye on an opened file; its ID is empty otherwise.
	Read readMarkVM
}

func diffPageQuery(r *http.Request) url.Values {
	q := r.URL.Query()
	for key := range q {
		switch key {
		case "at", "full", "view":
		case "comment":
			if q.Get("at") == "" {
				q.Del(key)
			}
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

func baseFileQuery(q url.Values, file string) url.Values {
	params := make(url.Values, len(q)+2)
	for k, v := range q {
		params[k] = v
	}
	params.Set("file", file)
	return params
}

func baseFileHref(p string, q url.Values, file string) string {
	return diffHref(p, baseFileQuery(q, file))
}

func baseCommentHref(p string, q url.Values, file string, id int) string {
	params := baseFileQuery(q, file)
	params.Set("locate", strconv.Itoa(id))
	return fmt.Sprintf("%s#comment-%d", diffHref(p, params), id)
}

func diffFilesIndex(r *http.Request, vm diffVM, d *rundiff.Diff, nominations []diffNomination) *diffIndexVM {
	q := diffPageQuery(r)
	idx := &diffIndexVM{URL: r.URL.Path, SearchURL: diffHref(r.URL.Path, q), Selected: r.URL.Query().Get("file"), Changed: len(d.Files),
		Run: vm.Project + "/" + vm.Slug}
	for _, name := range []string{"at", "comment", "full", "view"} {
		for _, v := range q[name] {
			idx.Fields = append(idx.Fields, diffQueryField{name, v})
		}
	}

	old, next := map[string]*diffIndexRow{}, map[string]*diffIndexRow{}
	comments := []*commentVM{}
	if vm.Comments != nil {
		for _, list := range [][]commentVM{vm.Comments.Items, vm.Comments.Away} {
			for i := range list {
				comments = append(comments, &list[i])
			}
		}
		slices.SortFunc(comments, func(a, b *commentVM) int { return a.ID - b.ID })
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
			row.BaseURL = baseFileHref(r.URL.Path, q, f.OldPath)
			row.Selected = idx.Selected == f.OldPath
		}
		row.Read = readMarkVM{ID: changeReadID(f), Label: row.Path}
		if row.OldPath != "" {
			row.Read.Label = row.OldPath + " → " + row.Path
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
	rowForBasePath := func(p string) *diffIndexRow {
		if row := old[p]; row != nil {
			return row
		}
		if row := next[p]; row != nil {
			return row
		}
		if row := extra[p]; row != nil {
			return row
		}
		row := &diffIndexRow{Path: p, Href: baseFileHref(r.URL.Path, q, p), Selected: idx.Selected == p,
			Read: baseReadMark(p, d.Base)}
		extra[p] = row
		idx.Rows = append(idx.Rows, row)
		return row
	}
	nominated := map[string]bool{}
	for _, n := range nominations {
		nominated[n.Path] = true
		row := rowForBasePath(n.Path)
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
			row = rowForBasePath(c.Path)
		}
		if row != nil {
			row.Comments++
			commented[row] = true
		}
	}
	idx.Commented = len(commented)
	idx.old = old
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

func (c *diffCache) baseWindow(ctx context.Context, key baseWindowKey, resolved *rundiff.BaseFile) (baseWindowEntry, error) {
	c.mu.Lock()
	entry, ok := c.windows[key]
	c.mu.Unlock()
	if ok {
		return entry, nil
	}
	var f rundiff.BaseFile
	var err error
	if resolved != nil {
		f = *resolved
	} else {
		f, err = rundiff.ResolveBase(ctx, key.dir, key.base, key.path)
		if err != nil {
			return entry, err
		}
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
		if name == "" {
			continue
		}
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

type baseReaderWindow struct {
	baseWindowEntry
	targetID    int
	targetRange baseRange
}

// baseCommentTarget accepts old live bookmarks where comment was the
// passage selector. In historical URLs it selects only the comparison.
func baseCommentTarget(q url.Values) []string {
	if q.Get("window") == "1" {
		return nil
	}
	if q.Has("locate") {
		return q["locate"]
	}
	if !q.Has("at") {
		return q["comment"]
	}
	return nil
}

func (s *server) baseCommentAnchor(project, slug, path string, id int) *input.Anchor {
	if id < 1 {
		return nil
	}
	f, err := input.Load(s.opts.Root, project, slug)
	if err == nil {
		for _, e := range f.Notes {
			a := e.Anchor
			if e.ID == id && a != nil && a.IsCode() && a.Side == rundiff.Base && a.Path == path {
				return a
			}
		}
	}
	return nil
}

func (s *server) openBaseReader(r *http.Request, shown diffShown, vm *diffVM) baseReaderWindow {
	query := r.URL.Query()
	path := query.Get("file")
	start, _ := strconv.Atoi(query.Get("line"))
	start = max(1, start)
	q := diffPageQuery(r)
	backLabel := "Back to changes"
	if vm.State == "empty" {
		backLabel = "Back to files"
	}
	reader := &baseReaderVM{Path: path, Commit: shown.d.Base, Short: vm.BaseShort,
		Back: diffHref(r.URL.Path, q), BackLabel: backLabel, Lang: diffLang(path)}
	vm.Reader = reader
	var opened baseReaderWindow
	if len(query["file"]) != 1 {
		reader.Note = "Enter one repository-relative filename."
		return opened
	}

	var resolved *rundiff.BaseFile
	if target := baseCommentTarget(query); target != nil {
		start = 1
		id := 0
		if len(target) == 1 {
			if parsed, err := strconv.Atoi(target[0]); err == nil {
				id = parsed
			}
		}
		if a := s.baseCommentAnchor(vm.Project, vm.Slug, path, id); a != nil {
			file, err := rundiff.ResolveBase(r.Context(), shown.dir, shown.d.Base, path)
			if err != nil {
				reader.Note = fmt.Sprintf("Cannot open this file at the base. %v", err)
				return opened
			}
			resolved = &file
			opened.targetID = id
			opened.targetRange = s.diffs.resolveBaseRange(r.Context(), shown.dir, file, *a)
			start = max(1, opened.targetRange.start)
		} else {
			reader.LocationNote = "This comment cannot be located in this file."
		}
	}

	entry, err := s.diffs.baseWindow(r.Context(), baseWindowKey{shown.dir, shown.d.Base, path, start}, resolved)
	if err != nil {
		reader.Note = fmt.Sprintf("Cannot open this file at the base. %v", err)
		return opened
	}
	opened.baseWindowEntry = entry
	reader.Blob, reader.Rows, reader.Note = entry.file.Blob, entry.window.Rows, entry.window.Note
	reader.Writable = vm.Live
	if entry.window.Next != 0 {
		params := baseFileQuery(q, path)
		params.Set("line", strconv.Itoa(entry.window.Next))
		params.Set("window", "1")
		reader.Next = diffHref(r.URL.Path, params)
	}
	return opened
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

func (c *diffCache) resolveBaseRange(ctx context.Context, dir string, file rundiff.BaseFile, a input.Anchor) baseRange {
	changed := a.Blob != file.Blob
	if a.IsWholeFile() || !changed {
		return baseRange{a.Start, a.End, changed}
	}
	return c.baseRange(ctx, dir, file, a)
}

func (s *server) placeBaseComment(ctx context.Context, dir string, c *commentVM, a input.Anchor, opened baseReaderWindow) bool {
	if a.Side != rundiff.Base || a.Path != opened.file.Path {
		return false
	}
	rng := opened.targetRange
	if c.ID != opened.targetID {
		rng = s.diffs.resolveBaseRange(ctx, dir, opened.file, a)
	}
	if a.IsWholeFile() {
		c.Row = "base:file"
		c.Changed = rng.changed
		return true
	}
	rows := opened.window.Rows
	if len(rows) == 0 || rng.start < rows[0].Number || rng.start > rows[len(rows)-1].Number {
		return false
	}
	c.Start, c.End, c.Changed = rng.start, rng.end, rng.changed
	c.Row = fmt.Sprintf("base:o:%d", c.Start)
	return true
}
