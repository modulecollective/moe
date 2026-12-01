package actionorigin

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/trailers"
)

// A pending effect is a rollback receipt, never permission to repeat an action.
// All entry points require the caller's existing repository lock. The ordinary
// writer still owns validation, semantics, commit prose and origin trailers.
type pendingEffect struct {
	Version        int
	Head           string
	Bound          trailers.Block
	Owned          string
	CreatedDirs    []string `json:",omitempty"`
	AlternateIndex bool     `json:",omitempty"`
	Files          []effectFile
}
type effectFile struct {
	Path    string
	Before  []byte
	Existed bool
	Mode    fs.FileMode
	Index   string
	After   []byte
	// Git can normalize the working bytes before creating the blob.
	AfterBlob string `json:",omitempty"`
	// Moved files retain both the checkout mode and the original index mode.
	AfterMode    fs.FileMode `json:",omitempty"`
	AfterGitMode string      `json:",omitempty"`
	// A tracked replacement reuses the before-image modes. Older receipts
	// omit this field and keep their original publication mode.
	PreserveMode bool `json:",omitempty"`
	Delete       bool `json:",omitempty"`
}

func pendingPath(root string) string {
	return filepath.Join(root, ".moe", "conversation", "effect.json")
}
func alternateIndexPath(root string) string {
	return filepath.Join(filepath.Dir(pendingPath(root)), "effect-index")
}
func effectTemp(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".moe-effect")
}

// Guard prevents a writer that already read mutable state from consuming an
// interrupted effect. Recovery belongs before that read, under the short lock.
func Guard(root string) error {
	_, err := os.Stat(pendingPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("conversation action: unfinished journal write requires recovery before mutation")
}

func syncDirs(root, leaf string) error {
	var err error
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	leaf, err = filepath.Abs(leaf)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, leaf)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return errors.New("conversation action: directory outside repository")
	}
	for dir := leaf; ; dir = filepath.Dir(dir) {
		f, err := os.Open(dir)
		if errors.Is(err, os.ErrNotExist) && dir != root {
			continue
		}
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
		if dir == root {
			return nil
		}
	}
}

func validRunEffectPath(path string) bool {
	p := strings.Split(filepath.ToSlash(path), "/")
	if len(p) < 5 || p[0] != "projects" || !token.MatchString(p[1]) || p[2] != "runs" || !token.MatchString(p[3]) {
		return false
	}
	if len(p) == 5 {
		return p[4] == "run.json" || p[4] == "inputs.json"
	}
	return len(p) == 7 && p[4] == "documents" && token.MatchString(p[5]) && p[6] == "content.md"
}

// effectMatches restricts each persisted rollback to its exact domain files.
func effectMayDelete(bound trailers.Block, path string) bool {
	if strings.HasPrefix(bound.ConversationTarget, "chore/") {
		return true
	}
	parts := strings.Split(bound.ConversationTarget, "/")
	return len(parts) == 4 && parts[0] == "idea-move" && strings.HasPrefix(path, "projects/"+parts[1]+"/runs/"+parts[3]+"/")
}

func effectMatches(bound trailers.Block, path string) bool {
	parts := strings.Split(bound.ConversationTarget, "/")
	if len(parts) == 2 && parts[0] == "lore" && token.MatchString(parts[1]) {
		return path == "lore/"+parts[1]+".md"
	}
	if len(parts) == 3 && parts[0] == "knowledge" && token.MatchString(parts[1]) && token.MatchString(parts[2]) {
		base := "projects/" + parts[1] + "/knowledge/"
		return path == base+"index.md" || path == base+"topics/"+parts[2]+".md"
	}
	if len(parts) == 3 && parts[0] == "chore" && token.MatchString(parts[1]) && token.MatchString(parts[2]) {
		base := "projects/" + parts[1] + "/chores/" + parts[2] + "/"
		return path == base+"chore.json" || path == base+"prompt.md"
	}
	if len(parts) == 4 && parts[0] == "idea-move" && token.MatchString(parts[1]) && token.MatchString(parts[2]) &&
		token.MatchString(parts[3]) && parts[1] != parts[2] && bound.Project == parts[2] && bound.Run == parts[3] &&
		utf8.ValidString(path) && filepath.IsLocal(path) && filepath.Clean(path) == path {
		return strings.HasPrefix(path, "projects/"+parts[1]+"/runs/"+parts[3]+"/") ||
			strings.HasPrefix(path, "projects/"+parts[2]+"/runs/"+parts[3]+"/")
	}
	return bound.ConversationTarget == "" && validRunEffectPath(path) &&
		strings.HasPrefix(path, filepath.Join("projects", bound.Project, "runs", bound.Run)+"/")
}

// Write publishes only selected origin-bearing domain files. A new run supplies
// its absent directory as owned; existing note/answer/promotion writes pass "".
// A durable before-image precedes both directory acquisition and publication.
func Write(root string, bound trailers.Block, files map[string][]byte, owned, message string) error {
	return write(root, bound, files, nil, owned, message)
}

// WriteIdeaMove relocates the existing tracked entries, as git mv does.
// Only the revised metadata is staged from new content.
func WriteIdeaMove(root string, bound trailers.Block, source, destination string, paths []string, metadata []byte, message string) error {
	files := make(map[string][]byte, 2*len(paths))
	moves := make(map[string]string, len(paths))
	for _, path := range paths {
		suffix, ok := strings.CutPrefix(path, source+"/")
		if !ok || !filepath.IsLocal(suffix) || filepath.Clean(suffix) != suffix {
			return fmt.Errorf("invalid idea path: %q", path)
		}
		dest := filepath.Join(destination, suffix)
		moves[dest] = path
		files[path] = nil
		files[dest] = []byte{}
		if suffix == "run.json" {
			files[dest] = metadata
		}
	}
	return write(root, bound, files, moves, "", message)
}

func write(root string, bound trailers.Block, files map[string][]byte, moves map[string]string, owned, message string) (err error) {
	if bound.ConversationAction == "" || len(files) == 0 {
		return errors.New("conversation action: missing effect identity or files")
	}
	if err := Guard(root); err != nil {
		return err
	}
	head, err := git.HEAD(root)
	if err != nil {
		return err
	}
	p := pendingEffect{Version: 1, Head: head, Bound: bound, Owned: owned, AlternateIndex: true}
	index, err := filepath.Abs(alternateIndexPath(root))
	if err != nil {
		return err
	}
	for _, name := range []string{index, index + ".lock"} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("conversation action: temporary index path occupied: %s", name)
		}
	}
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer fsRoot.Close()
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	created := map[string]bool{}
	for _, path := range paths {
		if !effectMatches(bound, path) {
			return fmt.Errorf("conversation action: invalid effect path %s", path)
		}
		if err := safeParents(root, path); err != nil {
			return err
		}
		if owned == "" && files[path] != nil {
			for dir := filepath.Dir(path); dir != "." && !created[dir]; dir = filepath.Dir(dir) {
				if _, err := os.Lstat(filepath.Join(root, dir)); !errors.Is(err, os.ErrNotExist) {
					if err != nil {
						return err
					}
					break
				}
				created[dir] = true
				p.CreatedDirs = append(p.CreatedDirs, dir)
			}
		}
		f := effectFile{Path: path, After: files[path], Delete: files[path] == nil && effectMayDelete(bound, path)}
		var e error
		f.Before, f.Mode, e = readEffectFile(fsRoot, path, f.allowsSymlink(bound))
		f.Existed = e == nil
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		f.Index, e = readIndex(root, "", path)
		if e != nil {
			return e
		}
		if err := validateIndex(f.Index, path, f.allowsSymlink(bound)); err != nil {
			return err
		}
		f.PreserveMode = f.Existed && f.Index != "" && !f.Delete
		if _, e = os.Lstat(filepath.Join(root, effectTemp(path))); !errors.Is(e, os.ErrNotExist) {
			return fmt.Errorf("conversation action: temporary path occupied: %s", effectTemp(path))
		}
		p.Files = append(p.Files, f)
	}
	if len(moves) != 0 {
		sources := make(map[string]effectFile, len(moves))
		for _, f := range p.Files {
			if f.Delete {
				sources[f.Path] = f
			}
		}
		for i := range p.Files {
			f := &p.Files[i]
			if source, ok := moves[f.Path]; ok {
				old := sources[source]
				entry := entryFields(old.Index, source)
				if !old.Existed || len(entry) != 3 || f.Existed || f.Index != "" {
					return fmt.Errorf("conversation action: cannot move index entry %s to %s", source, f.Path)
				}
				f.AfterMode, f.AfterGitMode = old.Mode, entry[0]
				if !f.isMovedMetadata(bound) {
					f.After, f.AfterBlob = old.Before, entry[1]
				}
			}
		}
	}
	if err := p.validate(); err != nil {
		return err
	}
	if owned != "" {
		if _, e := os.Lstat(filepath.Join(root, owned)); !errors.Is(e, os.ErrNotExist) {
			return fmt.Errorf("conversation action: new run directory occupied: %s", owned)
		}
		entries, e := git.Output(root, "ls-files", "--", owned)
		if e != nil {
			return e
		}
		if entries != "" {
			return errors.New("conversation action: new run index occupied")
		}
	}
	if err = persistEffect(root, p); err != nil {
		return err
	}
	// Recovery also runs after an ordinary failure. A lost Git acknowledgement
	// recognizes the receipt; it can never roll committed bytes backwards.
	defer func() {
		if err != nil {
			_, found, lookupErr := Find(root, bound)
			if found || lookupErr != nil {
				err = fmt.Errorf("conversation action: commit outcome requires reconciliation; files preserved: %w", errors.Join(err, lookupErr))
			}
		}
		_, recoveryErr := Recover(root)
		err = errors.Join(err, recoveryErr)
	}()
	for _, f := range p.Files {
		if err = publishEffect(root, f); err != nil {
			return err
		}
	}
	// Start at HEAD so the commit contains only this effect. Stage changed
	// contents against the published attributes and copy moved index entries
	// verbatim. Seal the resulting blobs before committing this index.
	if _, err = git.WithIndex(root, index, "read-tree", p.Head); err != nil {
		return err
	}
	args := []string{"add", "-A"}
	if strings.HasPrefix(bound.ConversationTarget, "idea-move/") {
		// The destination metadata can be ignored just like any tracked attachment.
		args = append(args, "--force")
	}
	args = append(args, "--")
	for _, f := range p.Files {
		if f.AfterBlob == "" {
			args = append(args, ":(literal)"+f.Path)
		} else if _, err = git.WithIndex(root, index, "update-index", "--add", "--cacheinfo", f.AfterGitMode+","+f.AfterBlob+","+f.Path); err != nil {
			return err
		}
	}
	if _, err = git.WithIndex(root, index, args...); err != nil {
		return err
	}
	for i, f := range p.Files {
		staged, e := readIndex(root, index, f.Path)
		if e != nil {
			return e
		}
		fields := entryFields(staged, f.Path)
		if f.Delete && staged == "" {
			continue
		}
		if f.Delete || len(fields) != 3 || fields[2] != "0" {
			return fmt.Errorf("conversation action: unexpected staged entry for %s", f.Path)
		}
		if mode := f.gitMode(); fields[0] != mode {
			if !(f.PreserveMode || f.isMovedMetadata(bound)) || !validEffectGitMode(fields[0], false) {
				return fmt.Errorf("conversation action: unexpected staged mode for %s", f.Path)
			}
			// Git can derive an executable bit from the checkout. A content
			// replacement carries the tracked mode independently.
			if _, err := git.WithIndex(root, index, "update-index", "--cacheinfo", mode+","+fields[1]+","+f.Path); err != nil {
				return err
			}
		}
		p.Files[i].AfterBlob = fields[1]
	}
	if err = persistEffect(root, p); err != nil {
		return err
	}
	_, err = git.WithIndex(root, index, "commit", "-m", message)
	return err
}

func persistEffect(root string, p pendingEffect) error {
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	path := pendingPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := atomicfile.Write(path, body, 0600); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return syncDirs(root, filepath.Dir(path))
}

func readIndex(root, alternate, path string) (string, error) {
	args := []string{"ls-files", "-s", "-z", "--", ":(literal)" + path}
	var output string
	var err error
	if alternate == "" {
		output, err = git.Output(root, args...)
	} else {
		output, err = git.WithIndex(root, alternate, args...)
	}
	return entryRecord(output), err
}

// Older receipts store the trailing LF from ls-files. Use that framing with
// the literal path supplied by Git's NUL-delimited output.
func entryRecord(output string) string {
	if output == "" {
		return ""
	}
	return strings.TrimSuffix(output, "\x00") + "\n"
}

func entryFields(record, path string) []string {
	meta, name, ok := strings.Cut(strings.TrimSuffix(record, "\n"), "\t")
	if !ok || name != path || strings.ContainsRune(record, 0) {
		return nil
	}
	return strings.Fields(meta)
}

func validateIndex(index, path string, symlink bool) error {
	f := entryFields(index, path)
	if index != "" && (len(f) != 3 || !validEffectGitMode(f[0], symlink) || f[2] != "0") {
		return fmt.Errorf("conversation action: invalid index for %s", path)
	}
	return nil
}
func validEffectGitMode(mode string, symlink bool) bool {
	return mode == "100644" || mode == "100755" || (symlink && mode == "120000")
}

func (f effectFile) isMovedMetadata(bound trailers.Block) bool {
	return strings.HasPrefix(bound.ConversationTarget, "idea-move/") &&
		f.Path == filepath.Join("projects", bound.Project, "runs", bound.Run, "run.json")
}

func (f effectFile) allowsSymlink(bound trailers.Block) bool {
	parts := strings.Split(bound.ConversationTarget, "/")
	if len(parts) != 4 || parts[0] != "idea-move" {
		return false
	}
	metadata := "/runs/" + parts[3] + "/run.json"
	return f.Path != "projects/"+parts[1]+metadata && f.Path != "projects/"+parts[2]+metadata
}

func (f effectFile) gitMode() string {
	if f.AfterGitMode != "" {
		return f.AfterGitMode
	}
	if f.PreserveMode {
		mode, _, _ := strings.Cut(f.Index, " ")
		return mode
	}
	return "100644"
}

func (f effectFile) checkoutMode() fs.FileMode {
	if f.AfterGitMode != "" {
		return f.AfterMode
	}
	if f.PreserveMode {
		return f.Mode
	}
	return 0644
}

func (p pendingEffect) validate() error {
	if p.Version != 1 || p.Head == "" || len(p.Files) == 0 || p.Bound.ConversationAction == "" {
		return errors.New("conversation action: invalid recovery receipt")
	}

	action := strings.Split(p.Bound.ConversationAction, "/")
	oid, e := hex.DecodeString(p.Head)
	digest, de := hex.DecodeString(p.Bound.ConversationArguments)
	if e != nil || (len(oid) != 20 && len(oid) != 32) || de != nil || len(digest) != 32 || len(action) != 2 || action[0] != p.Bound.ConversationTurn || !token.MatchString(action[1]) || !token.MatchString(p.Bound.Conversation) || !token.MatchString(p.Bound.ConversationTurn) || !token.MatchString(p.Bound.ConversationMessage) {
		return errors.New("conversation action: malformed recovery identity")
	}
	if p.Bound.ConversationTarget == "" && (!token.MatchString(p.Bound.Project) || !token.MatchString(p.Bound.Run)) {
		return errors.New("conversation action: missing run effect identity")
	}
	scope := filepath.Join("projects", p.Bound.Project, "runs", p.Bound.Run)
	if p.Owned != "" && (p.Bound.ConversationTarget != "" || p.Owned != scope) {
		return errors.New("conversation action: invalid owned directory")
	}
	seen := map[string]bool{}
	for _, f := range p.Files {
		if !effectMatches(p.Bound, f.Path) || seen[f.Path] {
			return errors.New("conversation action: invalid recovery paths")
		}
		seen[f.Path] = true
		if f.Mode != f.Mode.Perm() && (f.Mode != fs.ModeSymlink || !f.allowsSymlink(p.Bound)) {
			return errors.New("conversation action: invalid before-image mode")
		}
		if f.AfterGitMode != "" {
			if f.isMovedMetadata(p.Bound) {
				// A metadata destination has no blob until git add filters the rewrite.
				if !validEffectGitMode(f.AfterGitMode, false) || f.AfterMode != f.AfterMode.Perm() {
					return errors.New("conversation action: invalid moved metadata mode")
				}
			} else if !f.allowsSymlink(p.Bound) || effectMayDelete(p.Bound, f.Path) || f.AfterBlob == "" ||
				!validEffectGitMode(f.AfterGitMode, true) ||
				(f.AfterMode != fs.ModeSymlink && f.AfterMode != f.AfterMode.Perm()) {
				return errors.New("conversation action: invalid moved file mode")
			}
		}
		if f.AfterBlob != "" {
			oid, err := hex.DecodeString(f.AfterBlob)
			if err != nil || len(oid)*2 != len(p.Head) || f.Delete {
				return errors.New("conversation action: invalid recovery blob")
			}
		}
		if f.Delete && (!f.Existed || f.Index == "" || !effectMayDelete(p.Bound, f.Path)) {
			return errors.New("conversation action: invalid removal receipt")
		}
		if err := validateIndex(f.Index, f.Path, f.allowsSymlink(p.Bound)); err != nil {
			return err
		}
		if f.PreserveMode && (!f.Existed || f.Index == "" || f.Delete || f.AfterGitMode != "" || f.Mode == fs.ModeSymlink) {
			return errors.New("conversation action: invalid preserved file mode")
		}
		if p.Owned != "" && (f.Existed || f.Index != "") {
			return errors.New("conversation action: owned path was not empty")
		}
	}
	for _, dir := range p.CreatedDirs {
		if p.Owned != "" || !filepath.IsLocal(dir) || dir == "." || filepath.Clean(dir) != dir ||
			!slices.ContainsFunc(p.Files, func(f effectFile) bool {
				return !f.Delete && strings.HasPrefix(f.Path, dir+string(filepath.Separator))
			}) {
			return errors.New("conversation action: invalid created directory")
		}
	}
	return nil
}

func (f effectFile) matchesBlob(root, oid string) (bool, error) {
	if f.AfterBlob != "" {
		return oid == f.AfterBlob, nil
	}
	// Older pending records describe the working bytes alone.
	body, err := git.Output(root, "cat-file", "blob", oid)
	return bytes.Equal([]byte(body), f.After), err
}

// Recover rolls back an uncommitted effect, or recognizes its ordinary receipt.
// It preflights every path and index before changing any. The returned directory
// identifies a rolled-back creation so an already-loaded candidate cannot start.
func Recover(root string) (removed string, err error) {
	body, err := os.ReadFile(pendingPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var p pendingEffect
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err = d.Decode(&p); err != nil {
		return "", err
	}
	if d.Decode(new(any)) != io.EOF {
		return "", errors.New("conversation action: trailing recovery data")
	}
	if err = p.validate(); err != nil {
		return "", err
	}
	_, committed, err := Find(root, p.Bound)
	if err != nil {
		return "", err
	}
	head, err := git.HEAD(root)
	if err != nil {
		return "", err
	}
	if !committed && head != p.Head {
		return "", errors.New("conversation action: journal advanced without effect receipt; files preserved")
	}
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer fsRoot.Close()
	desiredIndex := make([]string, len(p.Files))
	currentIndex := make([]string, len(p.Files))
	for i, f := range p.Files {
		if err := safeParents(root, f.Path); err != nil {
			return "", err
		}
		current, mode, e := readEffectFile(fsRoot, f.Path, f.allowsSymlink(p.Bound))
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return "", e
		}
		exists := e == nil
		after := (f.Delete && !exists) || (!f.Delete && exists && mode == f.checkoutMode() && bytes.Equal(current, f.After))
		before := exists == f.Existed && mode == f.Mode && bytes.Equal(current, f.Before)
		if !after && !before {
			return "", fmt.Errorf("conversation action: effect path changed: %s", f.Path)
		}
		index, e := readIndex(root, "", f.Path)
		if e != nil {
			return "", e
		}
		currentIndex[i] = index
		if index != f.Index && !(f.Delete && index == "") {
			fields := entryFields(index, f.Path)
			if len(fields) != 3 || fields[0] != f.gitMode() || fields[2] != "0" {
				return "", fmt.Errorf("conversation action: effect index changed: %s", f.Path)
			}
			matches, e := f.matchesBlob(root, fields[1])
			if e != nil {
				return "", e
			}
			if f.Delete || !matches {
				return "", fmt.Errorf("conversation action: effect index changed: %s", f.Path)
			}
		}
		tmp, tmpMode, e := readEffectFile(fsRoot, effectTemp(f.Path), f.allowsSymlink(p.Bound))
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return "", e
		}
		if e == nil && !matchesTemp(tmp, tmpMode, f.After, f.checkoutMode()) && !matchesTemp(tmp, tmpMode, f.Before, f.Mode) {
			return "", fmt.Errorf("conversation action: temporary file changed: %s", f.Path)
		}
		desiredIndex[i] = f.Index
		if committed {
			entry, err := git.Output(root, "ls-tree", "-z", head, "--", ":(literal)"+f.Path)
			if err != nil {
				return "", err
			}
			if f.Delete {
				if entry != "" {
					return "", fmt.Errorf("conversation action: removed effect subsequently recreated: %s", f.Path)
				}
				desiredIndex[i] = ""
				continue
			}
			fields := entryFields(entryRecord(entry), f.Path)
			if len(fields) != 3 || fields[0] != f.gitMode() || fields[1] != "blob" {
				return "", fmt.Errorf("conversation action: invalid committed effect entry: %s", f.Path)
			}
			matches, e := f.matchesBlob(root, fields[2])
			if e != nil {
				return "", e
			}
			if !matches {
				return "", fmt.Errorf("conversation action: committed effect subsequently changed: %s", f.Path)
			}
			desiredIndex[i] = fields[0] + " " + fields[2] + " 0\t" + f.Path + "\n"
		}
	}
	if p.Owned != "" {
		allowed := map[string]bool{p.Owned: true}
		for _, f := range p.Files {
			allowed[f.Path], allowed[effectTemp(f.Path)] = true, true
			for dir := filepath.Dir(f.Path); strings.HasPrefix(dir, p.Owned+"/"); dir = filepath.Dir(dir) {
				allowed[dir] = true
			}
		}
		e := filepath.WalkDir(filepath.Join(root, p.Owned), func(path string, d fs.DirEntry, e error) error {
			if errors.Is(e, os.ErrNotExist) && path == filepath.Join(root, p.Owned) {
				return nil
			}
			if e != nil {
				return e
			}
			rel, e := filepath.Rel(root, path)
			if e != nil {
				return e
			}
			if !allowed[rel] || (d.Type()&os.ModeSymlink) != 0 {
				return fmt.Errorf("conversation action: owned directory changed: %s", rel)
			}
			return nil
		})
		if e != nil {
			return "", e
		}
	}
	for i, f := range p.Files {
		if e := os.Remove(filepath.Join(root, effectTemp(f.Path))); e != nil && !errors.Is(e, os.ErrNotExist) {
			return "", e
		}
		if committed {
			if err = publishEffect(root, f); err != nil {
				return "", err
			}
		} else if f.Existed {
			if err = publish(root, f.Path, f.Before, f.Mode); err != nil {
				return "", err
			}
		} else if e := os.Remove(filepath.Join(root, f.Path)); e != nil && !errors.Is(e, os.ErrNotExist) {
			return "", e
		}
		index := desiredIndex[i]
		if index == currentIndex[i] {
			continue
		}
		if index == "" {
			err = git.Run(root, "update-index", "--force-remove", "--", f.Path)
		} else {
			fields := entryFields(index, f.Path)
			err = git.Run(root, "update-index", "--add", "--cacheinfo", fields[0]+","+fields[1]+","+f.Path)
		}
		if err != nil {
			return "", err
		}
	}
	if !committed && p.Owned != "" {
		dirs := []string{}
		err = filepath.WalkDir(filepath.Join(root, p.Owned), func(path string, d fs.DirEntry, e error) error {
			if errors.Is(e, os.ErrNotExist) {
				return nil
			}
			if e != nil {
				return e
			}
			if d.IsDir() {
				dirs = append(dirs, path)
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
		for _, dir := range dirs {
			if err = os.Remove(dir); err != nil {
				return "", err
			}
		}
		removed = p.Owned
	}
	if !committed {
		// Remove children before parents and keep any unrelated arrivals.
		sort.Sort(sort.Reverse(sort.StringSlice(p.CreatedDirs)))
		for _, dir := range p.CreatedDirs {
			path := filepath.Join(root, dir)
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return "", err
			}
			if info.IsDir() {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
					return "", err
				}
			}
		}
	}
	for _, f := range p.Files {
		dir := filepath.Dir(filepath.Join(root, f.Path))
		if !committed && p.Owned != "" {
			dir = filepath.Dir(filepath.Join(root, p.Owned))
		}
		if err = syncDirs(root, dir); err != nil {
			return "", err
		}
	}
	if p.AlternateIndex {
		index := alternateIndexPath(root)
		for _, name := range []string{index, index + ".lock"} {
			if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
	}
	if err = os.Remove(pendingPath(root)); err != nil {
		return "", err
	}
	return removed, syncDirs(root, filepath.Dir(pendingPath(root)))
}

// A fixed, receipted temporary name makes a killed publication recoverable too.
func publishEffect(root string, f effectFile) error {
	if !f.Delete {
		return publish(root, f.Path, f.After, f.checkoutMode())
	}
	if err := os.Remove(filepath.Join(root, f.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func readEffectFile(root *os.Root, path string, allowSymlink bool) ([]byte, fs.FileMode, error) {
	if allowSymlink {
		info, err := root.Lstat(path)
		if err != nil {
			return nil, 0, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := root.Readlink(path)
			return []byte(target), fs.ModeSymlink, err
		}
	}
	return atomicfile.ReadRegularWithMode(root, path)
}

func matchesTemp(tmp []byte, mode fs.FileMode, body []byte, expected fs.FileMode) bool {
	if mode == fs.ModeSymlink || expected == fs.ModeSymlink {
		return mode == expected && bytes.Equal(tmp, body)
	}
	return bytes.HasPrefix(body, tmp)
}

func publish(root, path string, body []byte, mode fs.FileMode) error {
	abs := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
		return err
	}
	tmp := filepath.Join(root, effectTemp(path))
	if mode == fs.ModeSymlink {
		if err := os.Symlink(string(body), tmp); err != nil {
			return err
		}
	} else {
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, writeErr := f.Write(body)
		if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
			return err
		}
		if err := os.Chmod(tmp, mode); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, abs); err != nil {
		return err
	}
	return syncDirs(root, filepath.Dir(abs))
}

// Refuse symlinked ancestors before reading or publishing journal bytes.
func safeParents(root, path string) error {
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(root, dir))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("conversation action: non-directory ancestor: %s", dir)
		}
	}
	return nil
}
