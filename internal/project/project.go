// Package project registers target repos as submodules of the bureaucracy.
//
// Registration is a single atomic operation: detect the remote's default
// branch, add it as a submodule under projects/<id>/src/, write
// project.json beside it, and commit both on main (see docs/concepts.md
// §"Bureaucracy Repo And Target Repos"). The command lives on main
// because project registration is settled state, not a run.
//
// The submodule nests one level deep (projects/<id>/src/) so that
// projects/<id>/ itself is a plain bureaucracy-tracked directory that
// can hold project.json and the runs/ tree alongside the submodule
// checkout. A submodule at projects/<id>/ directly would prevent git
// from tracking any sibling files under the same path — the whole
// directory would be a single gitlink entry.
package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/refusal"
)

// Metadata is the on-disk shape of projects/<id>/project.json.
//
// The id doubles as the project's display name — there is no separate Name
// field. One name, derived from the URL, used everywhere.
type Metadata struct {
	ID string `json:"id"`
	// Mode is a retired per-project cap on the clock, kept so a
	// project.json that still carries one reads and rewrites unchanged.
	// The docket decides what the clock may start; nothing reads this.
	Mode string `json:"mode,omitempty"`
	// Ship is how a finished run lands here — see ship.go. Absent means
	// pr; new registrations explicitly store merge.
	Ship string `json:"ship,omitempty"`
	// Keep malformed limits readable for other project operations. Repair validates the committed field separately.
	CIRepairLimit json.RawMessage `json:"ci_repair_limit,omitempty"`
	Submodule     string          `json:"submodule"`
	Remote        string          `json:"remote"`
	DefaultBranch string          `json:"default_branch"`
	Created       string          `json:"created"`
}

// Options carries optional user-supplied fields for Register.
type Options struct {
	// Now is injected for deterministic tests. Defaults to time.Now.
	Now func() time.Time
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// SubmoduleDir returns the path (relative to the bureaucracy root) of
// the project's submodule checkout — projects/<id>/src/. One function so
// callers don't re-spell the "src" convention.
func SubmoduleDir(id string) string {
	return filepath.Join("projects", id, "src")
}

// Dir returns the path (relative to the bureaucracy root) of the
// project's state directory — projects/<id>/, which holds project.json,
// runs/, and the submodule subdirectory.
func Dir(id string) string {
	return filepath.Join("projects", id)
}

// Register adds the repo at url as a submodule of the bureaucracy at root and
// writes projects/<id>/project.json. The remote must be a Git URL or an
// absolute local path.
func Register(root, url string, opts Options) (*Metadata, error) {
	if err := validateRemote(url); err != nil {
		return nil, fmt.Errorf("project: %w", err)
	}
	id, err := deriveID(url)
	if err != nil {
		return nil, err
	}
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("project: derived id %q from %q must match %s", id, url, idPattern)
	}

	submodulePath := SubmoduleDir(id)
	projectJSONPath := filepath.Join(Dir(id), "project.json")

	if _, err := os.Stat(filepath.Join(root, submodulePath)); err == nil {
		return nil, fmt.Errorf("project: %s already exists", submodulePath)
	}
	if _, err := os.Stat(filepath.Join(root, projectJSONPath)); err == nil {
		return nil, fmt.Errorf("project: %s already exists", projectJSONPath)
	}

	branch, err := detectDefaultBranch(url)
	if err != nil {
		return nil, err
	}

	if err := git.Run(root, "submodule", "add", "-b", branch, "--", url, submodulePath); err != nil {
		return nil, fmt.Errorf("project: git submodule add: %w", err)
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}
	md := &Metadata{
		ID:            id,
		Ship:          string(ShipMerge),
		Submodule:     submodulePath,
		Remote:        url,
		DefaultBranch: branch,
		Created:       now().Local().Format("2006-01-02"),
	}

	if err := writeJSON(filepath.Join(root, projectJSONPath), md); err != nil {
		return nil, err
	}

	if err := git.Run(root, "add", ".gitmodules", submodulePath, projectJSONPath); err != nil {
		return nil, fmt.Errorf("project: git add: %w", err)
	}
	msg := fmt.Sprintf("Register project %s", id)
	if err := git.Run(root, "commit", "-m", msg); err != nil {
		return nil, fmt.Errorf("project: git commit: %w", err)
	}

	return md, nil
}

// ListWarning describes one entry under projects/ that exists but
// couldn't be parsed. Returned alongside the valid entries from List
// so the caller (e.g. `moe project list`) can render skip warnings
// without the scan deciding output format.
type ListWarning struct {
	ID  string
	Err error
}

// List walks projects/ under root and returns the parsed Metadata of
// every entry that carries a readable project.json. Entries lacking a
// project.json are silently skipped — projects/<id>/ exists as a plain
// directory only when the project is registered, so its absence just
// means "not a registered project here." Entries whose project.json is
// unreadable or unparseable surface as warnings; the rest of the scan
// still succeeds. Results are sorted by id (os.ReadDir guarantees
// filename order, which is the id namespace).
func List(root string) ([]*Metadata, []ListWarning, error) {
	entries, err := os.ReadDir(filepath.Join(root, "projects"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("project: read projects/: %w", err)
	}
	var mds []*Metadata
	var warnings []ListWarning
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		if !ValidID(id) {
			// A retired root project the operator has not removed yet.
			continue
		}
		path := filepath.Join(root, "projects", id, "project.json")
		b, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			warnings = append(warnings, ListWarning{ID: id, Err: err})
			continue
		}
		md := &Metadata{}
		if err := json.Unmarshal(b, md); err != nil {
			warnings = append(warnings, ListWarning{ID: id, Err: err})
			continue
		}
		mds = append(mds, md)
	}
	return mds, warnings, nil
}

// Load reads projects/<id>/project.json and returns the resolved Metadata.
// Used by commands that operate against a registered project (e.g. push)
// to resolve Remote, DefaultBranch, and Submodule without re-deriving.
func Load(root, id string) (*Metadata, error) {
	if !ValidID(id) {
		return nil, fmt.Errorf("project: id %q must match %s", id, idPattern)
	}
	path := filepath.Join(root, Dir(id), "project.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("project: read %s: %w", path, err)
	}
	md := &Metadata{}
	if err := json.Unmarshal(b, md); err != nil {
		return nil, fmt.Errorf("project: parse %s: %w", path, err)
	}
	if md.Remote == "" {
		return nil, fmt.Errorf("project: %s has no remote", path)
	}
	return md, nil
}

// LoadTarget loads a requested project for a mutation. Only an absent
// record establishes that the requested project is unavailable.
func LoadTarget(root, id string) (*Metadata, error) {
	md, err := Load(root, id)
	if errors.Is(err, os.ErrNotExist) {
		return nil, refusal.Mark(err)
	}
	return md, err
}

// deriveID extracts a project id from the last path component of a repo URL,
// stripping a trailing .git.
func deriveID(url string) (string, error) {
	trimmed := strings.TrimSuffix(strings.TrimRight(url, "/"), ".git")
	// Handle both scp-style (git@host:owner/repo) and URL-style remotes.
	if i := strings.LastIndexAny(trimmed, "/:"); i >= 0 {
		trimmed = trimmed[i+1:]
	}
	trimmed = strings.ToLower(trimmed)
	if trimmed == "" {
		return "", fmt.Errorf("project: cannot derive id from %q", url)
	}
	return trimmed, nil
}

// RegisteredRemote returns the saved endpoint for operations that need to
// contact it. Older records can still be loaded for local-only operations.
func (md *Metadata) RegisteredRemote() (string, error) {
	if err := validateRemote(md.Remote); err != nil {
		return "", fmt.Errorf("project: update the remote in %s: %w", filepath.Join(Dir(md.ID), "project.json"), err)
	}
	return md.Remote, nil
}

func validateRemote(remote string) error {
	colon, slash := strings.IndexByte(remote, ':'), strings.IndexByte(remote, '/')
	// Git recognizes URLs and scp-style remotes by a colon before any slash.
	if filepath.IsAbs(remote) || (colon >= 0 && (slash < 0 || colon < slash)) {
		return nil
	}
	return fmt.Errorf("relative local repository path %q. Use an absolute local path or Git remote URL", remote)
}

// detectDefaultBranch asks the remote which ref HEAD points at, so we don't
// have to guess "main" vs "master" vs something else.
func detectDefaultBranch(url string) (string, error) {
	branch, err := git.LsRemoteDefault(url)
	if err != nil {
		return "", fmt.Errorf("project: %w", err)
	}
	return branch, nil
}

// Unregister is the inverse of Register: remove the submodule, delete
// projects/<id>/, and commit. Refuses if projects/<id>/ holds a runs/
// tree — that signals active work the caller probably didn't mean to
// throw away.
func Unregister(root, id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("project: id %q must match %s", id, idPattern)
	}
	submodulePath := SubmoduleDir(id)
	projectDir := Dir(id)
	projectJSONPath := filepath.Join(projectDir, "project.json")

	if _, err := os.Stat(filepath.Join(root, projectJSONPath)); err != nil {
		return fmt.Errorf("project: %s not registered (%s missing)", id, projectJSONPath)
	}

	// Refuse if any run dir exists under projects/<id>/runs/ — active
	// work should be cleaned up (or the run scrapped) before tearing the
	// project down.
	runsDir := filepath.Join(root, projectDir, "runs")
	if entries, err := os.ReadDir(runsDir); err == nil && len(entries) > 0 {
		return fmt.Errorf("project: %s has %d run(s) — remove them manually first", filepath.Join(projectDir, "runs"), len(entries))
	}

	// `git rm` handles both .gitmodules bookkeeping and the working-tree
	// removal of the submodule in one shot. `submodule deinit` clears the
	// active-config entry so the submodule isn't left half-registered.
	if err := git.Run(root, "submodule", "deinit", "-f", "--", submodulePath); err != nil {
		return fmt.Errorf("project: git submodule deinit: %w", err)
	}
	if err := git.Run(root, "rm", "-f", submodulePath); err != nil {
		return fmt.Errorf("project: git rm submodule: %w", err)
	}
	// Leftover git metadata for the submodule; not tracked, so git won't
	// clean it for us.
	if err := os.RemoveAll(filepath.Join(root, ".git", "modules", "projects", id, "src")); err != nil {
		return fmt.Errorf("project: remove .git/modules/projects/%s/src: %w", id, err)
	}

	if err := git.Run(root, "rm", "-f", projectJSONPath); err != nil {
		return fmt.Errorf("project: git rm project.json: %w", err)
	}
	// projects/<id>/ is now empty; git doesn't track directories, so delete it ourselves.
	if err := os.Remove(filepath.Join(root, projectDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("project: remove %s: %w", projectDir, err)
	}

	msg := fmt.Sprintf("Unregister project %s", id)
	if err := git.Run(root, "commit", "-m", msg); err != nil {
		return fmt.Errorf("project: git commit: %w", err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}
