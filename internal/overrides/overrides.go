// Package overrides owns the bureaucracy-wide operator overrides: the switch
// that holds new automatic sweeps and the global default agent. Both live in
// one tracked record at the root with no clock; a setting holds until the
// operator changes it. Permanent model policy remains in the model stylesheet.
package overrides

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/repolock"
)

const FileName = "overrides.json"

// legacyFiles are the expiring records this file replaced. They are never
// read; the first committed write removes whichever of them are tracked.
var legacyFiles = []string{"serve-pause.json", "agent-default.json"}

var ErrStale = errors.New("overrides changed; refresh and try again")
var ErrRollback = errors.New("overrides rollback failed")

// State is the record. A key is present only while its override is set, so
// {"revision": 7} means sweeps on and stylesheet agents.
type State struct {
	Revision     int    `json:"revision"`
	SweepsPaused bool   `json:"sweeps_paused,omitempty"`
	Agent        string `json:"agent,omitempty"`
}

// Read treats only a missing file as no overrides.
func Read(root string) (State, error) {
	b, err := os.ReadFile(filepath.Join(root, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("overrides: %w", err)
	}
	var s State
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	err = d.Decode(&s)
	if err == nil {
		var rest any
		if e := d.Decode(&rest); e != io.EOF {
			err = errors.New("expected one JSON record")
		}
	}
	// A JSON null must not silently masquerade as a reset record.
	if err == nil && (len(bytes.TrimSpace(b)) == 0 || bytes.TrimSpace(b)[0] != '{') {
		err = errors.New("expected an object")
	}
	if err == nil && s.Revision < 1 {
		err = errors.New("invalid revision")
	}
	if err == nil {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(b, &fields)
		for name, value := range fields {
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				err = fmt.Errorf("%s must not be null", name)
			}
		}
	}
	if err == nil && s.Agent != "" {
		_, err = agent.Get(s.Agent)
	}
	if err != nil {
		return State{}, fmt.Errorf("overrides %s: %w", FileName, err)
	}
	return s, nil
}

// PauseSummary names the admission brake without implying current work
// stopped.
func (s State) PauseSummary() string {
	if s.SweepsPaused {
		return "new automatic sweeps paused"
	}
	return "new automatic sweeps unpaused"
}

// AgentSummary describes the default, not the backend of any executing run.
// A force override is known only for the process rendering this text.
func (s State) AgentSummary() string {
	label := "Default: stylesheet"
	if s.Agent != "" {
		label = "Default: " + strings.ToUpper(s.Agent[:1]) + s.Agent[1:]
	}
	if force := os.Getenv("MOE_FORCE_AGENT"); force != "" {
		label += " (this process forces " + force + ")"
	}
	return label
}

// Check serializes admission with the writer, including a rollback. The lock
// ends before any host or process work; success admits this sweep and its ride.
func Check(root string) error {
	return repolock.With(root, repolock.Options{Purpose: "automatic sweep admission"}, func() error {
		s, err := Read(root)
		if err != nil {
			return err
		}
		if s.SweepsPaused {
			return errors.New(s.PauseSummary())
		}
		return nil
	})
}

// SetSweepsPaused locks and commits the sweep switch. expected is nil for a
// CLI invocation, or the revision displayed by a web/UI control.
func SetSweepsPaused(root string, paused bool, expected *int) (State, error) {
	label := "sweeps on"
	if paused {
		label = "sweeps paused"
	}
	return update(root, expected, label, func(s *State) bool {
		if s.SweepsPaused == paused {
			return false
		}
		s.SweepsPaused = paused
		return true
	})
}

// SetAgent locks and commits the global default agent; "" returns to the
// stylesheet. expected is as for SetSweepsPaused.
func SetAgent(root, name string, expected *int) (State, error) {
	if name != "" {
		if _, err := agent.Get(name); err != nil {
			return State{}, err
		}
	}
	label := "agent " + name
	if name == "" {
		label = "agent stylesheet"
	}
	return update(root, expected, label, func(s *State) bool {
		if s.Agent == name {
			return false
		}
		s.Agent = name
		return true
	})
}

// snapshot is one path's worktree bytes and index entry before a write.
type snapshot struct {
	path    string
	body    []byte
	existed bool
	index   string
}

func (p snapshot) restore(root string) error {
	full := filepath.Join(root, p.path)
	var file error
	if p.existed {
		file = atomicfile.Write(full, p.body, 0o644)
	} else if e := os.Remove(full); !errors.Is(e, os.ErrNotExist) {
		file = e
	}
	var stage error
	if f := strings.Fields(p.index); len(f) >= 2 {
		stage = git.Run(root, "update-index", "--add", "--cacheinfo", f[0]+","+f[1]+","+p.path)
	} else {
		stage = git.Run(root, "update-index", "--force-remove", "--", p.path)
	}
	return errors.Join(file, stage)
}

// update is the one transaction behind every setter: lock, refuse a dirty
// tracked tree, read, let edit change the state (false means it already
// matches, a no-op with no commit even on an older revision), refuse a stale
// revision, write, remove tracked legacy records, and commit exactly those
// paths. A failed write or commit restores every path in worktree and index.
func update(root string, expected *int, label string, edit func(*State) bool) (State, error) {
	var result State
	err := repolock.With(root, repolock.Options{Purpose: "overrides"}, func() error {
		entries, err := git.Status(root)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.Untracked() {
				return fmt.Errorf("overrides: tracked tree is dirty: %s", e.Path)
			}
		}
		s, err := Read(root)
		if err != nil {
			return err
		}
		result = s
		next := s
		if !edit(&next) {
			return nil
		}
		if expected != nil && *expected != s.Revision {
			return ErrStale
		}
		next.Revision = s.Revision + 1
		paths := []string{FileName}
		tracked, err := git.Output(root, append([]string{"ls-files", "--"}, legacyFiles...)...)
		if err != nil {
			return err
		}
		removed := strings.Fields(tracked)
		paths = append(paths, removed...)
		var snaps []snapshot
		for _, p := range paths {
			body, readErr := os.ReadFile(filepath.Join(root, p))
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				return readErr
			}
			index, err := git.Output(root, "ls-files", "-s", "--", p)
			if err != nil {
				return err
			}
			snaps = append(snaps, snapshot{path: p, body: body, existed: readErr == nil, index: index})
		}
		body, err := json.MarshalIndent(next, "", "  ")
		if err != nil {
			return err
		}
		err = atomicfile.Write(filepath.Join(root, FileName), append(body, '\n'), 0o644)
		if err == nil {
			err = git.Run(root, "add", "--", FileName)
		}
		if err == nil && len(removed) > 0 {
			err = git.Run(root, append([]string{"rm", "-q", "--"}, removed...)...)
		}
		if err == nil {
			err = git.Run(root, append([]string{"commit", "-m", "Set override: " + label, "--"}, paths...)...)
		}
		if err != nil {
			var undo []error
			for _, p := range snaps {
				undo = append(undo, p.restore(root))
			}
			if u := errors.Join(undo...); u != nil {
				return errors.Join(err, fmt.Errorf("%w: %w", ErrRollback, u))
			}
			return fmt.Errorf("overrides: nothing recorded: %w", err)
		}
		result = next
		return nil
	})
	return result, err
}
