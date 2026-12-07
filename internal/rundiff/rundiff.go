// Package rundiff reads a run's committed branch diff: the run branch in
// its source tree against its merge base with the project's default
// branch, the diff review judges. Both ends are commits; the working tree
// is never read for content.
//
// The board's Diff page renders it and the input writer resolves a code
// comment against it, so both see the same files, sides and lines.
package rundiff

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/git"
)

// Bounds, baked in: a file over MaxRows rows renders without its lines,
// and a diff over MaxFiles files renders the first MaxFiles.
const (
	MaxRows  = 5000
	MaxFiles = 400
)

var (
	// ErrNoTree reports a run with no source tree on this box.
	ErrNoTree = errors.New("rundiff: no source tree")
	// ErrNoBranch reports a source tree without the run's branch.
	ErrNoBranch = errors.New("rundiff: no run branch")
)

// Source is where a run's diff is read: the source tree, the run branch
// and the project's default branch, by name. Canonical is the project's
// canonical repository (projects/<p>/src), where a run's review refs are
// pinned and read once the source tree is gone; empty leaves pins off.
type Source struct {
	Dir       string
	Branch    string
	Default   string
	Canonical string
}

// Side names one side of the diff in a comment address: Base for a line
// of the old file, Run (empty) for a line of the run's file.
const (
	Run  = ""
	Base = "base"
)

// Diff is a run's committed branch diff, named by its two commit ids.
type Diff struct {
	// Base is the merge base, Head the run branch tip.
	Base, Head string
	Branch     string
	// Commits counts the commits from Base to Head.
	Commits int
	Files   []*File
}

// Identity names the diff by its pair of commit ids.
func (d *Diff) Identity() string { return d.Base + ".." + d.Head }

// Totals sums the rows added and removed across every file.
func (d *Diff) Totals() (added, removed int) {
	for _, f := range d.Files {
		added += f.Added
		removed += f.Removed
	}
	return
}

// File is one file of the diff.
type File struct {
	// Status is Git's letter: A, M, D, R, C or T.
	Status     byte
	Similarity int
	// OldPath and NewPath are the file's paths on each side; one is empty
	// for an added or deleted file.
	OldPath, NewPath string
	OldBlob, NewBlob string
	OldMode, NewMode string
	Binary           bool
	Submodule        bool
	// TooLarge marks a diff over MaxRows rows; its hunks are dropped.
	TooLarge       bool
	Added, Removed int
	Hunks          []Hunk
}

// Path is the file's path on the run's side, else on the base side.
func (f *File) Path() string {
	if f.NewPath != "" {
		return f.NewPath
	}
	return f.OldPath
}

// PathOn is the file's path on side, empty when the file has no such side.
func (f *File) PathOn(side string) string {
	if side == Base {
		return f.OldPath
	}
	return f.NewPath
}

// BlobOn is the file's blob id on side, empty when it has no such side.
func (f *File) BlobOn(side string) string {
	if side == Base {
		return f.OldBlob
	}
	return f.NewBlob
}

// Lines says whether the file has lines to show and address: not binary,
// not a submodule pointer, not a type change, not over the row bound.
func (f *File) Lines() bool { return !f.Binary && !f.Submodule && f.Status != 'T' && !f.TooLarge }

// Hunk is a run of rows with its header.
type Hunk struct {
	OldStart, OldCount int
	NewStart, NewCount int
	// Context is the function context Git prints after the header.
	Context string
	Rows    []Row
}

// Header is the hunk's `@@ -a,b +c,d @@` line, context included.
func (h Hunk) Header() string {
	s := fmt.Sprintf("@@ -%d,%d +%d,%d @@", h.OldStart, h.OldCount, h.NewStart, h.NewCount)
	if h.Context != "" {
		s += " " + h.Context
	}
	return s
}

// Row kinds.
const (
	Context = ' '
	Added   = '+'
	Removed = '-'
)

// Row is one line of a hunk. Old and New are its 1-based line numbers on
// each side, zero on the side it is not a line of.
type Row struct {
	Kind     byte
	Old, New int
	Text     string
}

// FileOn returns the file of the diff whose path on side is path, nil
// when the diff has none.
func (d *Diff) FileOn(path, side string) *File {
	for _, f := range d.Files {
		if p := f.PathOn(side); p != "" && p == path {
			return f
		}
	}
	return nil
}

// Read resolves src's refs and reads the diff between them. A source
// tree that is not a repository is ErrNoTree; one without the run branch
// is ErrNoBranch.
func Read(src Source) (*Diff, error) {
	base, head, err := Ends(src)
	if err != nil {
		return nil, err
	}
	return ReadBetween(src.Dir, src.Branch, base, head)
}

// Ends resolves the pair of commits a diff is named by: the merge base of
// the run branch with the default branch, and the run branch tip. It is
// the cheap half of Read, so a caller can tell whether a diff it holds is
// still current.
func Ends(src Source) (base, head string, err error) {
	if src.Dir == "" || !git.Probe(src.Dir, "rev-parse", "--git-dir") {
		return "", "", ErrNoTree
	}
	head, err = git.ResolveCommit(src.Dir, "refs/heads/"+src.Branch)
	if err != nil {
		return "", "", fmt.Errorf("%w: %s", ErrNoBranch, src.Branch)
	}
	var def string
	for _, ref := range []string{"refs/remotes/origin/" + src.Default, "refs/heads/" + src.Default} {
		if def, err = git.ResolveCommit(src.Dir, ref); err == nil {
			break
		}
	}
	if def == "" {
		return "", "", fmt.Errorf("rundiff: no default branch %q in %s", src.Default, src.Dir)
	}
	out, err := git.OutputLocal(src.Dir, "merge-base", def, head)
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(out), head, nil
}

// diffArgs are the options both reads share: no external drivers, no
// colour, submodule pointers shown, renames found, prefixes fixed. The
// context width goes on the patch read alone, since -U implies a patch.
func diffArgs(extra ...string) []string {
	args := []string{"-c", "core.quotePath=false", "diff", "--no-ext-diff", "--no-textconv", "--no-color",
		"--ignore-submodules=none", "-M", "--src-prefix=a/", "--dst-prefix=b/"}
	return append(args, extra...)
}

// ReadBetween reads the diff between two commits in dir.
func ReadBetween(dir, branch, base, head string) (*Diff, error) {
	d := &Diff{Base: base, Head: head, Branch: branch}
	if n, err := git.OutputLocal(dir, "rev-list", "--count", base+".."+head); err == nil {
		d.Commits, _ = strconv.Atoi(strings.TrimSpace(n))
	}
	raw, err := git.OutputLocal(dir, diffArgs("--raw", "-z", "--abbrev=40", base, head)...)
	if err != nil {
		return nil, err
	}
	files, err := parseRaw(raw)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return d, nil
	}
	patch, err := git.OutputLocal(dir, diffArgs("--patch", "--unified=3", base, head)...)
	if err != nil {
		return nil, err
	}
	if err := pairSections(files, splitPatch(patch)); err != nil {
		return nil, err
	}
	d.Files = files
	return d, nil
}

// pairSections parses the patch's sections into the raw list's files, in
// order. A type-changed file (T) takes two sections, since Git prints it
// as a deletion and then a creation; every other file takes one. Any
// other count is an error for the whole diff, since nothing after a
// miscount can be trusted to line up.
func pairSections(files []*File, sections [][]string) error {
	want := len(files)
	for _, f := range files {
		if f.Status == 'T' {
			want++
		}
	}
	if len(sections) != want {
		return fmt.Errorf("rundiff: %d files listed (%d sections expected), %d in the patch", len(files), want, len(sections))
	}
	next := 0
	for _, f := range files {
		n := 1
		if f.Status == 'T' {
			n = 2
		}
		for _, s := range sections[next : next+n] {
			if err := parseSection(f, s); err != nil {
				return fmt.Errorf("rundiff: %s: %w", f.Path(), err)
			}
		}
		next += n
		if f.Status == 'T' {
			f.Hunks = nil
		}
	}
	return nil
}

// parseRaw reads `diff --raw -z` output: per file, a `:` header with
// modes, blob ids and status, then one path, or two for a rename or copy.
func parseRaw(raw string) ([]*File, error) {
	var files []*File
	parts := strings.Split(raw, "\x00")
	for i := 0; i < len(parts); i++ {
		head := parts[i]
		if head == "" {
			continue
		}
		if !strings.HasPrefix(head, ":") {
			return nil, fmt.Errorf("rundiff: raw line %q", head)
		}
		fields := strings.Fields(head[1:])
		if len(fields) != 5 || len(fields[4]) == 0 {
			return nil, fmt.Errorf("rundiff: raw line %q", head)
		}
		f := &File{OldMode: fields[0], NewMode: fields[1], Status: fields[4][0]}
		f.Similarity, _ = strconv.Atoi(fields[4][1:])
		if !zeroID(fields[2]) {
			f.OldBlob = fields[2]
		}
		if !zeroID(fields[3]) {
			f.NewBlob = fields[3]
		}
		if i+1 >= len(parts) {
			return nil, fmt.Errorf("rundiff: raw line %q has no path", head)
		}
		i++
		src := parts[i]
		dst := src
		if f.Status == 'R' || f.Status == 'C' {
			if i+1 >= len(parts) {
				return nil, fmt.Errorf("rundiff: raw line %q has one path", head)
			}
			i++
			dst = parts[i]
		}
		switch f.Status {
		case 'A':
			f.NewPath = dst
		case 'D':
			f.OldPath = src
		default:
			f.OldPath, f.NewPath = src, dst
		}
		f.Submodule = f.OldMode == "160000" || f.NewMode == "160000"
		files = append(files, f)
	}
	return files, nil
}

func zeroID(id string) bool { return strings.Trim(id, "0") == "" }

// splitPatch cuts patch text into its `diff --git` sections: one per file,
// two for a type change (see pairSections). A section starts
// at a `diff --git ` line; a content line can never start one, since every
// row is prefixed with a space, plus or minus.
func splitPatch(patch string) [][]string {
	var out [][]string
	lines := strings.Split(patch, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "diff --git ") {
			out = append(out, nil)
		}
		if len(out) > 0 {
			out[len(out)-1] = append(out[len(out)-1], l)
		}
	}
	return out
}

// parseSection reads one patch section into f's hunks and counts. Paths
// come from the raw list, never from these header lines.
func parseSection(f *File, lines []string) error {
	i := 0
	for ; i < len(lines) && !strings.HasPrefix(lines[i], "@@ "); i++ {
		if strings.HasPrefix(lines[i], "Binary files ") || lines[i] == "GIT binary patch" {
			f.Binary = true
		}
	}
	rows := 0
	for i < len(lines) {
		h, n, err := parseHunk(lines[i:])
		if err != nil {
			return err
		}
		i += n
		for _, r := range h.Rows {
			switch r.Kind {
			case Added:
				f.Added++
			case Removed:
				f.Removed++
			}
		}
		rows += len(h.Rows)
		f.Hunks = append(f.Hunks, h)
	}
	if f.Submodule || f.Binary {
		f.Hunks = nil
	}
	if rows > MaxRows {
		f.TooLarge, f.Hunks = true, nil
	}
	return nil
}

// parseHunk reads one hunk from its header line; it returns the hunk and
// how many lines it took. The counts in the header bound the hunk, so a
// row whose text looks like a header is still a row.
func parseHunk(lines []string) (Hunk, int, error) {
	var h Hunk
	header := lines[0]
	end := strings.Index(header[3:], " @@")
	if end < 0 {
		return h, 0, fmt.Errorf("hunk header %q", header)
	}
	ranges := strings.Fields(header[3 : 3+end])
	if len(ranges) != 2 {
		return h, 0, fmt.Errorf("hunk header %q", header)
	}
	var err error
	if h.OldStart, h.OldCount, err = hunkRange(ranges[0], '-'); err != nil {
		return h, 0, err
	}
	if h.NewStart, h.NewCount, err = hunkRange(ranges[1], '+'); err != nil {
		return h, 0, err
	}
	h.Context = strings.TrimSpace(header[3+end+3:])
	old, nw := h.OldStart, h.NewStart
	if h.OldCount == 0 {
		old++ // an empty side's start names the line before
	}
	if h.NewCount == 0 {
		nw++
	}
	leftOld, leftNew := h.OldCount, h.NewCount
	i := 1
	for ; i < len(lines) && (leftOld > 0 || leftNew > 0); i++ {
		l := lines[i]
		if strings.HasPrefix(l, `\`) {
			continue // "\ No newline at end of file"
		}
		if l == "" {
			l = " " // a blank context line some tools strip to nothing
		}
		r := Row{Kind: l[0], Text: l[1:]}
		switch r.Kind {
		case Context:
			r.Old, r.New = old, nw
			old, nw = old+1, nw+1
			leftOld, leftNew = leftOld-1, leftNew-1
		case Removed:
			r.Old = old
			old++
			leftOld--
		case Added:
			r.New = nw
			nw++
			leftNew--
		default:
			return h, 0, fmt.Errorf("row %q in hunk %q", l, header)
		}
		h.Rows = append(h.Rows, r)
	}
	for i < len(lines) && strings.HasPrefix(lines[i], `\`) {
		i++
	}
	if leftOld != 0 || leftNew != 0 {
		return h, 0, fmt.Errorf("hunk %q is short", header)
	}
	return h, i, nil
}

func hunkRange(s string, sign byte) (start, count int, err error) {
	if len(s) < 2 || s[0] != sign {
		return 0, 0, fmt.Errorf("hunk range %q", s)
	}
	a, b, ranged := strings.Cut(s[1:], ",")
	if start, err = strconv.Atoi(a); err != nil {
		return 0, 0, fmt.Errorf("hunk range %q", s)
	}
	count = 1
	if ranged {
		if count, err = strconv.Atoi(b); err != nil {
			return 0, 0, fmt.Errorf("hunk range %q", s)
		}
	}
	return start, count, nil
}

// Blob reads a blob's text as lines, without the final newline's empty
// line. A missing id or an empty file is no lines.
func Blob(dir, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	out, err := git.OutputLocal(dir, "cat-file", "blob", id)
	if err != nil {
		return nil, err
	}
	return SplitLines(out), nil
}

// MaxImageBytes bounds a blob the Diff page shows as a picture.
const MaxImageBytes = 16 << 20

// ErrTooBig refuses a blob over the size asked for.
var ErrTooBig = errors.New("rundiff: blob too large")

// BlobBytes reads blob id from dir's repository as it is stored,
// refusing one over limit bytes before reading it.
func BlobBytes(dir, id string, limit int64) ([]byte, error) {
	size, err := git.OutputLocal(dir, "cat-file", "-s", id)
	if err != nil {
		return nil, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(size), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("rundiff: size of %s: %w", id, err)
	}
	if n > limit {
		return nil, fmt.Errorf("%w: %s is %d bytes", ErrTooBig, id, n)
	}
	out, err := git.OutputLocal(dir, "cat-file", "blob", id)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

// SplitLines cuts text into lines the way a diff numbers them.
func SplitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// Dirty reports whether dir has the run branch checked out with changes
// that are not committed: the page says so in a line and shows commits
// only. A tree parked on another branch is not this run's work.
func Dirty(src Source) bool {
	ref, err := git.OutputLocal(src.Dir, "symbolic-ref", "-q", "HEAD")
	if err != nil || strings.TrimSpace(ref) != "refs/heads/"+src.Branch {
		return false
	}
	// No optional locks: a page polls this while the agent commits in the
	// same tree, and a status that refreshed the index would take its lock.
	out, err := git.OutputLocal(src.Dir, "--no-optional-locks", "status", "--porcelain")
	return err == nil && strings.TrimSpace(out) != ""
}
