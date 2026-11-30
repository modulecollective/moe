package run

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// A document's authored canvas takes one of two mutually exclusive
// shapes under documents/<doc>/:
//
//   - file form: content.md, the single canvas every stage had before
//     directory-form stages existed;
//   - directory form: content/, whose direct *.md files are the
//     canvases, read in filename order.
//
// Everything else in the document directory — prompts, transcripts,
// nested directories, non-Markdown files — is harness output or
// supporting material, never a canvas. Readers go through Canvases so
// no caller grows its own idea of which files count.

// contentDirName is the directory-form canvas directory under a
// document directory.
const contentDirName = "content"

// ErrAmbiguousLayout reports a document carrying both content.md and
// content/. Readers refuse to choose or merge the two.
var ErrAmbiguousLayout = errors.New("ambiguous canvas layout: both content.md and content/ exist")

// ContentDir returns the directory-form canvas directory for a document,
// relative to the bureaucracy root.
func ContentDir(projectID, id, docID string) string {
	return filepath.Join(DocDir(projectID, id, docID), contentDirName)
}

// ContentFilePath returns one named canvas file inside a directory-form
// document, relative to the bureaucracy root.
func ContentFilePath(projectID, id, docID, name string) string {
	return filepath.Join(ContentDir(projectID, id, docID), name)
}

// Canvas is one authored canvas file. Name is the file name inside
// content/ for the directory form and "" for the file form; Path is
// absolute (or relative to the caller's base, whichever docDir was).
type Canvas struct {
	Name string
	Path string
}

// DocCanvases lists the canvases of the document directory docDir.
// File form yields one Canvas with an empty Name; directory form yields
// its direct *.md files sorted by name. A document with neither returns
// (nil, nil) — the missing state, which callers render however they
// render a missing canvas. Both present is ErrAmbiguousLayout.
func DocCanvases(docDir string) ([]Canvas, error) {
	file := filepath.Join(docDir, "content.md")
	dir := filepath.Join(docDir, contentDirName)
	fileInfo, fileErr := os.Stat(file)
	dirInfo, dirErr := os.Stat(dir)
	if fileErr != nil && !errors.Is(fileErr, fs.ErrNotExist) {
		return nil, fileErr
	}
	if dirErr != nil && !errors.Is(dirErr, fs.ErrNotExist) {
		return nil, dirErr
	}
	if fileErr == nil && fileInfo.IsDir() {
		return nil, fmt.Errorf("%s: content.md is a directory, not a canvas", docDir)
	}
	hasFile := fileErr == nil
	hasDir := dirErr == nil && dirInfo.IsDir()
	switch {
	case hasFile && hasDir:
		return nil, fmt.Errorf("%s: %w", docDir, ErrAmbiguousLayout)
	case hasFile:
		return []Canvas{{Path: file}}, nil
	case !hasDir:
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []Canvas
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		out = append(out, Canvas{Name: e.Name(), Path: filepath.Join(dir, e.Name())})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Canvases is DocCanvases for (project, run, doc) under root.
func Canvases(root, projectID, id, docID string) ([]Canvas, error) {
	return DocCanvases(filepath.Join(root, DocDir(projectID, id, docID)))
}

// CanvasLabel is the display label for a directory-form canvas file:
// its name without the .md suffix, first letter upper-cased
// ("code.md" → "Code"). File-form canvases have no label.
func CanvasLabel(name string) string {
	base := strings.TrimSuffix(name, ".md")
	if base == "" {
		return ""
	}
	return strings.ToUpper(base[:1]) + base[1:]
}

// RenderDocCanvases reads docDir's canvases into one display string. A
// file-form canvas is returned verbatim, so every existing reader sees
// byte-identical output. Directory-form canvases are concatenated in
// filename order, each under a `==> content/<name> <==` label line.
//
// The result is for people and prompts to read. It is never input to a
// gate: gates parse each file on its own (a concatenation would let one
// file's fence answer for another's).
//
// No canvas at all returns an fs.ErrNotExist-wrapping error so callers
// keep their existing missing-file branches.
func RenderDocCanvases(docDir string) (string, error) {
	doc, err := os.OpenRoot(docDir)
	if err != nil {
		return "", err
	}
	defer doc.Close()
	return renderCanvases(doc)
}

func renderCanvases(doc *os.Root) (string, error) {
	_, fileErr := doc.Lstat("content.md")
	if fileErr != nil && !errors.Is(fileErr, fs.ErrNotExist) {
		return "", fileErr
	}
	content, dirErr := openCanvasDir(doc, contentDirName)
	if dirErr != nil && !errors.Is(dirErr, fs.ErrNotExist) {
		return "", dirErr
	}
	if content != nil {
		defer content.Close()
	}
	if fileErr == nil {
		if content != nil {
			return "", fmt.Errorf("%s: %w", doc.Name(), ErrAmbiguousLayout)
		}
		body, err := readCanvasFile(doc, "content.md")
		return string(body), err
	}
	if content == nil {
		return "", fmt.Errorf("%s: no canvas: %w", doc.Name(), fs.ErrNotExist)
	}
	entries, err := fs.ReadDir(content.FS(), ".")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".md") {
			continue
		}
		body, err := readCanvasFile(content, name)
		if err != nil {
			return "", err
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "==> %s/%s <==\n\n", contentDirName, name)
		b.Write(body)
		if len(body) > 0 && body[len(body)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("%s: no canvas: %w", doc.Name(), fs.ErrNotExist)
	}
	return b.String(), nil
}

// Open each directory relative to its checked parent. Root confines opens
// even during a rename and SameFile rejects a substituted directory.
func openCanvasDir(root *os.Root, rel string) (*os.Root, error) {
	if !filepath.IsLocal(rel) || rel == "." || filepath.Clean(rel) != rel {
		return nil, fmt.Errorf("invalid canvas directory: %q", rel)
	}
	parent := root
	for name := range strings.SplitSeq(rel, string(os.PathSeparator)) {
		info, err := parent.Lstat(name)
		var child *os.Root
		if err == nil {
			if !info.IsDir() {
				err = fmt.Errorf("canvas path is not a directory: %s", filepath.Join(parent.Name(), name))
			} else {
				child, err = parent.OpenRoot(name)
				if err == nil {
					var opened os.FileInfo
					opened, err = child.Stat(".")
					if err == nil && !os.SameFile(info, opened) {
						err = fmt.Errorf("canvas directory changed during open: %s", child.Name())
					}
				}
			}
		}
		if parent != root {
			parent.Close()
		}
		if err != nil {
			if child != nil {
				child.Close()
			}
			return nil, err
		}
		parent = child
	}
	return parent, nil
}

func readCanvasFile(root *os.Root, name string) ([]byte, error) {
	expected, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !expected.Mode().IsRegular() {
		return nil, fmt.Errorf("canvas is not a regular file: %s", filepath.Join(root.Name(), name))
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(expected, info) {
		return nil, fmt.Errorf("canvas changed during open: %s", filepath.Join(root.Name(), name))
	}
	return io.ReadAll(file)
}

// ReadCanvas renders a document beneath the selected checkout.
func ReadCanvas(root, projectID, id, docID string) (string, error) {
	checkout, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer checkout.Close()
	doc, err := openCanvasDir(checkout, DocDir(projectID, id, docID))
	if err != nil {
		return "", err
	}
	defer doc.Close()
	return renderCanvases(doc)
}

// ReadIntentStatus reads the separately maintained regular file in the run.
func ReadIntentStatus(root, projectID, id string) (string, error) {
	checkout, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer checkout.Close()
	dir, err := openCanvasDir(checkout, Dir(projectID, id))
	if err != nil {
		return "", err
	}
	defer dir.Close()
	body, err := readCanvasFile(dir, "status.md")
	return string(body), err
}
