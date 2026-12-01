// Package journal is the one write seam for domain records in the
// bureaucracy repository. A writer reads its targets with Read and records a
// change with Commit, both under the caller's repository lock.
//
// Commit is commit-first: it builds the new tree in an alternate index and
// commits it before touching the main index or the checkout, so a refused or
// rejected commit has changed nothing. Journal paths are byte-exact: a target
// whose checkout, index and HEAD disagree, or whose desired bytes Git would
// convert, is refused rather than reconciled.
package journal

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/refusal"
)

// Refusal reports a journal target that cannot be written as requested, or a
// paused Git operation (Path names its state file, such as MERGE_HEAD) that
// would take the commit in. It can also describe a conflicting path during
// post-commit publication.
type Refusal struct{ Path, Reason string }

func (r *Refusal) Error() string { return "journal: " + r.Path + ": " + r.Reason }

// ErrOutcomeUnknown means a commit may have landed. The intent is kept, files
// are preserved and later writers are blocked until recovery decides.
var ErrOutcomeUnknown = errors.New("journal: commit outcome requires reconciliation; files preserved")

// Change is one journal commit.
type Change struct {
	Message string            // full message, trailers included
	Files   map[string][]byte // desired bytes; nil deletes
	Moves   map[string]string // destination -> source, entry carried verbatim
}

// Result reports what Commit recorded. Changed is false when HEAD already
// held the change; Commit is then empty.
type Result struct {
	Commit  string
	Changed bool
}

// entry is one path's Git entry; an empty mode means absent.
type entry struct {
	Mode string
	OID  string
}

// target is one settled path: its HEAD entry, which the index and the
// checkout bytes are known to equal, and the checkout permission bits.
type target struct {
	entry
	perm fs.FileMode
	body []byte
}

func refuse(path, format string, args ...any) error {
	return refusal.Mark(targetError(path, format, args...))
}

func targetError(path, format string, args ...any) error {
	return &Refusal{Path: path, Reason: fmt.Sprintf(format, args...)}
}

// Read returns the committed bytes of a path, or a *Refusal when the path is
// not settled. Every byte a writer bases a decision on comes from here.
func Read(root, path string) (body []byte, exists bool, err error) {
	state, err := settle(root, []string{path}, nil)
	if err != nil {
		return nil, false, err
	}
	t := state[path]
	return t.body, t.Mode != "", nil
}

func validPath(path string) bool {
	if path == "" || !filepath.IsLocal(path) || filepath.Clean(path) != path || filepath.ToSlash(path) != path ||
		strings.HasPrefix(path, ".git/") || path == ".git" || strings.HasPrefix(path, ".moe/") {
		return false
	}
	// A name the checkout cannot hold would land a commit publish can
	// never finish.
	for name := range strings.SplitSeq(path, "/") {
		if len(name) > 255 {
			return false
		}
	}
	return true
}

// settle is step 1: each path is a regular file or absent in the checkout,
// has a plain stage-0 index entry, and its checkout bytes, index blob and HEAD
// blob are the same object with the same mode. It reads the checkout once.
// A path in links may also be a symlink: a move carries it verbatim.
func settle(root string, paths []string, links map[string]bool) (map[string]target, error) {
	for _, p := range paths {
		if !validPath(p) {
			return nil, refuse(p, "not a journal path")
		}
	}
	head, err := git.HEAD(root)
	if err != nil {
		return nil, err
	}
	index, err := indexEntries(root, paths)
	if err != nil {
		return nil, err
	}
	tree, err := treeEntries(root, head, paths)
	if err != nil {
		return nil, err
	}
	// With core.fileMode off Git ignores the checkout's executable bit, and
	// so does settling.
	fileMode, err := git.Output(root, "config", "--type=bool", "--default=true", "--get", "core.fileMode")
	if err != nil {
		return nil, err
	}
	trustMode := strings.TrimSpace(fileMode) == "true"
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer fsRoot.Close()
	out := make(map[string]target, len(paths))
	for _, p := range paths {
		if err := safeParents(root, p); err != nil {
			if _, blocked := err.(*Refusal); blocked {
				err = refusal.Mark(err)
			}
			return nil, err
		}
		t := target{entry: tree[p]}
		var exists bool
		info, err := fsRoot.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		case info.Mode()&fs.ModeSymlink != 0 && links[p]:
			link, err := fsRoot.Readlink(p)
			if err != nil {
				return nil, err
			}
			t.body, t.perm, exists = []byte(link), fs.ModeSymlink, true
		case !info.Mode().IsRegular():
			return nil, refuse(p, "not a regular file (%s)", info.Mode().Type())
		default:
			if t.body, t.perm, err = atomicfile.ReadRegularWithMode(fsRoot, p); err != nil {
				return nil, err
			}
			exists = true
		}
		ix, inIndex := index[p]
		if ix.unsettled != "" {
			return nil, refuse(p, "%s", ix.unsettled)
		}
		if t.Mode != "" && t.Mode != "100644" && t.Mode != "100755" && (t.Mode != "120000" || !links[p]) {
			return nil, refuse(p, "committed entry is not a regular file (mode %s)", t.Mode)
		}
		if (t.Mode != "") != inIndex || (inIndex && ix.entry != t.entry) {
			return nil, refuse(p, "staged change differs from HEAD")
		}
		if exists != inIndex {
			if exists {
				return nil, refuse(p, "untracked file in the checkout")
			}
			return nil, refuse(p, "committed file missing from the checkout")
		}
		if exists {
			if blobID(head, t.body) != t.OID {
				return nil, refuse(p, "uncommitted edit in the checkout")
			}
			if t.perm == fs.ModeSymlink {
				if t.Mode != "120000" {
					return nil, refuse(p, "checkout type differs from HEAD")
				}
			} else if t.Mode == "120000" || (trustMode && (t.perm&0o100 != 0) != (t.Mode == "100755")) {
				return nil, refuse(p, "checkout mode differs from HEAD")
			}
		}
		out[p] = t
	}
	return out, nil
}

type indexEntry struct {
	entry
	unsettled string
}

func literal(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = ":(literal)" + p
	}
	return out
}

// indexEntries reads the main index with -v so assume-unchanged (lowercase
// tag) and skip-worktree (S) entries are visible; neither is settled.
func indexEntries(root string, paths []string) (map[string]indexEntry, error) {
	out, err := git.Output(root, append([]string{"ls-files", "-s", "-v", "-z", "--"}, literal(paths)...)...)
	if err != nil {
		return nil, err
	}
	entries := map[string]indexEntry{}
	for rec := range strings.SplitSeq(out, "\x00") {
		if rec == "" {
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 {
			return nil, fmt.Errorf("journal: unexpected index record %q", rec)
		}
		e := indexEntry{entry: entry{Mode: f[1], OID: f[2]}}
		switch {
		case f[3] != "0":
			e.unsettled = "unmerged index entry"
		case f[0] == "S":
			e.unsettled = "skip-worktree index entry"
		case f[0] != "H":
			e.unsettled = "assume-unchanged index entry"
		}
		if prev, seen := entries[path]; seen && prev.unsettled == "" {
			e.unsettled = "unmerged index entry"
		}
		entries[path] = e
	}
	return entries, nil
}

func treeEntries(root, commit string, paths []string) (map[string]entry, error) {
	out, err := git.Output(root, append([]string{"ls-tree", "-z", commit, "--"}, literal(paths)...)...)
	if err != nil {
		return nil, err
	}
	entries := map[string]entry{}
	for rec := range strings.SplitSeq(out, "\x00") {
		if rec == "" {
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("journal: unexpected tree record %q", rec)
		}
		entries[path] = entry{Mode: f[0], OID: f[2]}
	}
	return entries, nil
}

// blobID is Git's raw (unfiltered) object id for body, in the repository's
// hash, which the length of any object id names.
func blobID(sample string, body []byte) string {
	var h hash.Hash = sha1.New()
	if len(sample) == 64 {
		h = sha256.New()
	}
	h.Write([]byte("blob " + strconv.Itoa(len(body)) + "\x00"))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// safeParents refuses a symlinked or non-directory ancestor before any read.
func safeParents(root, path string) error {
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(root, dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return targetError(path, "ancestor %s is not a directory", dir)
		}
	}
	return nil
}

// Commit records exactly this change as one commit and reports what landed.
// The caller holds the repository lock and has run recovery (repolock.With).
func Commit(root string, c Change) (Result, error) {
	if strings.TrimSpace(c.Message) == "" || len(c.Files)+len(c.Moves) == 0 {
		return Result{}, errors.New("journal: change needs a message and at least one path")
	}
	if err := Guard(root); err != nil {
		return Result{}, err
	}
	paths := changePaths(c)
	for dest, src := range c.Moves {
		if dest == src {
			return Result{}, refuse(dest, "moved onto itself")
		}
		if _, ok := c.Moves[src]; ok {
			return Result{}, refuse(src, "both moved and a move destination")
		}
		if body, ok := c.Files[src]; ok && body != nil {
			return Result{}, refuse(src, "both moved and rewritten")
		}
		if body, ok := c.Files[dest]; ok && body == nil {
			return Result{}, refuse(dest, "both a move destination and deleted")
		}
	}
	// Step 1.
	sources := map[string]bool{}
	for _, src := range c.Moves {
		sources[src] = true
	}
	state, err := settle(root, paths, sources)
	if err != nil {
		return Result{}, err
	}
	head, err := git.HEAD(root)
	if err != nil {
		return Result{}, err
	}
	// Steps 2 and 3: decide each path's after-entry and whether anything moves.
	in := intent{Version: intentVersion, Head: head}
	bodies := map[string][]byte{}
	changed := false
	for _, p := range paths {
		before := state[p]
		after, perm, body, err := desired(root, head, c, state, p)
		if err != nil {
			return Result{}, err
		}
		if body != nil {
			bodies[after.OID] = body
		}
		if after != before.entry {
			changed = true
		}
		in.Paths = append(in.Paths, intentPath{Path: p, Before: before.entry, After: after, Perm: perm})
	}
	if !changed {
		return Result{}, nil
	}
	if err := refusePaused(root); err != nil {
		return Result{}, err
	}
	// Step 4: build the tree from HEAD in an alternate index.
	altIndex, err := filepath.Abs(alternateIndexPath(root))
	if err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(filepath.Dir(altIndex), 0o700); err != nil {
		return Result{}, err
	}
	if err := removeAlternateIndex(root); err != nil {
		return Result{}, err
	}
	defer removeAlternateIndex(root)
	for oid, body := range bodies {
		got, err := git.OutputInput(root, body, "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return Result{}, err
		}
		if strings.TrimSpace(got) != oid {
			return Result{}, fmt.Errorf("journal: object store returned %s for %s", strings.TrimSpace(got), oid)
		}
	}
	// Seed from the main index so its stat data survives: read-tree --reset
	// still yields HEAD's tree exactly, but git commit's index refresh then
	// finds nothing to hash. Unseeded, it hashes every tracked file in the
	// checkout on every commit. --reset rather than -m, because the main index
	// may hold unmerged entries.
	if err := seedAlternateIndex(root, altIndex); err != nil {
		return Result{}, err
	}
	if _, err := git.WithIndex(root, altIndex, "read-tree", "--reset", head); err != nil {
		return Result{}, err
	}
	var adds, removes []string
	for _, p := range in.Paths {
		if p.After == p.Before {
			continue
		}
		if p.After.Mode == "" {
			removes = append(removes, p.Path)
		} else {
			adds = append(adds, "--cacheinfo", p.After.Mode+","+p.After.OID+","+p.Path)
		}
	}
	if len(adds) != 0 {
		if _, err := git.WithIndex(root, altIndex, append([]string{"update-index", "--add"}, adds...)...); err != nil {
			return Result{}, err
		}
	}
	if len(removes) != 0 {
		if _, err := git.WithIndex(root, altIndex, append([]string{"update-index", "--force-remove", "--"}, removes...)...); err != nil {
			return Result{}, err
		}
	}
	tree, err := git.WithIndex(root, altIndex, "write-tree")
	if err != nil {
		return Result{}, err
	}
	in.Tree = strings.TrimSpace(tree)
	// The digest is of the message as --cleanup=whitespace stores it. A "#"
	// line is content, not a comment: stripping it here but not in the
	// commit would make a landed commit read as someone else's.
	message, err := git.OutputInput(root, []byte(c.Message), "stripspace")
	if err != nil {
		return Result{}, err
	}
	in.Message = digest(message)
	// Step 5.
	if err := writeIntent(root, in); err != nil {
		return Result{}, err
	}
	// Step 6.
	_, commitErr := git.WithIndex(root, altIndex, "commit", "-q", "--cleanup=whitespace", "-m", c.Message)
	// Step 7: HEAD, not Git's exit status, decides the outcome.
	commit, landed, err := confirm(root, in)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrOutcomeUnknown, errors.Join(commitErr, err))
	}
	if !landed {
		if err := removeIntent(root); err != nil {
			return Result{}, errors.Join(commitErr, err)
		}
		if commitErr == nil {
			commitErr = errors.New("journal: git commit reported success but HEAD did not move")
		}
		return Result{}, fmt.Errorf("journal: commit failed, nothing recorded: %w", commitErr)
	}
	res := Result{Commit: commit, Changed: true}
	// Step 8. A landed commit is the outcome; a failed publish is finished by
	// the next lock acquisition, and the intent blocks writers until then.
	if err := publish(root, in, bodies); err != nil {
		fmt.Fprintf(os.Stderr, "moe: journal: committed %s but updating the checkout failed (the next journal write finishes it): %v\n", git.ShortSHA(commit), err)
		return res, nil
	}
	if err := removeIntent(root); err != nil {
		fmt.Fprintf(os.Stderr, "moe: journal: committed %s but clearing its intent failed: %v\n", git.ShortSHA(commit), err)
	}
	return res, nil
}

// seedAlternateIndex copies the main index, if there is one, to altIndex.
func seedAlternateIndex(root, altIndex string) error {
	main, err := git.Output(root, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return err
	}
	body, err := os.ReadFile(strings.TrimSpace(main))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(altIndex, body, 0o600)
}

func changePaths(c Change) []string {
	seen := map[string]bool{}
	for p := range c.Files {
		seen[p] = true
	}
	for dest, src := range c.Moves {
		seen[dest], seen[src] = true, true
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// desired returns path's after-entry and checkout permission bits (zero for a
// new file, which is created 0644 under the umask), with the body to store.
func desired(root, head string, c Change, state map[string]target, p string) (entry, fs.FileMode, []byte, error) {
	before := state[p]
	if src, moved := c.Moves[p]; moved {
		from := state[src]
		if from.Mode == "" {
			return entry{}, 0, nil, refuse(src, "move source does not exist")
		}
		if before.Mode != "" {
			return entry{}, 0, nil, refuse(p, "move destination already exists")
		}
		if body, ok := c.Files[p]; ok {
			if from.Mode == "120000" {
				return entry{}, 0, nil, refuse(src, "a symlink cannot be moved with new contents")
			}
			if err := refuseConversion(root, p, body); err != nil {
				return entry{}, 0, nil, err
			}
			return entry{Mode: from.Mode, OID: blobID(head, body)}, from.perm, body, nil
		}
		return from.entry, from.perm, nil, nil
	}
	if _, isSource := sourceOf(c, p); isSource {
		return entry{}, 0, nil, nil
	}
	body := c.Files[p]
	if body == nil {
		return entry{}, 0, nil, nil
	}
	if err := refuseConversion(root, p, body); err != nil {
		return entry{}, 0, nil, err
	}
	if before.Mode == "" {
		return entry{Mode: "100644", OID: blobID(head, body)}, 0, body, nil
	}
	return entry{Mode: before.Mode, OID: blobID(head, body)}, before.perm, body, nil
}

func sourceOf(c Change, p string) (string, bool) {
	for dest, src := range c.Moves {
		if src == p {
			return dest, true
		}
	}
	return "", false
}

// refuseConversion is step 2: the id Git would store through the path's
// attributes and config must equal the raw id.
func refuseConversion(root, path string, body []byte) error {
	filtered, err := git.OutputInput(root, body, "hash-object", "--path="+path, "--stdin")
	if err != nil {
		return err
	}
	raw, err := git.OutputInput(root, body, "hash-object", "--no-filters", "--stdin")
	if err != nil {
		return err
	}
	if strings.TrimSpace(filtered) != strings.TrimSpace(raw) {
		return refuse(path, "Git would convert these bytes (attributes or core.autocrlf); journal paths are byte-exact")
	}
	return nil
}

func digest(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
}

// pausedOps are the Git state paths under which porcelain git commit joins
// the paused operation instead of making an ordinary commit: it concludes a
// merge, pick or revert without its content, or lands on a rebase's detached
// HEAD, which the rebase's abort then discards. Bisect is absent because
// commit is ordinary there.
var pausedOps = []struct{ name, reason string }{
	{"MERGE_HEAD", "a paused merge would absorb this commit; finish or abort it (git merge --continue or --abort), then retry"},
	{"CHERRY_PICK_HEAD", "a paused cherry-pick would absorb this commit; finish or abort it (git cherry-pick --continue or --abort), then retry"},
	{"REVERT_HEAD", "a paused revert would absorb this commit; finish or abort it (git revert --continue or --abort), then retry"},
	{"rebase-merge", "a paused rebase would carry this commit off the branch; finish or abort it (git rebase --continue or --abort), then retry"},
	{"rebase-apply", "a paused rebase would carry this commit off the branch; finish or abort it (git rebase --continue or --abort), then retry"},
}

// refusePaused refuses while any paused operation's state path exists. It
// runs before the first write, so its refusal leaves nothing behind. A probe
// failure is returned as is: neither a refusal nor a pass.
func refusePaused(root string) error {
	args := []string{"rev-parse", "--path-format=absolute"}
	for _, op := range pausedOps {
		args = append(args, "--git-path", op.name)
	}
	out, err := git.Output(root, args...)
	if err != nil {
		return err
	}
	paths := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(paths) != len(pausedOps) {
		return fmt.Errorf("journal: git rev-parse returned %d paths for %d state names", len(paths), len(pausedOps))
	}
	for i, op := range pausedOps {
		_, err := os.Lstat(paths[i])
		if err == nil {
			return refuse(op.name, "%s", op.reason)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// confirm reads HEAD after a commit attempt. Unchanged means not landed; a
// child of the intent's head with its tree and message means landed; anything
// else is an error the caller reports as ErrOutcomeUnknown.
func confirm(root string, in intent) (string, bool, error) {
	now, err := git.HEAD(root)
	if err != nil {
		return "", false, err
	}
	if now == in.Head {
		return "", false, nil
	}
	out, err := git.Output(root, "show", "-s", "--format=%P%x00%T%x00%B", now)
	if err != nil {
		return "", false, err
	}
	f := strings.SplitN(out, "\x00", 3)
	if len(f) != 3 || f[0] != in.Head || f[1] != in.Tree || digest(strings.TrimRight(f[2], "\n")+"\n") != in.Message {
		return "", false, fmt.Errorf("HEAD %s is not the intended commit", git.ShortSHA(now))
	}
	return now, true, nil
}

// publish is step 8: bring the main index and the checkout to each path's
// after-entry. It is idempotent: a path already at its after-state is left
// alone, a path at neither its before- nor after-state is refused.
func publish(root string, in intent, bodies map[string][]byte) error {
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer fsRoot.Close()
	index, err := indexEntries(root, in.pathNames())
	if err != nil {
		return err
	}
	type step struct {
		intentPath
		writeFile, writeIndex bool
	}
	var steps []step
	for _, p := range in.Paths {
		if p.Before == p.After {
			continue
		}
		if err := safeParents(root, p.Path); err != nil {
			return err
		}
		cur, err := checkoutEntry(fsRoot, in.Head, p.Path)
		if err != nil {
			return err
		}
		ix := index[p.Path].entry
		if index[p.Path].unsettled != "" {
			return targetError(p.Path, "%s after commit", index[p.Path].unsettled)
		}
		atAfter := func(e entry) bool { return e.OID == p.After.OID && (e.Mode == "") == (p.After.Mode == "") }
		atBefore := func(e entry) bool { return e.OID == p.Before.OID && (e.Mode == "") == (p.Before.Mode == "") }
		if !atAfter(cur) && !atBefore(cur) {
			return targetError(p.Path, "checkout changed since the commit; files preserved")
		}
		if ix != p.After && ix != p.Before {
			return targetError(p.Path, "index changed since the commit; files preserved")
		}
		steps = append(steps, step{p, !atAfter(cur), ix != p.After})
	}
	// Destinations before sources, so a failure part-way never leaves a
	// moved file in neither place.
	sort.SliceStable(steps, func(i, j int) bool {
		return steps[i].After.Mode != "" && steps[j].After.Mode == ""
	})
	var adds, removes []string
	for _, s := range steps {
		if s.writeIndex {
			if s.After.Mode == "" {
				removes = append(removes, s.Path)
			} else {
				adds = append(adds, "--cacheinfo", s.After.Mode+","+s.After.OID+","+s.Path)
			}
		}
		if !s.writeFile {
			continue
		}
		if s.After.Mode == "" {
			if err := removeAndPrune(root, s.Path); err != nil {
				return err
			}
			continue
		}
		body, ok := bodies[s.After.OID]
		if !ok {
			out, err := git.Output(root, "cat-file", "blob", s.After.OID)
			if err != nil {
				return err
			}
			body = []byte(out)
		}
		if err := writeCheckout(root, s.Path, body, s.After.Mode, s.Perm); err != nil {
			return err
		}
	}
	if len(adds) != 0 {
		if err := git.Run(root, append([]string{"update-index", "--add"}, adds...)...); err != nil {
			return err
		}
	}
	if len(removes) != 0 {
		if err := git.Run(root, append([]string{"update-index", "--force-remove", "--"}, removes...)...); err != nil {
			return err
		}
	}
	// Entries placed by --cacheinfo carry no stat data; refresh so plumbing
	// that does not refresh (diff-files) sees the checkout as clean.
	_ = git.Run(root, "update-index", "-q", "--refresh")
	return nil
}

// checkoutEntry identifies the checkout file at path by raw object id.
// Mode is "100644", "100755", "120000" or "" when absent.
func checkoutEntry(fsRoot *os.Root, sample, path string) (entry, error) {
	info, err := fsRoot.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return entry{}, nil
	}
	if err != nil {
		return entry{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		link, err := fsRoot.Readlink(path)
		return entry{Mode: "120000", OID: blobID(sample, []byte(link))}, err
	}
	body, perm, err := atomicfile.ReadRegularWithMode(fsRoot, path)
	if err != nil {
		return entry{}, targetError(path, "%v", err)
	}
	mode := "100644"
	if perm&0o100 != 0 {
		mode = "100755"
	}
	return entry{Mode: mode, OID: blobID(sample, body)}, nil
}

func tempPath(root, path string) string {
	return filepath.Join(root, filepath.Dir(path), "."+filepath.Base(path)+".moe-journal")
}

func writeCheckout(root, path string, body []byte, mode string, perm fs.FileMode) error {
	abs := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	tmp := tempPath(root, path)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if mode == "120000" {
		if err := os.Symlink(string(body), tmp); err != nil {
			return err
		}
	} else {
		create := fs.FileMode(0o644)
		if mode == "100755" {
			create = 0o755
		}
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, create)
		if err != nil {
			return err
		}
		_, werr := f.Write(body)
		if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
			os.Remove(tmp)
			return err
		}
		if perm != 0 {
			if err := os.Chmod(tmp, perm); err != nil {
				os.Remove(tmp)
				return err
			}
		}
	}
	if err := os.Rename(tmp, abs); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(abs))
}

// removeAndPrune deletes path and every ancestor directory it left empty.
func removeAndPrune(root, path string) error {
	if err := os.Remove(filepath.Join(root, path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || len(entries) != 0 {
			return syncDir(filepath.Join(root, dir))
		}
		if err := os.Remove(filepath.Join(root, dir)); err != nil {
			return err
		}
	}
	return syncDir(root)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
