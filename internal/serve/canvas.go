package serve

import (
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

// canvasVM backs the canvas read-only page.
type canvasVM struct {
	Project  string
	Slug     string
	Stage    string
	Body     template.HTML // rendered markdown (empty when no file)
	ModTime  string        // relTime text, empty when no file
	ModTitle string        // the exact modified time
	Missing  bool          // true when the canvas file isn't on disk yet
	Path     string        // absolute path; surfaced in the empty-state message
	// Comments is the comment rail; nil leaves the page read-only.
	Comments *commentsVM
}

// handleCanvas renders a single stage canvas at
// GET /run/{project}/{slug}/canvas/{stage}. The checkout comes from
// Options.CanvasCheckout, which closes over the bureaucracy root and
// validates project → run → workflow → stage (mirrors
// `moe sdlc cat`). A missing canvas file is a 200 with an empty
// state, not a 404 — a stale bookmark shouldn't punish the reader.
func (s *Server) handleCanvas(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	stage := r.PathValue("stage")

	if s.opts.CanvasCheckout == nil {
		http.Error(w, "canvas not configured (Options.CanvasCheckout is nil)", http.StatusInternalServerError)
		return
	}
	checkout, err := s.opts.CanvasCheckout(projectID, slug, stage)
	if err != nil {
		http.Error(w, "canvas: "+err.Error(), http.StatusNotFound)
		return
	}

	vm := canvasVM{
		Project: projectID,
		Slug:    slug,
		Stage:   stage,
		Path:    filepath.Join(checkout, run.ContentPath(projectID, slug, stage)),
	}
	refs := s.canvasReferenceResolver(projectID)
	vm.Comments = s.gatherComments(projectID, slug, stage, checkout)
	body, mod, err := readCanvasAnchored(checkout, projectID, slug, stage, s.canvasFiles(projectID, slug, stage), refs, true)
	if err == nil && stage == dash.IntentDocID {
		body, mod, err = withIntentStatus(checkout, projectID, slug, body, mod, refs)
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

func canvasMeta(vm canvasVM) pageMeta {
	return pageMeta{Title: sentence(vm.Stage), Current: "project:" + vm.Project, Crumbs: []crumb{
		{Label: "Projects", Href: "/projects"}, {Label: vm.Project, Href: "/projects/" + vm.Project},
		{Label: vm.Slug, Href: "/run/" + vm.Project + "/" + vm.Slug}, {Label: vm.Stage},
	}}
}

// canvasFiles is Options.CanvasFiles, nil-safe.
func (s *Server) canvasFiles(projectID, slug, stage string) []string {
	if s.opts.CanvasFiles == nil {
		return nil
	}
	return s.opts.CanvasFiles(projectID, slug, stage)
}

// readCanvas reads a stage's canvases beneath checkout and renders
// their markdown. The read goes through run.ReadCanvasFiles, which
// confines every component to the checkout and refuses links and
// special files, and which decides the layout (content.md or
// content/). refs is a resolver from canvasReferenceResolver; a caller
// rendering several canvases into one page builds it once, since it
// caches run lookups.
//
// A file-form canvas renders exactly as it always has. A
// directory-form stage renders each file under its own label (Code,
// Test, …), declared files first in declaration order, then any extra
// Markdown file the agent added; a declared file not yet written shows
// a labelled missing state instead of vanishing. Nothing on disk at all
// returns an fs.ErrNotExist error so callers keep their empty state.
// modTime is the newest file's.
//
// A canvas is a run document, not part of the wiki/twin link graph, so
// it has no relative-link routes to resolve (nil route resolver: any
// relative link renders with its source target untouched).
func readCanvas(checkout, projectID, slug, stage string, declared []string, refs func(md.Reference) string) (template.HTML, time.Time, error) {
	return readCanvasAnchored(checkout, projectID, slug, stage, declared, refs, false)
}

// readCanvasAnchored is readCanvas for the canvas page: with anchored set
// each block carries its source lines (md.RenderAnchored) and each file
// its name as data-canvas-file ("" for a file-form canvas), which is the
// address a comment is written against.
func readCanvasAnchored(checkout, projectID, slug, stage string, declared []string, refs func(md.Reference) string, anchored bool) (template.HTML, time.Time, error) {
	files, err := run.ReadCanvasFiles(checkout, projectID, slug, stage)
	if err != nil {
		return "", time.Time{}, err
	}
	renderFile := func(body []byte) string {
		if anchored {
			return md.RenderAnchored(string(body), nil, refs)
		}
		return md.RenderWithReferences(string(body), nil, refs)
	}
	if len(files) == 1 && files[0].Name == "" {
		if anchored {
			return template.HTML("<div class=\"canvas-file\" data-canvas-file=\"\">\n" + renderFile(files[0].Body) + "</div>\n"), files[0].ModTime, nil
		}
		return template.HTML(renderFile(files[0].Body)), files[0].ModTime, nil
	}
	byName := map[string]run.CanvasFile{}
	for _, f := range files {
		byName[f.Name] = f
	}
	names := append([]string(nil), declared...)
	for _, f := range files {
		if !slices.Contains(names, f.Name) {
			names = append(names, f.Name)
		}
	}
	var b strings.Builder
	var mod time.Time
	for _, name := range names {
		label := template.HTMLEscapeString(run.CanvasLabel(name))
		file := template.HTMLEscapeString("content/" + name)
		attr := ""
		if anchored {
			attr = fmt.Sprintf(" data-canvas-file=\"%s\"", template.HTMLEscapeString(name))
		}
		fmt.Fprintf(&b, "<section class=\"canvas-file\"%s>\n<h2 class=\"canvas-file-label\">%s <span class=\"meta\">%s</span></h2>\n", attr, label, file)
		f, ok := byName[name]
		if !ok {
			fmt.Fprintf(&b, "<p class=\"meta\">no %s yet</p>\n</section>\n", file)
			continue
		}
		if f.ModTime.After(mod) {
			mod = f.ModTime
		}
		b.WriteString(renderFile(f.Body))
		b.WriteString("\n</section>\n")
	}
	return template.HTML(b.String()), mod, nil
}

// withIntentStatus joins an intent's status.md to its rendered canvas.
// Review writes status.md beside run.json and the operator writes
// the canvas, so the page shows the two the way a build shows code and
// test: each under its own label, canvas first. An intent with no
// status.md renders exactly as its canvas alone. checkout is the one
// CanvasCheckout returned, so a live session's status is read from the
// same tree as its canvas, under the same confinement.
func withIntentStatus(checkout, projectID, slug string, canvas template.HTML, mod time.Time, refs func(md.Reference) string) (template.HTML, time.Time, error) {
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
	b.WriteString(md.RenderWithReferences(status, nil, refs))
	b.WriteString("\n</section>\n")
	return template.HTML(b.String()), mod, nil
}

func (s *Server) canvasReferenceResolver(currentProject string) func(md.Reference) string {
	commitBase := ""
	if projectMD, err := project.Load(s.opts.Root, currentProject); err == nil {
		commitBase = githubCommitBase(projectMD.Remote)
	}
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
			if _, err := run.Load(s.opts.Root, projectID, slug); err == nil {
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
