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
	"strconv"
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
	Live                 bool
	Index                *diffIndexVM
	Reader               *baseReaderVM
	View                 string
	Files                []diffFileVM
	// Omitted lists the paths past the file bound.
	Omitted  []string
	Comments *commentsVM
	// Merged marks an empty diff on a pushed run: its branch is inside
	// Default, so the page points at the PR rather than saying nothing
	// has changed yet.
	Merged  bool
	Default string
	// Note is a caveat on the range shown. CurrentURL links back from a
	// comment's own diff to the tab's.
	Note       string
	CurrentURL string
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
	// Read is the Files row's eye, repeated on the card; its ID is empty
	// where there is no Files index.
	Read readMarkVM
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

// diffImage is f's picture sides, nil when f is not a picture. base is
// the page's path and query selects its recorded comparison, if any.
func diffImage(base, query string, f *rundiff.File) *diffImageVM {
	if f.Submodule || imageType(f.Path()) == "" || (f.OldBlob == "" && f.NewBlob == "") {
		return nil
	}
	if query != "" {
		query = "?" + query
	}
	img := &diffImageVM{}
	if f.OldBlob != "" && imageType(f.PathOn(rundiff.Base)) != "" {
		img.Old = base + "/blob/" + f.OldBlob + query
	}
	if f.NewBlob != "" {
		img.New = base + "/blob/" + f.NewBlob + query
	}
	return img
}

// handleDiffBlob serves GET …/canvas/{stage}/diff/blob/{id}: one side of
// a picture file in the diff the tab shows, ?at= included. Only a blob of
// a picture file in that diff is served, typed by its path, so the route
// reads nothing else in the repository. A blob id names its bytes, so a
// browser may keep it.
func (s *server) handleDiffBlob(w http.ResponseWriter, r *http.Request) {
	projectID, slug, id := r.PathValue("project"), r.PathValue("slug"), r.PathValue("id")
	if s.opts.RunSource == nil {
		http.NotFound(w, r)
		return
	}
	md, err := run.Load(s.opts.Root, projectID, slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	src, err := s.opts.RunSource(projectID, slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	shown, err := s.showDiff(md, src, r.PathValue("stage"), r.URL.Query().Get("at"), r.URL.Query().Get("comment"))
	if err != nil || shown.d == nil {
		http.NotFound(w, r)
		return
	}
	kind := ""
	for _, f := range shown.d.Files {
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
	body, err := rundiff.BlobBytes(shown.dir, id, rundiff.MaxImageBytes)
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

// diffShown is what one Diff tab shows: a diff and the repository its
// blobs are read from, or a state saying why there is none.
type diffShown struct {
	d   *rundiff.Diff
	dir string
	// live marks the source tree read as it stands: the one view that
	// takes code comments. Every other view is read from the canonical
	// repository's review refs, and is read-only.
	live bool
	// branch is the branch the diff is on, when not the run's: the
	// default branch for what shipped.
	branch string
	// note is a caveat on the range, for an altered merge.
	note string
	// state is "notree", "unavailable" (a run that shipped before MoE
	// kept a run's diff) or "pending" (a merge not yet in the canonical
	// repository) when there is no diff; reason says so.
	state, reason, prURL string
}

var (
	// errNoDiffTab refuses a Diff page on a stage that has none.
	errNoDiffTab = errors.New("diff: this stage has no Diff tab for this run")
	// errNoSuchHead refuses ?at= naming a head no code comment records.
	errNoSuchHead = errors.New("diff: no code comment of this run was made on that commit")
)

// notAvailable is the one message for a run that shipped before MoE kept
// a run's diff, on both its Diff tabs.
const notAvailable = "The diff is not available: this run shipped before MoE kept a run's diff."

// showDiff resolves what stage's Diff tab shows for the run. On the
// stage that writes the run's code: at, when set, is the head a code
// comment was made on, shown against its recorded base from wherever the
// commit is; else the source tree as it stands; else, once the tree is
// gone or its branch has merged, base..final from the run's pins. On the
// stage that ships it, for a merged run: the range the merge shipped.
func (s *server) showDiff(md *run.Metadata, src rundiff.Source, stage, at, comment string) (diffShown, error) {
	key := md.Project + "/" + md.ID
	switch {
	case stage != "" && stage == s.diffStage(md.Project, md.ID):
		if at != "" {
			return s.showReviewed(md, src, at, comment)
		}
		d, err := s.diffs.diff(key, src)
		shipped := md.Status == run.StatusMerged || md.Status == run.StatusPushed
		switch {
		case err == nil && (len(d.Files) > 0 || !shipped):
			return diffShown{d: d, dir: src.Dir, live: true}, nil
		case err != nil && !errors.Is(err, rundiff.ErrNoTree) && !errors.Is(err, rundiff.ErrNoBranch):
			return diffShown{}, err
		}
		treeErr := err
		if base, final, ok := rundiff.Pins(src.Canonical, md.ID); ok {
			pd, err := s.diffs.between(key+" final", src.Canonical, base, final)
			if err != nil {
				return diffShown{}, err
			}
			return diffShown{d: pd, dir: src.Canonical}, nil
		}
		if md.Status == run.StatusMerged {
			return diffShown{state: "unavailable", reason: notAvailable, prURL: s.runPRURL(md.Project, md.ID)}, nil
		}
		if treeErr == nil {
			return diffShown{d: d, dir: src.Dir, live: true}, nil
		}
		return diffShown{state: "notree", reason: noTreeReason(md, src, treeErr), prURL: s.runPRURL(md.Project, md.ID)}, nil
	case stage != "" && stage == s.shippedStage(md.Project, md.ID) && md.Status == run.StatusMerged:
		if at != "" {
			return diffShown{}, errNoSuchHead
		}
		return s.showShipped(md, src)
	}
	return diffShown{}, errNoDiffTab
}

// showReviewed is the diff a code comment was made on: its recorded base
// against head, read from the canonical repository's pin, or from the
// source tree when the pin is missing and the tree still has it. head
// must be one some code comment of the run records.
func (s *server) showReviewed(md *run.Metadata, src rundiff.Source, head, comment string) (diffShown, error) {
	f, err := input.Load(s.opts.Root, md.Project, md.ID)
	if err != nil {
		return diffShown{}, err
	}
	base := ""
	for _, e := range f.Notes {
		if a := e.Anchor; a != nil && a.IsCode() && a.Head == head && a.Base != "" && (comment == "" || strconv.Itoa(e.ID) == comment) {
			base = a.Base
			break
		}
	}
	if base == "" {
		return diffShown{}, errNoSuchHead
	}
	for _, dir := range []string{src.Canonical, src.Dir} {
		if rundiff.HasCommit(dir, head) && rundiff.HasCommit(dir, base) {
			d, err := s.diffs.between(md.Project+"/"+md.ID+" at", dir, base, head)
			if err != nil {
				return diffShown{}, err
			}
			return diffShown{d: d, dir: dir}, nil
		}
	}
	return diffShown{state: "notree", reason: fmt.Sprintf("The diff at %s is not on this box: it was not pinned, and the source tree no longer has it.", git.ShortSHA(head))}, nil
}

// showShipped is the range a merged run shipped, read from the canonical
// repository: the merged commit the journal records against the run's
// final and base pins (rundiff.ShippedRange).
func (s *server) showShipped(md *run.Metadata, src rundiff.Source) (diffShown, error) {
	key := md.Project + "/" + md.ID
	var merged, prURL string
	if idx, err := run.BuildJournalIndex(s.opts.Root); err == nil {
		merged, prURL = idx.Merged[key], idx.PRURL[key]
	}
	base, final, ok := rundiff.Pins(src.Canonical, md.ID)
	if !ok || merged == "" {
		return diffShown{state: "unavailable", branch: src.Default, reason: notAvailable, prURL: prURL}, nil
	}
	if !rundiff.HasCommit(src.Canonical, merged) {
		return diffShown{state: "pending", branch: src.Default, prURL: prURL, reason: fmt.Sprintf(
			"The merge, %s, is not in this box's copy of the project yet.", git.ShortSHA(merged))}, nil
	}
	rng, err := s.diffs.shipped(src.Canonical, merged, final, base)
	if err != nil {
		return diffShown{}, err
	}
	d, err := s.diffs.between(key+" shipped", src.Canonical, rng.Base, rng.Head)
	if err != nil {
		return diffShown{}, err
	}
	note := ""
	if !rng.Exact {
		note = "The merge's last commit alone: the merged result was changed while merging."
	}
	return diffShown{d: d, dir: src.Canonical, branch: src.Default, note: note, prURL: prURL}, nil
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
	mu          sync.Mutex
	diffs       map[string]*rundiff.Diff
	blobs       map[string][]string
	ranges      map[string]rundiff.Shipped
	commits     map[string]bool
	windows     map[baseWindowKey]baseWindowEntry
	baseRanges  map[baseRangeKey]baseRange
	inventories map[inventoryKey]*baseInventory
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
	d, err = rundiff.ReadBetween(src.Dir, base, head)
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

// between is the diff base..head in dir, cached under key while the pair
// holds.
func (c *diffCache) between(key, dir, base, head string) (*rundiff.Diff, error) {
	c.mu.Lock()
	d := c.diffs[key]
	c.mu.Unlock()
	if d != nil && d.Base == base && d.Head == head {
		return d, nil
	}
	d, err := rundiff.ReadBetween(dir, base, head)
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

// shipped is rundiff.ShippedRange, cached: its inputs are commit ids, so
// its answer never changes.
func (c *diffCache) shipped(canonical, merged, final, base string) (rundiff.Shipped, error) {
	key := canonical + " " + merged + " " + final + " " + base
	c.mu.Lock()
	rng, ok := c.ranges[key]
	c.mu.Unlock()
	if ok {
		return rng, nil
	}
	rng, err := rundiff.ShippedRange(canonical, merged, final, base)
	if err != nil {
		return rng, err
	}
	c.mu.Lock()
	if c.ranges == nil {
		c.ranges = map[string]rundiff.Shipped{}
	}
	c.ranges[key] = rng
	c.mu.Unlock()
	return rng, nil
}

// hasCommit is rundiff.HasCommit, cached once true: a commit a
// repository holds stays held while its pin does.
func (c *diffCache) hasCommit(dir, id string) bool {
	key := dir + " " + id
	c.mu.Lock()
	ok := c.commits[key]
	c.mu.Unlock()
	if ok || !rundiff.HasCommit(dir, id) {
		return ok
	}
	c.mu.Lock()
	if c.commits == nil {
		c.commits = map[string]bool{}
	}
	c.commits[key] = true
	c.mu.Unlock()
	return true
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
// Diff on the stage that writes the run's code, and on the stage that
// ships it once the run has merged. CanvasURL is the stage's own address.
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
func (s *server) diffStage(projectID, slug string) string {
	if s.opts.DiffStage == nil || s.opts.RunSource == nil {
		return ""
	}
	return s.opts.DiffStage(projectID, slug)
}

// shippedStage is Options.ShippedStage, nil-safe.
func (s *server) shippedStage(projectID, slug string) string {
	if s.opts.ShippedStage == nil || s.opts.RunSource == nil {
		return ""
	}
	return s.opts.ShippedStage(projectID, slug)
}

// hasDiffTab reports whether stage's page carries a Diff tab: the stage
// that writes the run's code always, the stage that ships it once the
// run has merged.
func (s *server) hasDiffTab(projectID, slug, stage string) bool {
	if stage == "" {
		return false
	}
	if stage == s.diffStage(projectID, slug) {
		return true
	}
	if stage != s.shippedStage(projectID, slug) {
		return false
	}
	md, err := run.Load(s.opts.Root, projectID, slug)
	return err == nil && md.Status == run.StatusMerged
}

// diffURL is the run's Diff page, empty when its workflow has none.
func (s *server) diffURL(projectID, slug string) string {
	return stageDiffURL(projectID, slug, s.diffStage(projectID, slug))
}

// stageDiffURL is stage's Diff tab, or "" for no stage.
func stageDiffURL(projectID, slug, stage string) string {
	if stage == "" {
		return ""
	}
	return "/run/" + projectID + "/" + slug + "/canvas/" + stage + diffTab
}

// diffTab names the Diff view in a stage's tab bar.
const diffTab = "/diff"

// stageTabs is the tab bar for one view of stage: current names the
// canvas file shown, empty for a file-form canvas, or diffTab. names are
// the stage's canvas files (nil for file form). Every stage has one, even
// with a single view, so every stage page reads the same way.
func (s *server) stageTabs(projectID, slug, stage, current string, names []string) *stageTabsVM {
	canvas := "/run/" + projectID + "/" + slug + "/canvas/" + stage
	tabs := &stageTabsVM{CanvasURL: canvas}
	for _, name := range names {
		tabs.Tabs = append(tabs.Tabs, stageTabVM{Label: run.CanvasLabel(name), File: name,
			URL: canvas + "/" + url.PathEscape(name), Current: current == name})
	}
	if len(names) == 0 {
		tabs.Tabs = append(tabs.Tabs, stageTabVM{Label: "Canvas", File: "content.md", URL: canvas, Current: current == ""})
	}
	if s.hasDiffTab(projectID, slug, stage) {
		tabs.Tabs = append(tabs.Tabs, stageTabVM{Label: "Diff", URL: canvas + diffTab, Current: current == diffTab})
	}
	s.countTabComments(tabs, projectID, slug, stage)
	return tabs
}

// countTabComments counts each tab's comments: a canvas file's by its
// stage and file, the Diff tab's every code comment.
func (s *server) countTabComments(tabs *stageTabsVM, projectID, slug, stage string) {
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
			if diff && stage != s.diffStage(projectID, slug) {
				continue // only build's Diff lists code comments
			}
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
// Diff tab of the stage that writes the run's code, and of the stage
// that ships it once the run has merged; showDiff says what each shows.
// ?full=<path> (repeatable) shows a file whole; ?view=inline|split
// overrides the cookie, which the page's script uses below the width two
// columns fit; ?at=<head> shows the diff a code comment was made on.
func (s *server) handleDiff(w http.ResponseWriter, r *http.Request) {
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
	src, err := s.opts.RunSource(projectID, slug)
	if err != nil {
		http.Error(w, "diff: "+err.Error(), http.StatusNotFound)
		return
	}
	query := r.URL.Query()
	at, comment := query.Get("at"), query.Get("comment")
	shown, err := s.showDiff(md, src, stage, at, comment)
	switch {
	case errors.Is(err, errNoDiffTab):
		http.Error(w, "diff: "+stage+" is not where this run's code is written or shipped", http.StatusNotFound)
		return
	case errors.Is(err, errNoSuchHead):
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	case err != nil:
		s.logf("diff %s/%s: %v", projectID, slug, err)
		http.Error(w, "diff: "+err.Error(), http.StatusInternalServerError)
		return
	}
	review := stage == s.diffStage(projectID, slug)
	if query.Has("find") || query.Has("worktree") {
		if !review {
			http.NotFound(w, r)
		} else if query.Has("find") {
			s.diffSearch(w, r, shown)
		} else {
			diffWorktreeStatus(w, r, shown, src)
		}
		return
	}
	var names []string
	if s.opts.CanvasCheckout != nil {
		if checkout, err := s.opts.CanvasCheckout(projectID, slug, stage); err == nil {
			names = s.canvasNames(checkout, projectID, slug, stage)
		}
	}
	tabs := s.stageTabs(projectID, slug, stage, diffTab, names)
	vm := diffVM{Project: projectID, Slug: slug, Stage: stage, Tabs: tabs, Branch: src.Branch, View: diffView(r), Note: shown.note}
	if shown.branch != "" {
		vm.Branch = shown.branch
	}
	if at != "" {
		q := diffPageQuery(r)
		q.Del("at")
		q.Del("comment")
		vm.CurrentURL = diffHref(r.URL.Path, q)
	}
	full := query["full"]
	// A comment's stored hunk and its link to the diff it was made on,
	// for a comment the page cannot show as it was.
	keep := func(c *commentVM, a input.Anchor) {
		c.Hunk = storedHunkVM(a.Hunk)
		if a.Head == "" || (a.Head == at && shown.d != nil && a.Base == shown.d.Base) {
			return
		}
		if s.diffs.hasCommit(src.Canonical, a.Head) || s.diffs.hasCommit(src.Dir, a.Head) {
			q := diffPageQuery(r)
			q.Set("at", a.Head)
			q.Set("comment", strconv.Itoa(c.ID))
			if a.Side == rundiff.Base {
				c.AsReviewed = baseCommentHref(r.URL.Path, q, a.Path, c.ID)
			} else {
				c.AsReviewed = fmt.Sprintf("%s#comment-%d", diffHref(r.URL.Path, q), c.ID)
			}
		}
	}

	// Code comments are build's review, made on build's diffs: only the
	// build stage's Diff tab lists them. What shipped is a plain diff.
	if shown.state != "" {
		vm.State, vm.Reason, vm.PRURL = shown.state, shown.reason, shown.prURL
		if review {
			vm.Comments = s.gatherComments(projectID, slug, input.Anchor.IsCode, func(c *commentVM, a input.Anchor) bool {
				c.Where = codeWhere(a.Path, a.Side, a.Start, a.End)
				keep(c, a)
				return false
			})
		}
		vm.Tabs.withStageCount(vm.Comments)
		s.renderPage(w, r, "diff.html", diffMeta(vm), vm)
		return
	}
	d, dir := shown.d, shown.dir
	vm.Identity = d.Identity()
	vm.BaseShort, vm.HeadShort = git.ShortSHA(d.Base), git.ShortSHA(d.Head)
	vm.Commits, vm.FileCount = d.Commits, len(d.Files)
	vm.Added, vm.Removed = d.Totals()
	vm.Live = shown.live && review
	if len(d.Files) == 0 {
		vm.State = "empty"
		// A pushed run whose branch is now inside the default branch
		// has nothing past its base: it is merged, not unstarted.
		if md.Status == run.StatusPushed {
			vm.Merged, vm.Default = true, src.Default
			vm.PRURL = s.runPRURL(projectID, slug)
		}
	}

	var baseWindow baseReaderWindow
	if review && query.Has("file") {
		baseWindow = s.openBaseReader(r, shown, &vm)
	}

	files := d.Files
	if len(files) > rundiff.MaxFiles {
		for _, f := range files[rundiff.MaxFiles:] {
			vm.Omitted = append(vm.Omitted, f.Path())
		}
		files = files[:rundiff.MaxFiles]
	}
	// Place every code comment first: placing decides which lines each
	// file must show.
	type want struct{ old, new [][2]int }
	wants := map[*rundiff.File]*want{}
	counts := map[*rundiff.File]int{}
	place := func(c *commentVM, a input.Anchor) bool {
		c.Where = codeWhere(a.Path, a.Side, a.Start, a.End)
		if a.Side == rundiff.Base {
			c.OpenFile = baseCommentHref(r.URL.Path, diffPageQuery(r), a.Path, c.ID)
		}
		if vm.Reader != nil {
			placed := s.placeBaseComment(r.Context(), dir, c, a, baseWindow)
			if placed && !c.Changed {
				c.OpenFile = ""
				if a.Base != d.Base || a.Head != d.Head {
					keep(c, a)
					c.Hunk = nil
				}
			} else {
				keep(c, a)
			}
			return placed
		}
		f := d.FileOn(a.Path, a.Side)
		if f == nil || !slices.Contains(files, f) {
			keep(c, a)
			return false
		}
		if a.IsWholeFile() {
			// Beside the file's header; changed once the file is not
			// the one commented on.
			c.Row = fmt.Sprintf("%d:file", slices.Index(d.Files, f))
			if c.Changed = f.BlobOn(a.Side) != a.Blob; c.Changed {
				keep(c, a)
			}
			counts[f]++
			c.OpenFile = ""
			return true
		}
		if !f.Lines() {
			keep(c, a)
			return false
		}
		lines, err := s.diffs.blob(dir, f.BlobOn(a.Side))
		if err != nil || len(lines) == 0 {
			keep(c, a)
			return false
		}
		start, end, changed := placeCode(lines, a, f.BlobOn(a.Side))
		c.Start, c.End, c.Changed = start, end, changed
		if changed {
			keep(c, a)
		}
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
		c.OpenFile = ""
		return true
	}
	if review {
		vm.Comments = s.gatherComments(projectID, slug, input.Anchor.IsCode, place)
		if vm.Comments != nil {
			vm.Comments.BaseReader = vm.Reader != nil
		}
	}
	if !shown.live && vm.Comments != nil {
		vm.Comments.Kept = vm.Comments.Open
		vm.Comments.Open = false
	}
	vm.Tabs.withStageCount(vm.Comments)
	if review {
		vm.Index = diffFilesIndex(r, vm, d, s.diffNominations(md))
		if vm.Reader != nil && vm.Reader.Blob != "" {
			vm.Reader.Read = vm.Index.readMarkAtBase(vm.Reader.Path, d.Base)
		}
	}
	if vm.Reader != nil || r.URL.Query().Get("live") == "1" {
		s.renderPage(w, r, "diff.html", diffMeta(vm), vm)
		return
	}

	split := vm.View == "split"
	imageQuery := reviewPairQuery(at, comment)
	for i, f := range files {
		fv := diffFileVM{
			N: i, Status: string(f.Status), Word: statusWord(f), Path: f.Path(),
			Added: f.Added, Removed: f.Removed, Binary: f.Binary,
			Lang: diffLang(f.Path()), Comments: counts[f], Split: split, Lines: f.Lines(),
		}
		if vm.Index != nil {
			fv.Read = vm.Index.Rows[i].Read // rows start with d.Files, in order
		}
		if f.Status == 'R' || f.Status == 'C' {
			fv.OldPath = f.OldPath
		}
		if f.OldMode != "" && f.NewMode != "" && f.OldMode != f.NewMode && f.OldMode != "000000" && f.NewMode != "000000" {
			fv.Mode = f.OldMode + " → " + f.NewMode
		}
		switch {
		case f.Status == 'T':
			// First: a type change may also be a submodule pointer or
			// binary, and a symlink's blob is no picture.
			fv.Note = "Type changed: no lines to show."
		case f.Submodule:
			fv.Note = "Submodule pointer: no lines to show."
		case f.Binary:
			if fv.Image = diffImage(r.URL.Path, imageQuery, f); fv.Image == nil {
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
			oldLines, errOld := s.diffs.blob(dir, f.OldBlob)
			newLines, errNew := s.diffs.blob(dir, f.NewBlob)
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

// reviewPairQuery carries the selector already validated by showDiff.
func reviewPairQuery(at, comment string) string {
	if at == "" {
		return ""
	}
	q := url.Values{"at": {at}}
	if comment != "" {
		q.Set("comment", comment)
	}
	return q.Encode()
}

func diffMeta(vm diffVM) pageMeta {
	return stageMeta(vm.Project, vm.Slug, vm.Stage, vm.Tabs, "Diff")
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
	q := diffPageQuery(r)
	paths := slices.DeleteFunc(q["full"], func(s string) bool { return s == p })
	q.Del("full")
	for _, path := range paths {
		q.Add("full", path)
	}
	less = diffHref(r.URL.Path, q)
	q.Add("full", p)
	more = diffHref(r.URL.Path, q)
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
func (s *server) runPRURL(projectID, slug string) string {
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

// diffCardVM is a Diff tab's line on the run page's card of its stage:
// the stage that writes the run's code, and the stage that ships it once
// the run is merged.
type diffCardVM struct {
	URL string
	// Note stands in for the counts when there is no diff to count.
	Note                  string
	Files, Added, Removed int
	// Review counts the distinct paths earlier gates nominate, on an
	// early card only (earlyDiffLink): it leads the line, apart from any
	// patch totals.
	Review   int
	Comments commentCounts
}

// diffCard is stage's Diff tab for its card, or nil. The build stage's is
// shown when the tab has a diff to show, the source tree's or the one MoE
// kept, or the run has any code comment, and carries the code comment
// counts; the shipping stage's is shown for what shipped, or for a merge
// not fetched yet, and carries none: only build's Diff lists comments.
func (s *server) diffCard(projectID, slug, stage string) *diffCardVM {
	if s.opts.RunSource == nil || !s.hasDiffTab(projectID, slug, stage) {
		return nil
	}
	md, err := run.Load(s.opts.Root, projectID, slug)
	if err != nil {
		return nil
	}
	src, err := s.opts.RunSource(projectID, slug)
	if err != nil {
		return nil
	}
	card := &diffCardVM{URL: stageDiffURL(projectID, slug, stage)}
	code := stage == s.diffStage(projectID, slug)
	if code {
		if f, err := input.Load(s.opts.Root, projectID, slug); err == nil {
			card.Comments = stageComments(f)[""]
		}
	}
	shown, err := s.showDiff(md, src, stage, "", "")
	switch {
	case err == nil && shown.d != nil:
		card.Files = len(shown.d.Files)
		card.Added, card.Removed = shown.d.Totals()
	case code && card.Comments.Total > 0:
		card.Note = "no source tree"
	case !code && err == nil && shown.state == "pending":
		card.Note = "merge not fetched yet"
	default:
		return nil
	}
	return card
}
