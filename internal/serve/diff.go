package serve

// The Diff page: a run's committed branch diff against its base, one
// section per file, with the canvas page's comment rail beside it. The
// server renders both views from one parsed diff and places every code
// comment, since it holds both sides of every file.

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
)

// diffViewCookie keeps the operator's choice of view, so the first paint
// is already right.
const diffViewCookie = "moe-diff-view"

// diffVM backs the Diff page.
type diffVM struct {
	Project, Slug string
	// Stage is the stage whose page carries the Diff tab; Tabs links the
	// two.
	Stage string
	Tabs  *stageTabsVM
	// State is "" when there is a diff to show, "empty" when the branch
	// has no commits past the base, "notree" when there is no source tree
	// or run branch on this box.
	State  string
	Reason string
	PRURL  string
	Branch string
	// Identity is the pair of commit ids the page shows.
	Identity             string
	BaseShort, HeadShort string
	Commits, FileCount   int
	Added, Removed       int
	Dirty                bool
	View                 string
	Files                []diffFileVM
	// Omitted lists the paths past the file bound.
	Omitted  []string
	Comments *commentsVM
	// Query is the page's own query (full=…), for the live fetch.
	Query string
	// Merged marks an empty diff on a shipped run: its branch is inside
	// Default, so the page points at the PR rather than saying nothing
	// has changed yet.
	Merged  bool
	Default string
}

// diffFileVM is one file's section.
type diffFileVM struct {
	N              int
	Status, Word   string
	Path, OldPath  string
	Added, Removed int
	Binary         bool
	// Image shows a picture file's two sides in place of rows.
	Image              *diffImageVM
	Mode               string
	Note               string
	Lang               string
	Whole, Lines       bool
	Comments           int
	Hunks              []diffHunkVM
	Split              bool
	FullHref, LessHref string
}

// diffImageVM is a picture file's sides, each the URL of its blob; empty
// on the side the file is not on.
type diffImageVM struct {
	Old, New string
}

// imageTypes are the picture formats the Diff page shows, by extension.
// SVG is text, so it diffs as lines like any source file.
var imageTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
	".bmp": "image/bmp", ".ico": "image/x-icon",
}

// imageType is path's picture format, empty when it is not one.
func imageType(p string) string { return imageTypes[strings.ToLower(path.Ext(p))] }

// diffImage is f's picture sides, nil when f is not a picture.
func diffImage(base string, f *rundiff.File) *diffImageVM {
	if f.Submodule || imageType(f.Path()) == "" || (f.OldBlob == "" && f.NewBlob == "") {
		return nil
	}
	img := &diffImageVM{}
	if f.OldBlob != "" && imageType(f.PathOn(rundiff.Base)) != "" {
		img.Old = base + "/blob/" + f.OldBlob
	}
	if f.NewBlob != "" {
		img.New = base + "/blob/" + f.NewBlob
	}
	return img
}

// handleDiffBlob serves GET …/canvas/{stage}/diff/blob/{id}: one side of
// a picture file in the run's diff as it stands. Only a blob of a picture
// file in that diff is served, typed by its path, so the route reads
// nothing else in the repository. A blob id names its bytes, so a browser
// may keep it.
func (s *Server) handleDiffBlob(w http.ResponseWriter, r *http.Request) {
	projectID, slug, id := r.PathValue("project"), r.PathValue("slug"), r.PathValue("id")
	if s.opts.RunSource == nil || r.PathValue("stage") != s.diffStage(projectID, slug) {
		http.NotFound(w, r)
		return
	}
	src, err := s.opts.RunSource(projectID, slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	d, err := s.diffs.diff(projectID+"/"+slug, src)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	kind := ""
	for _, f := range d.Files {
		switch {
		case f.Submodule:
		case f.NewBlob == id:
			kind = imageType(f.Path())
		case f.OldBlob == id:
			kind = imageType(f.PathOn(rundiff.Base))
		}
		if kind != "" {
			break
		}
	}
	if kind == "" {
		http.NotFound(w, r)
		return
	}
	body, err := rundiff.BlobBytes(src.Dir, id, rundiff.MaxImageBytes)
	if err != nil {
		if errors.Is(err, rundiff.ErrTooBig) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		s.logf("diff blob %s: %v", id, err)
		http.Error(w, "diff blob: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", kind)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	_, _ = w.Write(body)
}

type diffHunkVM struct {
	Header string
	Rows   []diffRowVM
	Pairs  []diffPairVM
}

// diffRowVM is one row: its kind (add, del, ctx), its numbers on each
// side (zero where it has none), its text and the within-line mark as
// UTF-16 offsets ("from,to", empty for none).
type diffRowVM struct {
	Kind     string
	Old, New int
	Text     string
	Mark     string
}

// diffPairVM is a side-by-side line: a base-side cell and a run-side
// cell, nil for an empty one.
type diffPairVM struct{ Left, Right *diffRowVM }

// diffCache holds each run's parsed diff under its identity, so a
// refresh that finds the same pair of commits re-reads no patch, and the
// blobs placement and widening read, which never change.
type diffCache struct {
	mu    sync.Mutex
	diffs map[string]*rundiff.Diff
	blobs map[string][]string
}

const maxCachedBlobs = 256

func (c *diffCache) diff(key string, src rundiff.Source) (*rundiff.Diff, error) {
	base, head, err := rundiff.Ends(src)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	d := c.diffs[key]
	c.mu.Unlock()
	if d != nil && d.Base == base && d.Head == head {
		return d, nil
	}
	d, err = rundiff.ReadBetween(src.Dir, src.Branch, base, head)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.diffs == nil {
		c.diffs = map[string]*rundiff.Diff{}
	}
	c.diffs[key] = d
	c.mu.Unlock()
	return d, nil
}

func (c *diffCache) blob(dir, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	c.mu.Lock()
	lines, ok := c.blobs[id]
	c.mu.Unlock()
	if ok {
		return lines, nil
	}
	lines, err := rundiff.Blob(dir, id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.blobs == nil || len(c.blobs) >= maxCachedBlobs {
		c.blobs = map[string][]string{}
	}
	c.blobs[id] = lines
	c.mu.Unlock()
	return lines, nil
}

// stageTabsVM is a stage's tab bar: one tab per canvas file of a
// directory-form stage (or one for a file-form canvas beside Diff), then
// Diff on the stage that writes the run's code. CanvasURL is the stage's
// own address.
type stageTabsVM struct {
	CanvasURL string
	Tabs      []stageTabVM
	// Comments counts the comments on every tab.
	Comments int
}

type stageTabVM struct {
	Label, File, URL string
	Current          bool
	Comments         int
}

// withStageCount makes a tabbed stage's header count every tab's
// comments, as Send already releases every held comment on the run.
func (t *stageTabsVM) withStageCount(c *commentsVM) {
	if t != nil && c != nil {
		c.Total = t.Comments
	}
}

// diffStage is Options.DiffStage, nil-safe.
func (s *Server) diffStage(projectID, slug string) string {
	if s.opts.DiffStage == nil || s.opts.RunSource == nil {
		return ""
	}
	return s.opts.DiffStage(projectID, slug)
}

// diffURL is the run's Diff page, empty when its workflow has none.
func (s *Server) diffURL(projectID, slug string) string {
	stage := s.diffStage(projectID, slug)
	if stage == "" {
		return ""
	}
	return "/run/" + projectID + "/" + slug + "/canvas/" + stage + "/diff"
}

// diffTab names the Diff view in a stage's tab bar.
const diffTab = "/diff"

// stageTabs is the tab bar for one view of stage: current names the
// canvas file shown, empty for a file-form canvas, or diffTab. names are
// the stage's canvas files (nil for file form). Nil when the stage has
// one view.
func (s *Server) stageTabs(projectID, slug, stage, current string, names []string) *stageTabsVM {
	canvas := "/run/" + projectID + "/" + slug + "/canvas/" + stage
	tabs := &stageTabsVM{CanvasURL: canvas}
	for _, name := range names {
		tabs.Tabs = append(tabs.Tabs, stageTabVM{Label: run.CanvasLabel(name), File: name,
			URL: canvas + "/" + url.PathEscape(name), Current: current == name})
	}
	if stage != "" && stage == s.diffStage(projectID, slug) {
		if len(names) == 0 {
			tabs.Tabs = append(tabs.Tabs, stageTabVM{Label: "Canvas", File: "content.md", URL: canvas, Current: current == ""})
		}
		tabs.Tabs = append(tabs.Tabs, stageTabVM{Label: "Diff", URL: canvas + diffTab, Current: current == diffTab})
	}
	if len(tabs.Tabs) < 2 {
		return nil
	}
	s.countTabComments(tabs, projectID, slug, stage)
	return tabs
}

// countTabComments counts each tab's comments: a canvas file's by its
// stage and file, the Diff tab's every code comment.
func (s *Server) countTabComments(tabs *stageTabsVM, projectID, slug, stage string) {
	f, err := input.Load(s.opts.Root, projectID, slug)
	if err != nil {
		return
	}
	for _, e := range f.Notes {
		a := e.Anchor
		if a == nil {
			continue
		}
		for i := range tabs.Tabs {
			tab := &tabs.Tabs[i]
			diff := tab.URL == tabs.CanvasURL+diffTab
			file := tab.File
			if tab.File == "content.md" && tab.URL == tabs.CanvasURL {
				file = ""
			}
			if diff && a.IsCode() || !diff && !a.IsCode() && a.Stage == stage && a.File == file {
				tab.Comments++
				tabs.Comments++
			}
		}
	}
}

// handleDiff renders GET /run/{project}/{slug}/canvas/{stage}/diff, the
// Diff tab of the stage that writes the run's code. ?full=<path>
// (repeatable) shows a file whole; ?view=inline|split overrides the
// cookie, which the page's script uses below the width two columns fit.
func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	projectID, slug := r.PathValue("project"), r.PathValue("slug")
	if s.opts.RunSource == nil {
		http.Error(w, "diff not configured (Options.RunSource is nil)", http.StatusInternalServerError)
		return
	}
	md, ok := s.loadRunOr404(w, projectID, slug, "diff")
	if !ok {
		return
	}
	stage := r.PathValue("stage")
	if stage == "" || stage != s.diffStage(projectID, slug) {
		http.Error(w, "diff: "+stage+" is not where this run's code is written", http.StatusNotFound)
		return
	}
	var names []string
	if s.opts.CanvasCheckout != nil {
		if checkout, err := s.opts.CanvasCheckout(projectID, slug, stage); err == nil {
			names = s.canvasNames(checkout, projectID, slug, stage)
		}
	}
	tabs := s.stageTabs(projectID, slug, stage, diffTab, names)
	src, err := s.opts.RunSource(projectID, slug)
	if err != nil {
		http.Error(w, "diff: "+err.Error(), http.StatusNotFound)
		return
	}
	vm := diffVM{Project: projectID, Slug: slug, Stage: stage, Tabs: tabs, Branch: src.Branch, View: diffView(r)}
	q := r.URL.Query()
	q.Del("live")
	q.Del("view")
	vm.Query = q.Encode()
	full := r.URL.Query()["full"]

	d, err := s.diffs.diff(projectID+"/"+slug, src)
	switch {
	case errors.Is(err, rundiff.ErrNoTree), errors.Is(err, rundiff.ErrNoBranch):
		vm.State = "notree"
		vm.Reason = noTreeReason(md, src, err)
		vm.PRURL = s.runPRURL(projectID, slug)
		vm.Comments = s.gatherComments(projectID, slug, input.Anchor.IsCode, func(c *commentVM, a input.Anchor) bool {
			c.Where = codeWhere(a.Path, a.Side, a.Start, a.End)
			return false
		})
		vm.Tabs.withStageCount(vm.Comments)
		s.renderPage(w, r, "diff.html", diffMeta(vm), vm)
		return
	case err != nil:
		s.logf("diff %s/%s: %v", projectID, slug, err)
		http.Error(w, "diff: "+err.Error(), http.StatusInternalServerError)
		return
	}
	vm.Identity = d.Identity()
	vm.BaseShort, vm.HeadShort = git.ShortSHA(d.Base), git.ShortSHA(d.Head)
	vm.Commits, vm.FileCount = d.Commits, len(d.Files)
	vm.Added, vm.Removed = d.Totals()
	vm.Dirty = rundiff.Dirty(src)
	if len(d.Files) == 0 {
		vm.State = "empty"
		// A shipped run whose branch is now inside the default branch
		// has nothing past its base: it is merged, not unstarted.
		if md.Status == run.StatusMerged || md.Status == run.StatusPushed {
			vm.Merged, vm.Default = true, src.Default
			vm.PRURL = s.runPRURL(projectID, slug)
		}
	}

	shown := d.Files
	if len(shown) > rundiff.MaxFiles {
		for _, f := range shown[rundiff.MaxFiles:] {
			vm.Omitted = append(vm.Omitted, f.Path())
		}
		shown = shown[:rundiff.MaxFiles]
	}
	// Place every code comment first: placing decides which lines each
	// file must show.
	type want struct{ old, new [][2]int }
	wants := map[*rundiff.File]*want{}
	counts := map[*rundiff.File]int{}
	vm.Comments = s.gatherComments(projectID, slug, input.Anchor.IsCode, func(c *commentVM, a input.Anchor) bool {
		c.Where = codeWhere(a.Path, a.Side, a.Start, a.End)
		f := d.FileOn(a.Path, a.Side)
		if f == nil || !slices.Contains(shown, f) {
			return false
		}
		if a.IsWholeFile() {
			// Beside the file's header; changed once the file is not
			// the one commented on.
			c.Row = fmt.Sprintf("%d:file", slices.Index(d.Files, f))
			c.Changed = f.BlobOn(a.Side) != a.Blob
			counts[f]++
			return true
		}
		if !f.Lines() {
			return false
		}
		lines, err := s.diffs.blob(src.Dir, f.BlobOn(a.Side))
		if err != nil || len(lines) == 0 {
			return false
		}
		start, end, changed := placeCode(lines, a, f.BlobOn(a.Side))
		c.Start, c.End, c.Changed = start, end, changed
		n := slices.Index(d.Files, f)
		sideKey := "n"
		if a.Side == rundiff.Base {
			sideKey = "o"
		}
		c.Row = fmt.Sprintf("%d:%s:%d", n, sideKey, start)
		wt := wants[f]
		if wt == nil {
			wt = &want{}
			wants[f] = wt
		}
		span := [2]int{start - rundiff.ContextLines, end + rundiff.ContextLines}
		if a.Side == rundiff.Base {
			wt.old = append(wt.old, span)
		} else {
			wt.new = append(wt.new, span)
		}
		counts[f]++
		return true
	})
	vm.Tabs.withStageCount(vm.Comments)

	split := vm.View == "split"
	for i, f := range shown {
		fv := diffFileVM{
			N: i, Status: string(f.Status), Word: statusWord(f), Path: f.Path(),
			Added: f.Added, Removed: f.Removed, Binary: f.Binary,
			Lang: diffLang(f.Path()), Comments: counts[f], Split: split, Lines: f.Lines(),
		}
		if f.Status == 'R' || f.Status == 'C' {
			fv.OldPath = f.OldPath
		}
		if f.OldMode != "" && f.NewMode != "" && f.OldMode != f.NewMode && f.OldMode != "000000" && f.NewMode != "000000" {
			fv.Mode = f.OldMode + " → " + f.NewMode
		}
		switch {
		case f.Submodule:
			fv.Note = "Submodule pointer: no lines to show."
		case f.Binary:
			if fv.Image = diffImage(r.URL.Path, f); fv.Image == nil {
				fv.Note = "Binary file: no lines to show."
			}
		case f.TooLarge:
			fv.Note = fmt.Sprintf("Over %d changed rows: not shown.", rundiff.MaxRows)
		case len(f.Hunks) == 0 && fv.OldPath != "":
			fv.Note = "Renamed without changes."
		case len(f.Hunks) == 0 && fv.Mode != "":
			fv.Note = "Mode change only."
		case len(f.Hunks) == 0:
			fv.Note = "No line changes."
		}
		fv.Whole = slices.Contains(full, f.Path())
		fv.FullHref, fv.LessHref = fullHrefs(r, f.Path())
		hunks := f.Hunks
		if f.Lines() && (fv.Whole || wants[f] != nil) {
			oldLines, errOld := s.diffs.blob(src.Dir, f.OldBlob)
			newLines, errNew := s.diffs.blob(src.Dir, f.NewBlob)
			if all := rundiff.Full(f, oldLines, newLines); errOld == nil && errNew == nil && all != nil {
				keep := func(rundiff.Row) bool { return true }
				if !fv.Whole {
					wt := wants[f]
					keep = func(row rundiff.Row) bool {
						return inSpans(row.Old, wt.old) || inSpans(row.New, wt.new)
					}
				}
				hunks = rundiff.Select(all, f.Hunks, keep)
			}
		}
		for _, h := range hunks {
			fv.Hunks = append(fv.Hunks, hunkVM(h, split))
		}
		vm.Files = append(vm.Files, fv)
	}
	s.renderPage(w, r, "diff.html", diffMeta(vm), vm)
}

func diffMeta(vm diffVM) pageMeta {
	return pageMeta{Title: "Diff", Current: "project:" + vm.Project, Crumbs: []crumb{
		{Label: "Projects", Href: "/projects"}, {Label: vm.Project, Href: "/projects/" + vm.Project},
		{Label: vm.Slug, Href: "/run/" + vm.Project + "/" + vm.Slug},
		{Label: vm.Stage, Href: vm.Tabs.CanvasURL}, {Label: "Diff"},
	}}
}

// diffView is the view asked for: the query's, else the cookie's, else
// inline.
func diffView(r *http.Request) string {
	if v := r.URL.Query().Get("view"); v == "split" || v == "inline" {
		return v
	}
	if c, err := r.Cookie(diffViewCookie); err == nil && c.Value == "split" {
		return "split"
	}
	return "inline"
}

// fullHrefs are the page's own address with path added to, and taken
// from, the whole-file query.
func fullHrefs(r *http.Request, p string) (more, less string) {
	q := r.URL.Query()
	q.Del("live")
	q.Del("view")
	paths := slices.DeleteFunc(q["full"], func(s string) bool { return s == p })
	q["full"] = paths
	if len(paths) == 0 {
		q.Del("full")
	}
	less = r.URL.Path
	if enc := q.Encode(); enc != "" {
		less += "?" + enc
	}
	q["full"] = append(slices.Clone(paths), p)
	more = r.URL.Path + "?" + q.Encode()
	return
}

func inSpans(line int, spans [][2]int) bool {
	if line == 0 {
		return false
	}
	for _, s := range spans {
		if line >= s[0] && line <= s[1] {
			return true
		}
	}
	return false
}

func hunkVM(h rundiff.Hunk, split bool) diffHunkVM {
	marks := rundiff.RowMarks(h.Rows)
	rows := make([]diffRowVM, len(h.Rows))
	for i, r := range h.Rows {
		rows[i] = diffRowVM{Old: r.Old, New: r.New, Text: r.Text}
		switch r.Kind {
		case rundiff.Added:
			rows[i].Kind = "add"
		case rundiff.Removed:
			rows[i].Kind = "del"
		default:
			rows[i].Kind = "ctx"
		}
		if m, ok := marks[i]; ok {
			rows[i].Mark = fmt.Sprintf("%d,%d", m.From, m.To)
		}
	}
	hv := diffHunkVM{Header: h.Header()}
	if !split {
		hv.Rows = rows
		return hv
	}
	for _, p := range rundiff.Pairs(h.Rows) {
		var pv diffPairVM
		// An unchanged line's two cells both carry both numbers, so either
		// addresses the run's line; each shows its own side's number.
		if p.Left >= 0 {
			pv.Left = &rows[p.Left]
		}
		if p.Right >= 0 {
			pv.Right = &rows[p.Right]
		}
		hv.Pairs = append(hv.Pairs, pv)
	}
	return hv
}

// placeCode settles a code comment on the file's lines on its side: the
// recorded lines when the blob is the one recorded; else the nearest
// lines to the recorded start whose text holds the quote, compared with
// whitespace collapsed; else the recorded start, clamped, marked changed.
func placeCode(lines []string, a input.Anchor, blob string) (start, end int, changed bool) {
	span := a.End - a.Start
	if blob == a.Blob && a.End <= len(lines) {
		return a.Start, a.End, false
	}
	q := collapse(a.Quote)
	best, bestDist := 0, -1
	for i := 1; i+span <= len(lines) && q != ""; i++ {
		if !strings.Contains(collapse(strings.Join(lines[i-1:i+span], "\n")), q) {
			continue
		}
		dist := i - a.Start
		if dist < 0 {
			dist = -dist
		}
		if bestDist < 0 || dist < bestDist {
			best, bestDist = i, dist
		}
	}
	if bestDist >= 0 {
		return best, best + span, false
	}
	start = min(max(a.Start, 1), len(lines))
	return start, min(start+span, len(lines)), true
}

// collapse folds every run of whitespace to one space and trims the ends.
func collapse(s string) string {
	return strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " ")
}

// codeWhere is a code comment's address as the rail prints it.
func codeWhere(p, side string, start, end int) string {
	lines := fmt.Sprintf("L%d", start)
	switch {
	case start == 0:
		lines = "(whole file)"
	case end != start:
		lines = fmt.Sprintf("L%d-%d", start, end)
	}
	if side == rundiff.Base {
		return p + " (base) " + lines
	}
	return p + " " + lines
}

func statusWord(f *rundiff.File) string {
	switch f.Status {
	case 'A':
		return "added"
	case 'D':
		return "deleted"
	case 'R':
		return "renamed"
	case 'C':
		return "copied"
	case 'T':
		return "type changed"
	}
	return "modified"
}

func noTreeReason(md *run.Metadata, src rundiff.Source, err error) string {
	if errors.Is(err, rundiff.ErrNoBranch) {
		return fmt.Sprintf("The source tree has no branch %s.", src.Branch)
	}
	switch md.Status {
	case run.StatusInProgress:
		return "This run has no source tree on this box yet: build has not started."
	}
	return fmt.Sprintf("This run's source tree is no longer on this box (the run is %s).", md.Status)
}

// runPRURL is the run's PR as the journal records it, empty when none.
func (s *Server) runPRURL(projectID, slug string) string {
	idx, err := run.BuildJournalIndex(s.opts.Root)
	if err != nil {
		return ""
	}
	return idx.PRURL[projectID+"/"+slug]
}

// diffLangs maps a file's extension, or its name, to the highlight.js
// grammar that colours it; an unknown one stays plain.
var diffLangs = map[string]string{
	".go": "go", ".ts": "typescript", ".tsx": "typescript", ".mts": "typescript", ".cts": "typescript",
	".js": "javascript", ".jsx": "javascript", ".mjs": "javascript", ".cjs": "javascript",
	".py": "python", ".rs": "rust", ".sh": "bash", ".bash": "bash", ".zsh": "bash",
	".json": "json", ".yml": "yaml", ".yaml": "yaml", ".md": "markdown", ".sql": "sql",
	".css": "css", ".scss": "scss", ".less": "less", ".html": "xml", ".htm": "xml", ".xml": "xml", ".svg": "xml",
	".c": "c", ".h": "c", ".cc": "cpp", ".cpp": "cpp", ".hpp": "cpp", ".cs": "csharp",
	".java": "java", ".kt": "kotlin", ".swift": "swift", ".rb": "ruby", ".php": "php", ".lua": "lua",
	".pl": "perl", ".r": "r", ".ini": "ini", ".toml": "ini", ".graphql": "graphql", ".diff": "diff", ".patch": "diff",
	"Makefile": "makefile", "GNUmakefile": "makefile",
}

func diffLang(p string) string {
	base := path.Base(p)
	if l, ok := diffLangs[base]; ok {
		return l
	}
	return diffLangs[strings.ToLower(path.Ext(base))]
}

// diffCardVM is the run page's Diff card.
type diffCardVM struct {
	URL, Branch           string
	NoTree                bool
	Files, Added, Removed int
	Comments              commentCounts
}

// diffCard is the run's Diff card: shown when the run has a source tree
// with a run branch, or has any code comment.
func (s *Server) diffCard(projectID, slug string) *diffCardVM {
	if s.opts.RunSource == nil {
		return nil
	}
	src, err := s.opts.RunSource(projectID, slug)
	if err != nil {
		return nil
	}
	card := &diffCardVM{URL: s.diffURL(projectID, slug), Branch: src.Branch}
	if card.URL == "" {
		return nil
	}
	if f, err := input.Load(s.opts.Root, projectID, slug); err == nil {
		card.Comments = stageComments(f)[""]
	}
	d, err := s.diffs.diff(projectID+"/"+slug, src)
	if err != nil {
		if card.Comments.Total == 0 {
			return nil
		}
		card.NoTree = true
		return card
	}
	card.Files = len(d.Files)
	card.Added, card.Removed = d.Totals()
	return card
}
