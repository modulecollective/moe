package serve

import (
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

// canvasVM backs the canvas read-only page.
type canvasVM struct {
	Project     string
	Slug        string
	Stage       string
	File        string        // the canvas file shown, empty for a file-form canvas
	Body        template.HTML // rendered markdown (empty when no file)
	ModTime     string        // relTime text, empty when no file
	ModTitle    string        // the exact modified time
	Missing     bool          // true when the canvas file isn't on disk yet
	ReviewURL   string
	ReviewCount int
	Gate        string // the file's gate status, as its card shows it; empty for none
	// GateLines is a longer valid gate's JSON fence as data-lines reads
	// it ("12-20"), which canvas.js folds to a preview; empty for a gate
	// short enough to show whole, or none.
	GateLines string
	Path      string // absolute path; surfaced in the empty-state message
	// Comments is the comment rail; nil leaves the page read-only.
	Comments *commentsVM
	// EditURL is the Edit brief link beside the heading (briefEditURL):
	// set on a staged run's first-stage canvas while it is open to an
	// edit, present or missing. EditTitle is its tooltip.
	EditURL, EditTitle string
	// Tabs switches between a stage's views: Canvas for a file-form stage
	// or one per canvas file of a directory-form one, and Diff on a stage
	// that has one. Present even when the stage has one view.
	Tabs *stageTabsVM
}

// handleCanvas renders a stage canvas at
// GET /run/{project}/{slug}/canvas/{stage}, and one file of a
// directory-form stage at …/canvas/{stage}/{file}. The bare route of a
// directory-form stage redirects to its first file, so each file has one
// address. The checkout comes from Options.CanvasCheckout, which closes
// over the bureaucracy root and validates project → run → workflow →
// stage (mirrors `moe sdlc cat`). A missing canvas file is a 200 with an
// empty state, not a 404 — a stale bookmark shouldn't punish the reader.
func (s *server) handleCanvas(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	stage := r.PathValue("stage")
	file := r.PathValue("file")

	if s.opts.CanvasCheckout == nil {
		http.Error(w, "canvas not configured (Options.CanvasCheckout is nil)", http.StatusInternalServerError)
		return
	}
	checkout, err := s.opts.CanvasCheckout(projectID, slug, stage)
	if err != nil {
		http.Error(w, "canvas: "+err.Error(), http.StatusNotFound)
		return
	}
	names := s.canvasNames(checkout, projectID, slug, stage)
	switch {
	case file == "" && len(names) > 0:
		target := "/run/" + projectID + "/" + slug + "/canvas/" + stage + "/" + url.PathEscape(names[0])
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	case file != "" && !slices.Contains(names, file):
		http.Error(w, fmt.Sprintf("canvas: %s has no canvas file %q", stage, file), http.StatusNotFound)
		return
	}

	vm := canvasVM{
		Project: projectID,
		Slug:    slug,
		Stage:   stage,
		File:    file,
		Path:    filepath.Join(checkout, run.ContentPath(projectID, slug, stage)),
		Tabs:    s.stageTabs(projectID, slug, stage, file, names),
	}
	if file != "" {
		vm.Path = filepath.Join(checkout, run.ContentFilePath(projectID, slug, stage, file))
	}
	if file == "" {
		if md, err := run.Load(s.opts.Root, projectID, slug); err == nil {
			vm.EditURL, vm.EditTitle = s.briefEditURL(md, stage), editBriefTip
		} else {
			s.logf("canvas %s/%s: load run: %v", projectID, slug, err)
		}
	}
	refs := s.canvasReferenceResolver(projectID)
	vm.Comments = s.canvasComments(projectID, slug, stage, file, checkout)
	vm.Tabs.withStageCount(vm.Comments)
	body, raw, mod, err := readCanvas(checkout, projectID, slug, stage, file, requestOrigin(r), refs, imageURL(canvasImageBase(projectID, slug, stage)))
	if err == nil {
		if s.opts.CanvasGate != nil {
			gate := s.opts.CanvasGate(stage, file, raw)
			vm.Gate = gate.Status
			vm.GateLines = gatePreviewLines(gate)
			if vm.ReviewURL = s.diffURL(projectID, slug); vm.ReviewURL != "" {
				vm.ReviewCount = reviewPathCount(gate.ReviewFiles)
			}
		}
	}
	if err == nil && stage == dash.IntentDocID {
		body, mod, err = withIntentStatus(checkout, projectID, slug, requestOrigin(r), body, mod, refs)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			vm.Missing = true
			s.renderPage(w, r, "canvas.html", canvasMeta(vm), vm)
			return
		}
		s.logf("canvas read %s: %v", vm.Path, err)
		http.Error(w, "canvas read: "+err.Error(), http.StatusInternalServerError)
		return
	}
	vm.Body = body
	if !mod.IsZero() {
		vm.ModTime, vm.ModTitle = relTime(time.Now(), mod)
	}
	s.renderPage(w, r, "canvas.html", canvasMeta(vm), vm)
}

// gatePreviewLines is the fence range of a valid gate whose payload runs
// past gatePreviewRows lines, for canvas.js to fold; "" otherwise.
func gatePreviewLines(g CanvasGate) string {
	switch g.Status {
	case "ready", "blocked", "close":
	default:
		return ""
	}
	if g.Start <= 0 || g.End-g.Start-1 <= gatePreviewRows {
		return ""
	}
	return strconv.Itoa(g.Start) + "-" + strconv.Itoa(g.End)
}

// gatePreviewRows is how many payload lines a folded gate shows.
const gatePreviewRows = 4

func canvasMeta(vm canvasVM) pageMeta {
	tab := ""
	if vm.File != "" {
		tab = run.CanvasLabel(vm.File)
	}
	return stageMeta(vm.Project, vm.Slug, vm.Stage, vm.Tabs, tab)
}

// stageMeta is the title and crumbs of one view of a stage: a canvas
// file, or a Diff tab. Every view reads "Stage · Tab" and ends
// "… › Stage › Tab", the stage linking to its first view. tab is the
// view's label when the tab row does not name one.
func stageMeta(project, slug, stage string, tabs *stageTabsVM, tab string) pageMeta {
	name := sentence(stage)
	if tabs != nil {
		for _, t := range tabs.Tabs {
			if t.Current {
				tab = t.Label
			}
		}
	}
	crumbs := projectCrumbs(project, crumb{Label: slug, Href: "/run/" + project + "/" + slug})
	if tab == "" {
		return pageMeta{Title: name, Current: "project:" + project, Crumbs: append(crumbs, crumb{Label: name})}
	}
	stageCrumb := crumb{Label: name}
	if tabs != nil {
		stageCrumb.Href = tabs.CanvasURL
	}
	return pageMeta{Title: name + " · " + tab, Current: "project:" + project, Crumbs: append(crumbs, stageCrumb, crumb{Label: tab})}
}

// canvasFiles is Options.CanvasFiles, nil-safe.
func (s *server) canvasFiles(projectID, slug, stage string) []string {
	if s.opts.CanvasFiles == nil {
		return nil
	}
	return s.opts.CanvasFiles(projectID, slug, stage)
}

// canvasNames is a directory-form stage's canvas files, each its own view:
// the declared ones first in declaration order, then any extra Markdown
// file the agent added. Nil for a file-form stage. A read that fails
// leaves the declared names, so the failing file's own view reports it.
func (s *server) canvasNames(checkout, projectID, slug, stage string) []string {
	names := append([]string(nil), s.canvasFiles(projectID, slug, stage)...)
	files, err := run.ReadCanvasFiles(checkout, projectID, slug, stage)
	if err != nil {
		return names
	}
	for _, f := range files {
		if f.Name != "" && !slices.Contains(names, f.Name) {
			names = append(names, f.Name)
		}
	}
	return names
}

// readCanvas reads one canvas beneath checkout and renders its markdown:
// the file-form canvas when file is empty, else that file of a
// directory-form stage. The read goes through run.ReadCanvasFiles, which
// confines every component to the checkout and refuses links and special
// files. A canvas not on disk returns an fs.ErrNotExist error so callers
// keep their empty state. refs is a resolver from canvasReferenceResolver.
//
// A canvas is a run document, not part of the wiki/twin link graph, so
// it has no relative-link routes to resolve (nil route resolver: any
// relative link renders with its source target untouched).
//
// Each block carries its source lines (md.Options.Anchored) and the file
// its name as data-canvas-file ("" for a file-form canvas), which is the
// address a comment is written against. image is the md.Options.Image
// hook for the stage's canvas directory, and origin the page's own
// (md.Options.Origin).
func readCanvas(checkout, projectID, slug, stage, file, origin string, refs func(md.Reference) string, image func(string) string) (template.HTML, string, time.Time, error) {
	files, err := run.ReadCanvasFiles(checkout, projectID, slug, stage)
	if err != nil {
		return "", "", time.Time{}, err
	}
	for _, f := range files {
		if f.Name != file {
			continue
		}
		attr := template.HTMLEscapeString(f.Name)
		return template.HTML("<div class=\"canvas-file\" data-canvas-file=\"" + attr + "\">\n" + md.RenderWith(string(f.Body), md.Options{Reference: refs, Image: image, Anchored: true, HeadingIDs: true, Origin: origin}) + "</div>\n"), string(f.Body), f.ModTime, nil
	}
	return "", "", time.Time{}, fmt.Errorf("canvas %s %q: %w", stage, file, fs.ErrNotExist)
}

// withIntentStatus joins an intent's status.md to its rendered canvas.
// Review writes status.md beside run.json and the operator writes
// the canvas, so the page shows the two the way a build shows code and
// test: each under its own label, canvas first. An intent with no
// status.md renders exactly as its canvas alone. checkout is the one
// CanvasCheckout returned, so a live session's status is read from the
// same tree as its canvas, under the same confinement.
func withIntentStatus(checkout, projectID, slug, origin string, canvas template.HTML, mod time.Time, refs func(md.Reference) string) (template.HTML, time.Time, error) {
	status, statusMod, err := run.ReadIntentStatus(checkout, projectID, slug)
	if errors.Is(err, fs.ErrNotExist) {
		return canvas, mod, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if statusMod.After(mod) {
		mod = statusMod
	}
	var b strings.Builder
	b.WriteString("<section class=\"canvas-file\">\n<h2 class=\"canvas-file-label\">Intent <span class=\"meta\">content.md</span></h2>\n")
	b.WriteString(string(canvas))
	b.WriteString("\n</section>\n<section class=\"canvas-file\">\n<h2 class=\"canvas-file-label\">Status <span class=\"meta\">status.md</span></h2>\n")
	b.WriteString(md.RenderWith(status, md.Options{Reference: refs, Origin: origin}))
	b.WriteString("\n</section>\n")
	return template.HTML(b.String()), mod, nil
}

func (s *server) canvasReferenceResolver(currentProject string) func(md.Reference) string {
	commitBase := ""
	if projectMD, err := project.Load(s.opts.Root, currentProject); err == nil {
		commitBase = githubCommitBase(projectMD.Remote)
	}
	return canvasReferences(currentProject, commitBase, func(projectID, slug string) bool {
		_, err := run.Load(s.opts.Root, projectID, slug)
		return err == nil
	})
}

func canvasReferences(currentProject, commitBase string, runExists func(projectID, slug string) bool) func(md.Reference) string {
	runs := make(map[string]string)
	return func(ref md.Reference) string {
		switch ref.Kind {
		case md.ReferenceCommit:
			if commitBase != "" {
				return commitBase + ref.Text
			}
		case md.ReferenceRun:
			projectID, slug := currentProject, ref.Text
			if qualifiedProject, qualifiedSlug, ok := strings.Cut(ref.Text, "/"); ok {
				projectID, slug = qualifiedProject, qualifiedSlug
			}
			if !project.ValidID(projectID) || !slugPattern.MatchString(slug) {
				return ""
			}
			id := projectID + "/" + slug
			if href, ok := runs[id]; ok {
				return href
			}
			runs[id] = ""
			if runExists(projectID, slug) {
				runs[id] = "/run/" + id
			}
			return runs[id]
		}
		return ""
	}
}

func githubCommitBase(remote string) string {
	const (
		httpsPrefix = "https://github.com/"
		sshPrefix   = "git@github.com:"
	)
	var path string
	switch {
	case strings.HasPrefix(remote, httpsPrefix):
		path = strings.TrimPrefix(remote, httpsPrefix)
	case strings.HasPrefix(remote, sshPrefix):
		path = strings.TrimPrefix(remote, sshPrefix)
	default:
		return ""
	}
	owner, repo, ok := strings.Cut(path, "/")
	if !ok || strings.Contains(repo, "/") {
		return ""
	}
	repo = strings.TrimSuffix(repo, ".git")
	if !githubPathPart(owner) || !githubPathPart(repo) {
		return ""
	}
	return "https://github.com/" + owner + "/" + repo + "/commit/"
}

func githubPathPart(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}
