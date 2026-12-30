package serve

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/twin"
)

// An image link in a Markdown file names a file in the same directory as
// that file. Each page family that renders a file has one route naming
// its directory. Checkout reads and Activity's publication reads share
// writeImage for response headers and content.
//
//	/run/{project}/{slug}/canvas/{stage}/image/{name}  the stage's canvas directory
//	/projects/{project}/activity/{slug}/{revision}/image/{name}  the published Design directory
//	/projects/{project}/knowledge/image/{name}         knowledge/ (its index)
//	/projects/{project}/knowledge/topics/image/{name}  knowledge/topics/
//	/projects/{project}/twin/image/{name}              digital-twin/
//	/lore/image/{name}                                 lore/

// imageURL is the md.Options.Image hook for a page whose Markdown file
// lives in the directory base serves: the name, escaped, under base.
func imageURL(base string) func(string) string {
	return func(name string) string { return base + "/image/" + url.PathEscape(name) }
}

func canvasImageBase(projectID, slug, stage string) string {
	return "/run/" + projectID + "/" + slug + "/canvas/" + stage
}

func knowledgeImageBase(projectID string) string { return "/projects/" + projectID + "/knowledge" }

func topicImageBase(projectID string) string { return knowledgeImageBase(projectID) + "/topics" }

func twinImageBase(projectID string) string { return "/projects/" + projectID + "/twin" }

const loreImageBase = "/lore"

// serveImage writes the image name from dir. It refuses any name that is
// not a bare file name with an image extension, reads only a regular file
// (no link, no special file) from the confined directory, takes the
// content type from the extension, and sandboxes the response so an SVG
// opened directly runs no script in the board's origin.
func (s *server) serveImage(w http.ResponseWriter, r *http.Request, dir *os.Root, name string) {
	kind := md.ImageType(name)
	if kind == "" {
		http.NotFound(w, r)
		return
	}
	body, info, err := atomicfile.ReadRegularWithInfo(dir, name)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.logf("image %s: %v", filepath.Join(dir.Name(), name), err)
		}
		http.NotFound(w, r)
		return
	}
	writeImage(w, r, name, kind, info.ModTime(), body)
}

func writeImage(w http.ResponseWriter, r *http.Request, name, kind string, modified time.Time, body []byte) {
	h := w.Header()
	h.Set("Content-Type", kind)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, modified, bytes.NewReader(body))
}

// serveImageUnder serves name from the directory rel beneath base, opened
// one checked component at a time. A directory that is missing, a link or
// not a directory is a 404.
func (s *server) serveImageUnder(w http.ResponseWriter, r *http.Request, base, rel, name string) {
	root, err := os.OpenRoot(base)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	dir, err := atomicfile.OpenDir(root, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer dir.Close()
	s.serveImage(w, r, dir, name)
}

// handleCanvasImage serves an image beside a stage's canvases, from the
// checkout the canvas page reads, so a live session's uncommitted image
// shows.
func (s *server) handleCanvasImage(w http.ResponseWriter, r *http.Request) {
	projectID, slug, stage := r.PathValue("project"), r.PathValue("slug"), r.PathValue("stage")
	if s.opts.CanvasCheckout == nil {
		http.NotFound(w, r)
		return
	}
	checkout, err := s.opts.CanvasCheckout(projectID, slug, stage)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dir, err := run.OpenCanvasDir(checkout, projectID, slug, stage)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer dir.Close()
	s.serveImage(w, r, dir, r.PathValue("name"))
}

func (s *server) handleKnowledgeImage(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	if !project.ValidID(projectID) {
		http.NotFound(w, r)
		return
	}
	s.serveImageUnder(w, r, s.opts.Root, filepath.Join("projects", projectID, "knowledge"), r.PathValue("name"))
}

func (s *server) handleTopicImage(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	if !project.ValidID(projectID) {
		http.NotFound(w, r)
		return
	}
	s.serveImageUnder(w, r, s.opts.Root, filepath.Join("projects", projectID, "knowledge", "topics"), r.PathValue("name"))
}

func (s *server) handleTwinImage(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	if !project.ValidID(projectID) {
		http.NotFound(w, r)
		return
	}
	s.serveImageUnder(w, r, s.opts.Root, filepath.Join("projects", projectID, twin.DirRel), r.PathValue("name"))
}

func (s *server) handleLoreImage(w http.ResponseWriter, r *http.Request) {
	s.serveImageUnder(w, r, s.opts.Root, lore.DirRel, r.PathValue("name"))
}
