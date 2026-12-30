// Package chore loads project-level maintenance chores and computes
// whether they are due from the bureaucracy journal.
package chore

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

const DefaultWorkflow = "sdlc"

type Definition struct {
	Project  string
	Name     string
	Trigger  string
	Workflow string
	Cooldown time.Duration
	Cadence  time.Duration
	// When is the operator's one-line prose due-condition — the judged
	// due-ness family. A judged chore is never mechanically due; a run's
	// review turn evaluates this criterion against what the run landed and
	// nominates the chore through its gate when it holds.
	When          string
	OnceIfMissing string
	Template      string `json:",omitempty"`
	Prompt        string
	EditedAt      time.Time
}

func (d Definition) Key() string { return d.Project + "/" + d.Name }

// Judged reports whether this chore's due-ness is a judgment rather than
// a path check, glob or clock.
func (d Definition) Judged() bool { return d.When != "" }

func (d Definition) ReviewOnly() bool { return d.Judged() || d.OnceIfMissing != "" }

type State struct {
	Definition       Definition
	Due              bool
	Reasons          []string
	LastCompleted    time.Time
	NextEligible     time.Time
	OpenRun          string
	CooldownBlocking bool
	AbsenceState     string
	OwnershipProblem string `json:",omitempty"`
	ScheduleProblem  string `json:",omitempty"`
}

func (s State) ReasonString() string {
	if len(s.Reasons) == 0 {
		return "-"
	}
	return strings.Join(s.Reasons, ",")
}

// Status describes the evaluated state without implying a recent survey verdict
// or promising when work will execute.
func (s State) Status() string {
	switch {
	case s.OwnershipProblem != "":
		return "ownership unresolved — " + s.OwnershipProblem
	case s.ScheduleProblem != "":
		return "schedule unresolved — " + s.ScheduleProblem
	case s.OpenRun != "":
		return "open run " + s.Definition.Project + "/" + s.OpenRun
	case s.CooldownBlocking:
		return "cooling down until " + s.NextEligible.Local().Format("2006-01-02 15:04 MST")
	case s.Due:
		return "due — " + s.ReasonString()
	case s.Definition.OnceIfMissing != "":
		if s.AbsenceState != "" {
			return s.AbsenceState
		}
		return "one-time — checked at review"
	case s.Definition.Judged():
		return "judged — review decides"
	default:
		return "not due"
	}
}

// Summary is the authored condition or mechanical schedule for a standing row.
func (d Definition) Summary() string {
	if d.Judged() {
		return "when " + d.When
	}
	if d.OnceIfMissing != "" {
		return "once if missing: " + d.OnceIfMissing
	}
	var parts []string
	if d.Trigger != "" {
		parts = append(parts, "on "+d.Trigger)
	}
	if d.Cadence > 0 {
		cadence := d.Cadence.String()
		if d.Cadence%(24*time.Hour) == 0 {
			cadence = fmt.Sprintf("%dd", d.Cadence/(24*time.Hour))
		}
		parts = append(parts, "every "+cadence)
	}
	return strings.Join(parts, " · ")
}

func LoadAll(root string) ([]Definition, error) {
	projects, warnings, err := project.List(root)
	if err != nil {
		return nil, err
	}
	if len(warnings) > 0 {
		return nil, fmt.Errorf("chore: project list has %d warning(s)", len(warnings))
	}
	var defs []Definition
	for _, p := range projects {
		ds, err := LoadProject(root, p.ID)
		if err != nil {
			return nil, err
		}
		defs = append(defs, ds...)
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Key() < defs[j].Key() })
	return defs, nil
}

// LoadProject reads the chore definitions owned by one project.
func LoadProject(root, projectID string) ([]Definition, error) {
	base := filepath.Join(root, project.Dir(projectID), "chores")
	entries, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("chore: read %s: %w", base, err)
	}
	var defs []Definition
	var problems []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		d, err := Load(root, projectID, e.Name())
		if errors.Is(err, ErrNotFound) {
			// A committed removal can leave an empty directory until recovery
			// or retain unmanaged files written after the commit. A missing
			// manifest without that history is still a broken definition.
			manifest := filepath.ToSlash(filepath.Join(Dir(projectID, e.Name()), "chore.json"))
			if definitionRemoved(root, "HEAD", manifest) {
				continue
			}
		}
		if err != nil {
			problems = append(problems, err)
			continue
		}
		defs = append(defs, d)
	}
	return defs, errors.Join(problems...)
}

func definitionRemoved(root, revision, manifest string) bool {
	change, err := git.OutputLocal(root, "log", "-1", "--format=", "--name-status", "--no-renames", revision, "--", ":(literal)"+manifest)
	return err == nil && strings.TrimSpace(change) == "D\t"+manifest
}

// Load reads one named definition and its schedule's last edit.
func Load(root, projectID, name string) (Definition, error) {
	if !project.ValidID(projectID) || !namePattern.MatchString(name) {
		return Definition{}, invalid("invalid chore reference %q", projectID+"/"+name)
	}
	s, err := LoadSpec(root, projectID, name)
	if err != nil {
		return Definition{Project: projectID, Name: name, Workflow: DefaultWorkflow}, err
	}
	d, err := s.parse(projectID, name)
	if err != nil {
		return d, err
	}
	d.EditedAt = lastDefinitionEdit(root, Dir(projectID, name))
	return d, validate(d)
}

// LoadCommitted reads one executable definition under the writer lock.
func LoadCommitted(root, projectID, name string) (Definition, error) {
	if !project.ValidID(projectID) || !namePattern.MatchString(name) {
		return Definition{}, invalid("invalid chore reference %q", projectID+"/"+name)
	}
	s, err := loadCommittedSpec(root, projectID, name)
	if err != nil {
		return Definition{}, err
	}
	d, err := s.parse(projectID, name)
	if err != nil {
		return d, err
	}
	return d, validate(d)
}

func validate(d Definition) error {
	if d.Project == "" || d.Name == "" {
		return fmt.Errorf("chore: project and name are required")
	}
	if d.Workflow == "" {
		return fmt.Errorf("chore %s: workflow is empty", d.Key())
	}
	if d.Cadence < 0 {
		return fmt.Errorf("chore %s: cadence must be non-negative", d.Key())
	}
	if d.Cooldown < 0 {
		return fmt.Errorf("chore %s: cooldown must be non-negative", d.Key())
	}
	if d.OnceIfMissing != "" {
		if d.When != "" || d.Trigger != "" || d.Cadence != 0 || d.Cooldown != 0 {
			return fmt.Errorf("chore %s: once_if_missing is exclusive with when, trigger, cadence and cooldown", d.Key())
		}
		return validateAbsencePath(d.OnceIfMissing)
	}
	// Judged and mechanical are exclusive families: a chore with two
	// masters has unclear semantics (does the glob still fire while the
	// judgment says no?) and no instance needs it. Loosen with evidence.
	if d.When != "" && (d.Trigger != "" || d.Cadence > 0) {
		return fmt.Errorf("chore %s: when is exclusive with trigger and cadence", d.Key())
	}
	if d.When == "" && d.Trigger == "" && d.Cadence == 0 {
		return fmt.Errorf("chore %s: one of trigger, cadence, when or once_if_missing is required", d.Key())
	}
	if d.Cadence > 0 && d.Cooldown > 0 && d.Cadence < d.Cooldown {
		return fmt.Errorf("chore %s: cadence must be >= cooldown", d.Key())
	}
	if d.Trigger != "" && d.Trigger != "*" {
		if _, err := filepath.Match(d.Trigger, "x"); err != nil {
			return fmt.Errorf("chore %s trigger: %w", d.Key(), err)
		}
	}
	return nil
}

func EvaluateAll(defs []Definition, mds []*run.Metadata, idx *run.JournalIndex, now time.Time) []State {
	states := make([]State, 0, len(defs))
	for _, d := range defs {
		states = append(states, Evaluate(d, mds, idx, now))
	}
	return states
}

func Evaluate(d Definition, mds []*run.Metadata, idx *run.JournalIndex, now time.Time) State {
	s := State{Definition: d}
	for _, md := range mds {
		key := md.Project + "/" + md.ID
		if !idx.OwnsChore(key, d.Key()) {
			continue
		}
		if run.IsTerminal(md.Status) {
			when := idx.LastActivity[key]
			if when.After(s.LastCompleted) {
				s.LastCompleted = when
			}
			continue
		}
		if s.OpenRun == "" {
			s.OpenRun = md.ID
		}
	}
	// A `moe chore skip` marker counts as a completion as of its commit
	// time: fold it into LastCompleted so every downstream gate (cooldown
	// and all three reasons) treats the chore as satisfied then.
	if sk := idx.ChoreSkipped[d.Key()]; sk.After(s.LastCompleted) {
		s.LastCompleted = sk
	}
	if !s.LastCompleted.IsZero() && d.Cooldown > 0 {
		s.NextEligible = s.LastCompleted.Add(d.Cooldown)
		if now.Before(s.NextEligible) {
			s.CooldownBlocking = true
		}
	}
	// Review conditions collect no clock due reasons.
	if s.OpenRun == "" && !s.CooldownBlocking && !d.ReviewOnly() {
		if touched := idx.ChoreTouched[d.Key()]; !touched.IsZero() && (s.LastCompleted.IsZero() || touched.After(s.LastCompleted)) {
			s.Reasons = append(s.Reasons, "changed paths")
		}
		if !d.EditedAt.IsZero() && (s.LastCompleted.IsZero() || d.EditedAt.After(s.LastCompleted)) {
			s.Reasons = append(s.Reasons, "definition changed")
		}
		if d.Cadence > 0 && (s.LastCompleted.IsZero() || now.Sub(s.LastCompleted) >= d.Cadence) {
			s.Reasons = append(s.Reasons, "cadence")
		}
	}
	s.Due = len(s.Reasons) > 0
	return s
}

func MatchChangedPaths(defs []Definition, projectID string, paths []string) []string {
	var out []string
	for _, d := range defs {
		if d.Project != projectID || d.Trigger == "" {
			continue
		}
		if d.Trigger == "*" {
			out = append(out, d.Key())
			continue
		}
		for _, p := range paths {
			ok, _ := filepath.Match(d.Trigger, filepath.ToSlash(p))
			if ok {
				out = append(out, d.Key())
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// ParseDuration is time.ParseDuration plus a "d" (day) suffix, the unit
// chore cooldowns and `moe usage --since` are both written in.
func ParseDuration(s string) (time.Duration, error) {
	if before, ok := strings.CutSuffix(s, "d"); ok {
		n, err := time.ParseDuration(before + "h")
		if err != nil {
			return 0, err
		}
		if n > time.Duration(math.MaxInt64/24) || n < time.Duration(math.MinInt64/24) {
			return 0, fmt.Errorf("duration %q overflows time.Duration", s)
		}
		return n * 24, nil
	}
	return time.ParseDuration(s)
}

// lastDefinitionEdit returns the commit time of the newest commit
// touching rel, memoized on HEAD (see editMemo).
func lastDefinitionEdit(root, rel string) time.Time {
	head, err := git.HEAD(root)
	if err != nil {
		// No readable HEAD — nothing to key on. Fall through to the
		// walk, which fails to the zero time as it always has.
		t, _ := walkDefinitionEdit(root, "HEAD", rel)
		return t
	}
	t, _ := definitionEditAt(root, head, rel)
	return t
}

func definitionEditAt(root, head, rel string) (time.Time, error) {
	editMemo.Lock()
	defer editMemo.Unlock()
	e := advanceEditMemo(root, head)
	if t, ok := e.edits[rel]; ok {
		return t, nil
	}
	t, err := walkDefinitionEdit(root, head, rel)
	if err == nil {
		e.edits[rel] = t
	}
	return t, err
}

// advanceEditMemo returns the root's entry at head, carrying the recorded
// answers forward when HEAD has only moved ahead: a definition no commit
// in old..new touched keeps its newest edit. Anything else — no entry, a
// rebase, a reset, an unreadable range — starts empty. Called with
// editMemo held.
func advanceEditMemo(root, head string) *editMemoEntry {
	e := editMemo.entries[root]
	if e != nil && e.head == head {
		return e
	}
	next := &editMemoEntry{head: head, edits: map[string]time.Time{}}
	if e != nil && len(e.edits) > 0 && git.Probe(root, "merge-base", "--is-ancestor", e.head, head) {
		// Every commit's own paths, merges against each parent and with
		// renames split, so a change later reverted inside the range
		// still counts as an edit, as `log -1 -- <path>` will see it.
		// Names are read NUL-framed: -z prints every path verbatim, so a
		// name Git would C-quote (non-ASCII, `"`, `\`) still matches.
		if out, err := git.Output(root, "log", "-z", "-m", "--no-renames", "--name-only", "--format=", e.head+".."+head); err == nil {
			changed := strings.Split(out, "\x00")
			for rel, t := range e.edits {
				if !touches(changed, rel) {
					next.edits[rel] = t
				}
			}
		}
	}
	if editMemo.entries == nil {
		editMemo.entries = make(map[string]*editMemoEntry, 1)
	}
	editMemo.entries[root] = next
	return next
}

// touches reports whether any changed path is rel or lies under it.
func touches(changed []string, rel string) bool {
	rel = filepath.ToSlash(rel)
	for _, p := range changed {
		if p == rel || strings.HasPrefix(p, rel+"/") {
			return true
		}
	}
	return false
}

// editMemo caches definition-edit times per bureaucracy root. `git log
// -1 -- <path>` is a pure function of the commit graph reachable from
// HEAD, so while HEAD holds still the cached answer is exact. When HEAD
// moves ahead, only the definitions a new commit touched re-walk; a
// rebase or reset drops the root's whole map. The walk is a path-limited
// trip back through the whole journal (~70ms per chore on a long one)
// and LoadAll runs it per definition on every board gather, so this memo
// is what keeps the board cheap after a commit. HEAD lives in the value
// so a move replaces the entry, and the lock is held across the walk so
// concurrent misses cost one walk.
var editMemo struct {
	sync.Mutex
	entries map[string]*editMemoEntry
}

type editMemoEntry struct {
	head  string
	edits map[string]time.Time
}

// walkDefinitionEdit is the uncached walk. A path with no commits is a
// successful walk returning the zero time — exact for this HEAD, so the
// memo keeps it. Only a failed git invocation returns an error, which
// the memo declines to store so a transient failure retries next call.
func walkDefinitionEdit(root, head, rel string) (time.Time, error) {
	out, err := git.Output(root, "log", "-1", "--format=%ct", head, "--", rel)
	if err != nil {
		return time.Time{}, err
	}
	sec, err := time.ParseDuration(strings.TrimSpace(out) + "s")
	if err != nil {
		return time.Time{}, nil
	}
	return time.Unix(int64(sec/time.Second), 0).UTC(), nil
}
