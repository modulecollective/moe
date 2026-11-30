package chore

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/trailers"
)

// Spec is chore.json plus prompt.md as the operator wrote them. The
// scalars stay wire strings so a write lands what was typed: a
// Definition holds parsed durations and would write `90d` back as
// `2160h0m0s`.
type Spec struct {
	Trigger, Workflow, Cadence, Cooldown, When string
	Prompt                                     string
}

var (
	// ErrNotFound: no chore by that project/name.
	ErrNotFound = errors.New("no such chore")
	// ErrExists: Create on a name already registered.
	ErrExists = errors.New("chore already exists")
	// ErrChanged: UpdateChecked found a definition other than the one
	// the editor started from.
	ErrChanged = errors.New("the chore changed since it was opened")
	// ErrNotOpenable: the chore exists but its state forbids opening a
	// run for it (one is already open, it is cooling down, not due).
	ErrNotOpenable = errors.New("chore not openable")
)

// InvalidError is a definition refused before anything was written.
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

func invalid(format string, args ...any) error {
	return &InvalidError{Err: fmt.Errorf(format, args...)}
}

// namePattern is the run slug pattern: a chore's name becomes the
// IDBase of the runs it opens.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Dir is the chore's directory relative to the bureaucracy root, in
// slash form (the shape git log and git add take).
func Dir(projectID, name string) string {
	return filepath.ToSlash(filepath.Join(project.Dir(projectID), "chores", name))
}

// choreJSON is the on-disk wire shape of chore.json. Field order is
// the file's key order.
type choreJSON struct {
	Trigger  string `json:"trigger,omitempty"`
	Workflow string `json:"workflow,omitempty"`
	Cadence  string `json:"cadence,omitempty"`
	Cooldown string `json:"cooldown,omitempty"`
	When     string `json:"when,omitempty"`
}

// LoadSpec reads a chore's definition as written. A missing chore.json
// is ErrNotFound.
func LoadSpec(root, projectID, name string) (Spec, error) {
	dir := Dir(projectID, name)
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return Spec{}, err
	}
	defer fsRoot.Close()
	prompt, err := atomicfile.ReadRegular(fsRoot, filepath.Join(dir, "prompt.md"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Spec{}, invalid("chore %s/%s: read prompt.md: %w", projectID, name, err)
	}
	b, err := atomicfile.ReadRegular(fsRoot, filepath.Join(dir, "chore.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Spec{}, fmt.Errorf("chore %s/%s: %w (read chore.json: %v)", projectID, name, ErrNotFound, err)
		}
		return Spec{}, invalid("chore %s/%s: read chore.json: %w", projectID, name, err)
	}
	var cj choreJSON
	if err := json.Unmarshal(b, &cj); err != nil {
		return Spec{}, fmt.Errorf("chore %s/%s: parse chore.json: %w", projectID, name, err)
	}
	return Spec{Trigger: cj.Trigger, Workflow: cj.Workflow, Cadence: cj.Cadence, Cooldown: cj.Cooldown, When: cj.When, Prompt: string(prompt)}, nil
}

// parse turns the wire strings into a Definition, without EditedAt and
// before Validate. It is the one step loadOne and the writer share.
func (s Spec) parse(projectID, name string) (Definition, error) {
	d := Definition{
		Project: projectID, Name: name, Workflow: DefaultWorkflow,
		Trigger: s.Trigger, When: strings.TrimSpace(s.When), Prompt: s.Prompt,
	}
	if s.Workflow != "" {
		d.Workflow = s.Workflow
	}
	var err error
	if s.Cooldown != "" {
		if d.Cooldown, err = ParseDuration(s.Cooldown); err != nil {
			return d, fmt.Errorf("chore %s/%s cooldown: %w", projectID, name, err)
		}
	}
	if s.Cadence != "" {
		if d.Cadence, err = ParseDuration(s.Cadence); err != nil {
			return d, fmt.Errorf("chore %s/%s cadence: %w", projectID, name, err)
		}
	}
	return d, nil
}

// normalized is the spec as the writer stores it: scalars trimmed, the
// default workflow left implicit (as every hand-written chore.json has
// it), and a blank prompt dropped (open falls back to `# <name>`).
func (s Spec) normalized() Spec {
	for _, f := range []*string{&s.Trigger, &s.Workflow, &s.Cadence, &s.Cooldown, &s.When} {
		*f = strings.TrimSpace(*f)
	}
	if s.Workflow == DefaultWorkflow {
		s.Workflow = ""
	}
	if strings.TrimSpace(s.Prompt) == "" {
		s.Prompt = ""
	}
	return s
}

// Check parses and validates s as project/name's definition without
// writing anything. Every refusal is an *InvalidError.
func (s Spec) Check(projectID, name string) error {
	if err := s.CheckFields(projectID, name); err != nil {
		return err
	}
	d, _ := s.normalized().parse(projectID, name)
	if err := Validate(d); err != nil {
		return &InvalidError{Err: err}
	}
	return nil
}

// CheckFields is the half of Check that judges each field on its own —
// the name, one-line values, durations, the glob — and not whether the
// definition is complete. `moe chore new` runs it on its flags before
// the editor opens, when the family may still be unset.
func (s Spec) CheckFields(projectID, name string) error {
	if !namePattern.MatchString(name) {
		return invalid("chore name %q must match %s", name, namePattern)
	}
	s = s.normalized()
	for _, k := range textKeys {
		if strings.ContainsAny(*s.field(k), "\r\n") {
			return invalid("chore %s/%s: %s must be one line", projectID, name, k)
		}
	}
	if _, err := s.parse(projectID, name); err != nil {
		return &InvalidError{Err: err}
	}
	if s.Trigger != "" && s.Trigger != "*" {
		if _, err := filepath.Match(s.Trigger, "x"); err != nil {
			return invalid("chore %s/%s trigger: %w", projectID, name, err)
		}
	}
	return nil
}

// textKeys is the text form's header, in the order Text writes it.
var textKeys = []string{"trigger", "cadence", "cooldown", "when", "workflow"}

func (s *Spec) field(key string) *string {
	switch key {
	case "trigger":
		return &s.Trigger
	case "cadence":
		return &s.Cadence
	case "cooldown":
		return &s.Cooldown
	case "when":
		return &s.When
	case "workflow":
		return &s.Workflow
	}
	return nil
}

// Text is the chore as one editable document — the header keys, a
// `---` line, then the prompt verbatim — for $EDITOR and the moe ui
// editor. Every key is written, blank when unset, so the form shows
// what can be set. It is an editor-buffer format only; on disk the
// chore stays chore.json + prompt.md.
func (s Spec) Text() string {
	var b strings.Builder
	for _, k := range textKeys {
		if v := *s.field(k); v != "" {
			b.WriteString(k + ": " + v + "\n")
		} else {
			b.WriteString(k + ":\n")
		}
	}
	b.WriteString("---\n")
	b.WriteString(s.Prompt)
	return b.String()
}

// ParseSpecText reads the text form back. The header ends at the first
// line that is exactly `---`; above it every non-blank line is
// `key: value` with a known key, each at most once. Everything below
// is the prompt, so a `---` inside the prompt is safe.
func ParseSpecText(text string) (Spec, error) {
	var s Spec
	seen := map[string]bool{}
	rest := text
	for n := 1; ; n++ {
		line, after, ok := strings.Cut(rest, "\n")
		if !ok && line == "" {
			return Spec{}, invalid("no `---` line separates the header from the prompt")
		}
		line = strings.TrimSuffix(line, "\r")
		rest = after
		if line == "---" {
			if ok {
				s.Prompt = rest
			}
			return s, nil
		}
		if !ok {
			return Spec{}, invalid("no `---` line separates the header from the prompt")
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		key = strings.TrimSpace(key)
		f := s.field(key)
		if !found || f == nil {
			return Spec{}, invalid("line %d: want `key: value` with a key of %s, got %q", n, strings.Join(textKeys, ", "), line)
		}
		if seen[key] {
			return Spec{}, invalid("line %d: %s is set twice", n, key)
		}
		seen[key] = true
		*f = strings.TrimSpace(value)
	}
}

// Create registers project/name. It refuses a name already registered.
func Create(root, projectID, name string, s Spec) error {
	return write(root, projectID, name, nil, s, true, choreEffect{})
}

// Update replaces an existing chore's definition. It refuses a missing
// name, and returns nil without committing when nothing changed.
func Update(root, projectID, name string, s Spec) error {
	return write(root, projectID, name, nil, s, false, choreEffect{})
}

// UpdateChecked is Update for an editor held open a while (moe ui): it
// writes only if the definition on disk still equals expected, the one
// the editor started from, and otherwise returns ErrChanged.
func UpdateChecked(root, projectID, name string, expected, s Spec) error {
	return write(root, projectID, name, &expected, s, false, choreEffect{})
}

// Remove commits the deletion of the chore's definition. Its completed
// runs and skips stay in the journal under its key.
func Remove(root, projectID, name string) error {
	return remove(root, projectID, name, choreEffect{})
}

// SpecRevision fingerprints the definition's wire values and prompt.
func SpecRevision(s Spec) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s.Text())))
}

type choreEffect struct {
	bound       trailers.Block
	revision    string
	recoverOnly bool
}

func ApplySpec(root, projectID, name, mode, revision string, s Spec, origin *actionorigin.Origin, recoverOnly bool) error {
	bound, err := origin.Bind(struct {
		Project, Name, Mode, Revision string
		Spec                          Spec
	}{projectID, name, mode, revision, s})
	if err != nil {
		return err
	}
	bound.ConversationTarget = "chore/" + projectID + "/" + name
	effect := choreEffect{bound, revision, recoverOnly}
	if mode == "rm" {
		return remove(root, projectID, name, effect)
	}
	return write(root, projectID, name, nil, s, mode == "new", effect)
}

func (e choreEffect) prior(root string) (bool, error) {
	_, found, err := actionorigin.Find(root, e.bound)
	if err == nil && !found && e.recoverOnly {
		return false, actionorigin.ErrMissing
	}
	return found, err
}

func remove(root, projectID, name string, effect choreEffect) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("chore %s/%s: %w", projectID, name, ErrNotFound)
	}
	rel := Dir(projectID, name)
	key := projectID + "/" + name
	return repolock.With(root, repolock.Options{Purpose: "chore-remove", Run: key}, func() error {
		path := filepath.Join(root, rel)
		if found, err := effect.prior(root); err != nil {
			return err
		} else if found {
			return removeEmptyChoreDir(path)
		}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("chore %s: %w", key, ErrNotFound)
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return invalid("chore %s is not a directory", key)
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		files := map[string][]byte{}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || (entry.Name() != "chore.json" && entry.Name() != "prompt.md") {
				return invalid("chore %s contains an unmanaged file: %s", key, entry.Name())
			}
			files[rel+"/"+entry.Name()] = nil
		}
		if err := requireCleanDefinition(root, rel); err != nil {
			return err
		}
		current, err := LoadSpec(root, projectID, name)
		if err != nil {
			return err
		}
		if effect.revision != "" && effect.revision != SpecRevision(current) {
			return ErrChanged
		}
		if err := effect.commit(root, rel, "Remove chore "+key, files); err != nil {
			return err
		}
		return removeEmptyChoreDir(path)
	})
}

func requireCleanDefinition(root, rel string) error {
	// The optional prompt can be absent in the checkout and still exist
	// in the index or HEAD. Inspect it even if this edit only changes cadence.
	paths := []string{rel + "/chore.json", rel + "/prompt.md"}
	pathspecs := []string{":(literal)" + paths[0], ":(literal)" + paths[1]}
	status, err := git.Status(root, pathspecs...)
	if err != nil {
		return err
	}
	if len(status) != 0 {
		return invalid("chore has local edits: %s", status[0].Path)
	}
	entries, err := git.Output(root, append([]string{"ls-files", "-v", "-z", "--"}, pathspecs...)...)
	if err != nil {
		return err
	}
	// Ignore rules can hide an untracked definition and index flags can
	// hide a local change. Require ordinary tracked entries for existing files.
	tracked := make(map[string]bool, len(paths))
	for entry := range strings.SplitSeq(strings.TrimSuffix(entries, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		flag, path, _ := strings.Cut(entry, " ")
		if flag != "H" {
			return invalid("chore has local edits or index flags: %s", path)
		}
		tracked[path] = true
	}
	for _, path := range paths {
		_, err := os.Lstat(filepath.Join(root, path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if (err == nil) != tracked[path] {
			return invalid("chore has local edits: %s", path)
		}
	}
	return nil
}

// A retry after the commit can finish this step. A replacement definition or
// an unmanaged file written after the commit keeps the directory in place.
func removeEmptyChoreDir(path string) error {
	err := syscall.Rmdir(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("chore: remove empty directory %s: %w", path, err)
	}
	return nil
}

func write(root, projectID, name string, expected *Spec, s Spec, create bool, effect choreEffect) error {
	if err := s.Check(projectID, name); err != nil {
		return err
	}
	requestedPrompt := s.Prompt
	s = s.normalized()
	rel := Dir(projectID, name)
	key := projectID + "/" + name
	purpose, verb := "chore-edit", "Edit"
	if create {
		purpose, verb = "chore-add", "Add"
	}
	return repolock.With(root, repolock.Options{Purpose: purpose, Run: key}, func() error {
		if found, err := effect.prior(root); found || err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(root, project.Dir(projectID), "project.json")); err != nil {
			return invalid("project %s not registered: %v", projectID, err)
		}
		cur, err := LoadSpec(root, projectID, name)
		switch {
		case create && err == nil:
			return fmt.Errorf("chore %s: %w", key, ErrExists)
		case create && errors.Is(err, ErrNotFound):
			// Not there yet: the case Create wants. A directory left
			// without a chore.json is overwritten below.
		case err != nil:
			return err
		}
		previous := cur.normalized()
		// Keep an untouched blank prompt, but honor a replacement that clears it.
		promptChanged := requestedPrompt != cur.Prompt && s.Prompt != cur.Prompt
		if !create {
			if err := requireCleanDefinition(root, rel); err != nil {
				return err
			}
			if (expected != nil && previous != expected.normalized()) || (effect.revision != "" && effect.revision != SpecRevision(cur)) {
				return fmt.Errorf("chore %s: %w", key, ErrChanged)
			}
			// Same definition, so leave the files as they are. Without this
			// an unchanged save of a hand-formatted chore.json would rewrite
			// it in our layout and commit — and any commit touching the
			// directory reads as "definition changed" and makes a mechanical
			// chore due.
			if previous == s && !promptChanged {
				return nil
			}
		}
		data, err := encodeSpec(s)
		if err != nil {
			return err
		}
		files := map[string][]byte{rel + "/chore.json": data}
		if create || promptChanged {
			prompt := rel + "/prompt.md"
			if s.Prompt != "" {
				files[prompt] = []byte(s.Prompt)
			} else if _, err := os.Lstat(filepath.Join(root, prompt)); err == nil {
				files[prompt] = nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return effect.commit(root, rel, verb+" chore "+key, files)
	})
}

func encodeSpec(s Spec) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// A `when` is prose: keep its & and < literal, as a hand-written
	// file would.
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(choreJSON{Trigger: s.Trigger, Workflow: s.Workflow, Cadence: s.Cadence, Cooldown: s.Cooldown, When: s.When}); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (e choreEffect) commit(root, rel, subject string, files map[string][]byte) error {
	paths := slices.Sorted(maps.Keys(files))
	if e.bound.ConversationAction == "" {
		return commitDefinition(root, rel, subject, paths, files)
	}
	status, err := git.Status(root, paths...)
	if err != nil {
		return err
	}
	if len(status) != 0 {
		return invalid("chore has local edits: %s", status[0].Path)
	}
	return actionorigin.Write(root, e.bound, files, "", subject+"\n\n"+e.bound.String())
}

func commitDefinition(root, rel, message string, paths []string, files map[string][]byte) error {
	before, err := git.HEAD(root)
	if err != nil {
		return err
	}
	snap, err := snapDefinition(root, rel, paths)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
		return fmt.Errorf("chore: mkdir %s: %w", rel, err)
	}
	pathspecs := make([]string, 0, len(paths))
	for _, file := range snap.files {
		abs := filepath.Join(root, file.rel)
		if body := files[file.rel]; body == nil {
			if err := os.Remove(abs); err != nil {
				return snap.restore(root, err)
			}
			// A local-only prompt can be removed from the editor, but
			// there is no corresponding index entry for git add to remove.
			if file.index == "" {
				continue
			}
		} else {
			if err := os.WriteFile(abs, body, 0o644); err != nil {
				return snap.restore(root, err)
			}
		}
		pathspecs = append(pathspecs, ":(literal)"+file.rel)
	}
	if err := git.Run(root, append([]string{"add", "-A", "--"}, pathspecs...)...); err != nil {
		return snap.restore(root, err)
	}
	if _, err := git.CommitStagedPaths(root, before, message, pathspecs...); err != nil {
		if errors.Is(err, git.ErrCommitOutcomeUnknown) {
			return fmt.Errorf("chore: %w", err)
		}
		return snap.restore(root, err)
	}
	return nil
}

// dirSnap holds the working bytes and index entries of the definition paths
// the writer will touch.
type dirSnap struct {
	rel   string
	files []fileSnap
}

type fileSnap struct {
	rel     string
	bytes   []byte
	existed bool
	mode    os.FileMode
	index   string // `git ls-files -s` line; "" when not in the index
}

func snapDefinition(root, rel string, paths []string) (dirSnap, error) {
	snap := dirSnap{rel: rel}
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return snap, err
	}
	defer fsRoot.Close()
	for _, p := range paths {
		f := fileSnap{rel: p}
		b, err := atomicfile.ReadRegular(fsRoot, p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return snap, fmt.Errorf("chore: read %s: %w", p, err)
		}
		f.bytes, f.existed = b, err == nil
		if f.existed {
			info, err := fsRoot.Lstat(p)
			if err != nil {
				return snap, err
			}
			f.mode = info.Mode().Perm()
		}
		if f.index, err = git.Output(root, "ls-files", "-s", "--", ":(literal)"+p); err != nil {
			return snap, fmt.Errorf("chore: read index entry for %s: %w", p, err)
		}
		snap.files = append(snap.files, f)
	}
	return snap, nil
}

// restore undoes a writer's change after a failed write or commit —
// bytes and index entries, as snapped — and says nothing was recorded.
func (s dirSnap) restore(root string, cause error) error {
	var errs []error
	for _, f := range s.files {
		if fl := strings.Fields(f.index); len(fl) >= 2 {
			errs = append(errs, git.Run(root, "update-index", "--add", "--cacheinfo", fl[0]+","+fl[1]+","+f.rel))
		} else {
			errs = append(errs, git.Run(root, "update-index", "--force-remove", "--", f.rel))
		}
		abs := filepath.Join(root, f.rel)
		if f.existed {
			errs = append(errs, os.MkdirAll(filepath.Dir(abs), 0o755))
			if err := os.WriteFile(abs, f.bytes, f.mode); err != nil {
				errs = append(errs, err)
			} else {
				errs = append(errs, os.Chmod(abs, f.mode))
			}
		} else if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	// A create that failed leaves no empty directory behind for LoadAll
	// to trip on. Remove refuses a non-empty one, which is the point.
	_ = os.Remove(filepath.Join(root, s.rel))
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("chore: commit failed (%w); restoring %s also failed: %v", cause, s.rel, err)
	}
	return fmt.Errorf("chore: commit failed, nothing recorded: %w", cause)
}
