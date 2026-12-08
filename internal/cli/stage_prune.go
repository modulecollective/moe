package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/modulecollective/moe/internal/md"
)

// A stage folder, projects/<p>/runs/<slug>/documents/<stage>/, keeps what
// MoE wrote and the images its canvas shows. pruneStageFolder deletes
// everything else from the worktree, tracked or not, before the turn
// commit stages the folder, so the folder's `git add` carries each
// deletion. The canvas naming an image is the agent's request to keep it;
// a log, a script or a dump has no way to ask.

// harnessFileRe names the files MoE writes into a stage folder beside the
// canvas: the prompt snapshot and the mirrored transcript of each backend
// (run.PromptPathFor, run.ThreadPathFor).
var harnessFileRe = regexp.MustCompile(`^(prompt-[a-z0-9][a-z0-9-]*\.md|thread-[a-z0-9][a-z0-9-]*\.jsonl)$`)

// prunedShown caps how many removed paths reportPruned names one by one.
const prunedShown = 20

// pruneStageFolder removes from the stage folder rel (relative to root)
// every file and directory outside its keep set, and returns the removed
// files, root-relative and slash-separated, in path order. The keep set
// is:
//
//   - the canvases: content.md, and each direct *.md file in content/
//     (both, when both exist — the ambiguous layout is the stage gate's
//     to report, not this step's to resolve);
//   - prompt-<agent>.md and thread-<agent>.jsonl at the folder's top;
//   - each regular file beside a canvas whose name md.ImageType accepts
//     and which a canvas in that directory names in an image link, as
//     the board's renderer reads it (imagesNamed).
//
// Only regular files are kept: a link or special file under a kept name
// is removed. A missing folder, or one with no canvas, removes nothing:
// there is no canvas to say what it shows, and the hygiene gate reports a
// filed run directory without one.
func pruneStageFolder(root, rel string) ([]string, error) {
	dir := filepath.Join(root, rel)
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("prune %s: %w", rel, err)
	}
	if !info.IsDir() {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("prune %s: %w", rel, err)
	}
	keep := map[string]bool{}
	var contentDir bool
	for _, e := range entries {
		switch {
		case e.Name() == "content.md" && e.Type().IsRegular():
			keep[e.Name()] = true
		case harnessFileRe.MatchString(e.Name()) && e.Type().IsRegular():
			keep[e.Name()] = true
		case e.Name() == "content" && e.IsDir():
			contentDir = true
		}
	}
	if !keep["content.md"] && !contentDir {
		return nil, nil
	}
	if keep["content.md"] {
		if err := keepShownImages(dir, entries, []string{"content.md"}, keep, ""); err != nil {
			return nil, fmt.Errorf("prune %s: %w", rel, err)
		}
	}
	var removed []string
	if contentDir {
		keep["content"] = true
		sub := filepath.Join(dir, "content")
		subEntries, err := os.ReadDir(sub)
		if err != nil {
			return nil, fmt.Errorf("prune %s: %w", rel, err)
		}
		var canvases []string
		for _, e := range subEntries {
			if strings.HasSuffix(e.Name(), ".md") && e.Type().IsRegular() {
				keep["content/"+e.Name()] = true
				canvases = append(canvases, e.Name())
			}
		}
		if err := keepShownImages(sub, subEntries, canvases, keep, "content/"); err != nil {
			return nil, fmt.Errorf("prune %s: %w", rel, err)
		}
		if removed, err = removeUnkept(root, rel, "content/", subEntries, keep); err != nil {
			return nil, err
		}
	}
	top, err := removeUnkept(root, rel, "", entries, keep)
	if err != nil {
		return nil, err
	}
	removed = append(removed, top...)
	sort.Strings(removed)
	return removed, nil
}

// keepShownImages marks, in keep under prefix, each regular file among
// entries of dir that an image link in one of the canvases (names of
// files in dir) shows.
func keepShownImages(dir string, entries []os.DirEntry, canvases []string, keep map[string]bool, prefix string) error {
	shown := map[string]bool{}
	for _, name := range canvases {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		for n := range imagesNamed(string(body)) {
			shown[n] = true
		}
	}
	for _, e := range entries {
		if shown[e.Name()] && e.Type().IsRegular() {
			keep[prefix+e.Name()] = true
		}
	}
	return nil
}

// imagesNamed is the set of file names the board would draw as images
// when it renders body: the renderer itself collects them through its
// image hook, so fenced code, inline code and every other parsing rule
// match the canvas page with no second parser.
func imagesNamed(body string) map[string]bool {
	names := map[string]bool{}
	md.RenderWith(body, md.Options{Image: func(name string) string {
		names[name] = true
		return name
	}})
	return names
}

// removeUnkept removes each of entries (children of rel/prefix) whose
// prefixed name is not in keep, and returns the regular files and other
// leaves it removed, root-relative and slash-separated, in path order.
func removeUnkept(root, rel, prefix string, entries []os.DirEntry, keep map[string]bool) ([]string, error) {
	var removed []string
	for _, e := range entries {
		if keep[prefix+e.Name()] {
			continue
		}
		abs := filepath.Join(root, rel, filepath.FromSlash(prefix), e.Name())
		leaves, err := leafPaths(root, abs)
		if err != nil {
			return nil, fmt.Errorf("prune %s: %w", rel, err)
		}
		if err := os.RemoveAll(abs); err != nil {
			return nil, fmt.Errorf("prune %s: %w", rel, err)
		}
		removed = append(removed, leaves...)
	}
	sort.Strings(removed)
	return removed, nil
}

// leafPaths lists what removing abs deletes, for the report: every
// non-directory under it, or the directory itself when it is empty,
// root-relative and slash-separated. A link to a directory is a leaf.
func leafPaths(root, abs string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if empty, err := dirEmpty(p); err != nil || !empty {
				return err
			}
		}
		r, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(r))
		return nil
	})
	return out, err
}

func dirEmpty(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	return len(entries) == 0, err
}

// reportPruned names each removed path on w, up to prunedShown, and
// counts the rest.
func reportPruned(w io.Writer, removed []string) {
	for i, p := range removed {
		if i == prunedShown {
			moePrintf(w, "not kept: %d more\n", len(removed)-prunedShown)
			return
		}
		moePrintf(w, "not kept: %s\n", p)
	}
}

// pruneAndReport is pruneStageFolder followed by reportPruned.
func pruneAndReport(root, rel string, w io.Writer) error {
	removed, err := pruneStageFolder(root, rel)
	if err != nil {
		return err
	}
	reportPruned(w, removed)
	return nil
}
