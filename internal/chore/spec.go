package chore

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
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
	// Omit the new field on older definitions so action receipts keep
	// the same JSON fingerprint across an upgrade.
	OnceIfMissing string `json:",omitempty"`
	Template      string `json:",omitempty"`
}

var (
	// ErrNotFound: no chore by that project/name.
	ErrNotFound = errors.New("no such chore")
	// errExists: Create on a name already registered.
	errExists = errors.New("chore already exists")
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
	return refusal.Mark(&InvalidError{Err: fmt.Errorf(format, args...)})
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
	Trigger       string `json:"trigger,omitempty"`
	Workflow      string `json:"workflow,omitempty"`
	Cadence       string `json:"cadence,omitempty"`
	Cooldown      string `json:"cooldown,omitempty"`
	When          string `json:"when,omitempty"`
	OnceIfMissing string `json:"once_if_missing,omitempty"`
	Template      string `json:"template,omitempty"`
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
	return loadSpec(projectID, name, func(file string) ([]byte, error) {
		return atomicfile.ReadRegular(fsRoot, filepath.Join(dir, file))
	})
}

// loadCommittedSpec is LoadSpec through the journal: what HEAD records, or a
// *journal.Refusal when the checkout disagrees. Writers decide from this.
func loadCommittedSpec(root, projectID, name string) (Spec, error) {
	dir := Dir(projectID, name)
	return loadSpec(projectID, name, func(file string) ([]byte, error) {
		body, exists, err := journal.Read(root, filepath.Join(dir, file))
		if err == nil && !exists {
			err = os.ErrNotExist
		}
		return body, err
	})
}

func loadSpec(projectID, name string, read func(string) ([]byte, error)) (Spec, error) {
	var refusal *journal.Refusal
	prompt, err := read("prompt.md")
	if errors.As(err, &refusal) {
		return Spec{}, err
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Spec{}, &InvalidError{Err: fmt.Errorf("chore %s/%s: read prompt.md: %w", projectID, name, err)}
	}
	b, err := read("chore.json")
	if errors.As(err, &refusal) {
		return Spec{}, err
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Spec{}, fmt.Errorf("chore %s/%s: %w (read chore.json: %v)", projectID, name, ErrNotFound, err)
		}
		return Spec{}, &InvalidError{Err: fmt.Errorf("chore %s/%s: read chore.json: %w", projectID, name, err)}
	}
	var cj choreJSON
	if err := json.Unmarshal(b, &cj); err != nil {
		return Spec{}, fmt.Errorf("chore %s/%s: parse chore.json: %w", projectID, name, err)
	}
	return cj.spec(string(prompt)), nil
}

func (cj choreJSON) spec(prompt string) Spec {
	return Spec{Trigger: cj.Trigger, Workflow: cj.Workflow, Cadence: cj.Cadence, Cooldown: cj.Cooldown, When: cj.When, OnceIfMissing: cj.OnceIfMissing, Template: cj.Template, Prompt: prompt}
}

// parse turns the wire strings into a Definition, without EditedAt and
// before validate. It is the one step loadOne and the writer share.
func (s Spec) parse(projectID, name string) (Definition, error) {
	d := Definition{
		Project: projectID, Name: name, Workflow: DefaultWorkflow,
		Trigger: s.Trigger, When: strings.TrimSpace(s.When), OnceIfMissing: s.OnceIfMissing, Template: s.Template, Prompt: s.Prompt,
	}
	if d.OnceIfMissing != "" && (s.Cadence != "" || s.Cooldown != "") {
		return d, fmt.Errorf("chore %s: once_if_missing is exclusive with when, trigger, cadence and cooldown", d.Key())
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

// normalized trims the schedule fields, preserves literal path bytes, and
// omits the default workflow and a blank prompt.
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
	if err := validate(d); err != nil {
		return refusal.Mark(&InvalidError{Err: err})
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
	if s.OnceIfMissing != "" {
		if err := validateAbsencePath(s.OnceIfMissing); err != nil {
			return invalid("chore %s/%s: %v", projectID, name, err)
		}
	}
	if _, err := s.parse(projectID, name); err != nil {
		return refusal.Mark(&InvalidError{Err: err})
	}
	if s.Trigger != "" && s.Trigger != "*" {
		if _, err := filepath.Match(s.Trigger, "x"); err != nil {
			return invalid("chore %s/%s trigger: %w", projectID, name, err)
		}
	}
	return nil
}

// textKeys is the text form's header, in the order Text writes it.
var textKeys = []string{"trigger", "cadence", "cooldown", "when", "once_if_missing", "workflow"}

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
	case "once_if_missing":
		return &s.OnceIfMissing
	case "workflow":
		return &s.Workflow
	}
	return nil
}

// Text is the chore as one editable document — the header keys, a
// `---` line, then the prompt verbatim — for $EDITOR. Every key is written, blank when unset, so the form shows
// what can be set. It is an editor-buffer format only; on disk the
// chore stays chore.json + prompt.md.
func (s Spec) Text() string {
	return s.text(true)
}

func (s Spec) text(includeOnceIfMissing bool) string {
	var b strings.Builder
	for _, k := range textKeys {
		if k == "once_if_missing" && !includeOnceIfMissing {
			continue
		}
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
// is the prompt, so a `---` inside the prompt is safe. The literal
// once_if_missing path starts after the optional single separator space.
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
		if key == "once_if_missing" {
			// Text writes exactly one separator space after the colon.
			*f = strings.TrimPrefix(value, " ")
		} else {
			*f = strings.TrimSpace(value)
		}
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

// UpdateChecked is Update for an editor held open a while ($EDITOR): it
// writes only if the definition on disk still equals expected, the one
// the editor started from, and otherwise returns ErrChanged.
func UpdateChecked(root, projectID, name string, expected, s Spec) error {
	return write(root, projectID, name, &expected, s, false, choreEffect{})
}

// UpdateRevision is UpdateChecked for a form carrying a wire revision.
func UpdateRevision(root, projectID, name, revision string, s Spec) error {
	return write(root, projectID, name, nil, s, false, choreEffect{revision: revision, requireRevision: true})
}

// Remove commits the deletion of the chore's definition. Its completed
// runs and skips stay in the journal under its key.
func Remove(root, projectID, name string) error {
	return remove(root, projectID, name, choreEffect{})
}

// SpecRevision fingerprints the definition's wire values and prompt.
func SpecRevision(s Spec) string {
	text := s.text(s.OnceIfMissing != "")
	if s.Template != "" {
		text = "template: " + s.Template + "\n" + text
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
}

type choreEffect struct {
	bound           trailers.Block
	revision        string
	recoverOnly     bool
	requireRevision bool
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
	effect := choreEffect{bound: bound, revision: revision, recoverOnly: recoverOnly}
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
		return refusal.Mark(fmt.Errorf("chore %s/%s: %w", projectID, name, ErrNotFound))
	}
	rel := Dir(projectID, name)
	key := projectID + "/" + name
	return repolock.With(root, repolock.Options{Purpose: "chore-remove", Run: key}, func() error {
		path := filepath.Join(root, rel)
		if found, err := effect.prior(root); found || err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return refusal.Mark(fmt.Errorf("chore %s: %w", key, ErrNotFound))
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
		// Both definition paths, so a prompt the checkout lacks but HEAD
		// holds is refused rather than left behind.
		files[rel+"/chore.json"], files[rel+"/prompt.md"] = nil, nil
		current, err := loadCommittedSpec(root, projectID, name)
		if errors.Is(err, ErrNotFound) {
			return refusal.Mark(err)
		}
		if err != nil {
			return err
		}
		if effect.revision != "" && effect.revision != SpecRevision(current) {
			return refusal.Mark(ErrChanged)
		}
		return effect.commit(root, "Remove chore "+key, files)
	})
}

func write(root, projectID, name string, expected *Spec, s Spec, create bool, effect choreEffect) error {
	if err := s.Check(projectID, name); err != nil {
		return err
	}
	if create && s.Template != "" {
		if _, err := NewTemplate(s.Template); err != nil {
			return err
		}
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
		if _, err := os.Stat(filepath.Join(root, project.Dir(projectID), "project.json")); errors.Is(err, os.ErrNotExist) {
			return invalid("project %s not registered: %v", projectID, err)
		} else if err != nil {
			return fmt.Errorf("inspect project %s: %w", projectID, err)
		}
		cur, err := loadCommittedSpec(root, projectID, name)
		switch {
		case create && err == nil:
			return refusal.Mark(fmt.Errorf("chore %s: %w", key, errExists))
		case create && errors.Is(err, ErrNotFound):
			// Check both definition paths before creating either one.
		case errors.Is(err, ErrNotFound):
			return refusal.Mark(err)
		case err != nil:
			return err
		}
		previous := cur.normalized()
		// Keep an untouched blank prompt, but honor a replacement that clears it.
		promptChanged := requestedPrompt != cur.Prompt && s.Prompt != cur.Prompt
		if !create {
			if (expected != nil && previous != expected.normalized()) || ((effect.requireRevision || effect.revision != "") && effect.revision != SpecRevision(cur)) {
				return refusal.Mark(fmt.Errorf("chore %s: %w", key, ErrChanged))
			}
			// Same definition, so leave the files as they are. Without this
			// an unchanged save of a hand-formatted chore.json would rewrite
			// it in our layout and commit — and any commit touching the
			// directory reads as "definition changed" and makes a mechanical
			// chore due.
			s.Template = previous.Template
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
			files[prompt] = nil
			if s.Prompt != "" {
				files[prompt] = []byte(s.Prompt)
			}
		}
		return effect.commit(root, verb+" chore "+key, files)
	})
}

func encodeSpec(s Spec) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// A `when` is prose: keep its & and < literal, as a hand-written
	// file would.
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(choreJSON{Trigger: s.Trigger, Workflow: s.Workflow, Cadence: s.Cadence, Cooldown: s.Cooldown, When: s.When, OnceIfMissing: s.OnceIfMissing, Template: s.Template}); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (e choreEffect) commit(root, subject string, files map[string][]byte) error {
	_, err := journal.Commit(root, journal.Change{Message: subject + "\n\n" + e.bound.String(), Files: files})
	return err
}
