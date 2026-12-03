package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/git"
)

// Pointer transfers can be killed during local writes. Under repolock and the
// checkout's single-writer contract, a newly appearing temporary file in an
// inventoried Git directory belongs to the transfer. Existing paths and
// directories of uncertain identity do not give that proof.
type transferLocks map[string]lockInventory

type lockInventory struct {
	area     lockArea
	snapshot *lockDirectory
}

type lockDirectory struct {
	info     os.FileInfo
	existing map[string]bool
	children map[string]*lockDirectory
}

// Git stages a replacement for packed-refs here before renaming it into place.
const packedRefsTemp = "packed-refs.new"

type lockArea int

const (
	checkoutLocks lockArea = iota
	fetchLocks
	superprojectLocks
	refsLocks
	reftableLocks
)

func (s transferLocks) add(dir string, area lockArea) error {
	if _, ok := s[dir]; ok {
		return nil
	}
	if _, err := physicalDirectory(dir); err != nil {
		return err
	}
	snapshot, err := snapshotLockDirectory(dir, area)
	if err != nil {
		return err
	}
	if snapshot == nil {
		return fmt.Errorf("Git directory %s disappeared during inventory", dir)
	}
	s[dir] = lockInventory{area, snapshot}
	return nil
}

// addCheckout includes the common directory for linked worktrees. Git stores
// refs and shared config there, and HEAD and index in the worktree gitdir.
func (s transferLocks) addCheckout(checkout string, area lockArea) (string, error) {
	dir, err := resolveGitDirectory(checkout, "--git-dir")
	if err != nil {
		return "", err
	}
	common, err := resolveGitDirectory(checkout, "--git-common-dir")
	if err != nil {
		return "", err
	}
	return dir, errors.Join(s.add(dir, area), s.add(common, area))
}

func resolveGitDirectory(checkout, flag string) (string, error) {
	out, err := git.Output(checkout, "rev-parse", "--path-format=absolute", flag)
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(out, "\n")
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("cannot resolve Git directory for %s", checkout)
	}
	return filepath.EvalSymlinks(path)
}

func snapshotLockDirectory(path string, area lockArea) (*lockDirectory, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s := &lockDirectory{info: info, existing: make(map[string]bool), children: make(map[string]*lockDirectory)}
	if !info.IsDir() {
		return s, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if area.isTemporary(name) {
			s.existing[name] = true
		}
		if childArea, ok := area.child(entry); ok {
			child, err := snapshotLockDirectory(filepath.Join(path, name), childArea)
			if err != nil {
				return nil, err
			}
			s.children[name] = child
		}
	}
	return s, nil
}

func (area lockArea) isTemporary(name string) bool {
	if name == packedRefsTemp {
		return area == fetchLocks || area == checkoutLocks
	}
	switch area {
	case refsLocks:
		return strings.HasSuffix(name, ".lock")
	case reftableLocks:
		return name == "tables.list.lock"
	case superprojectLocks:
		// Submodule init registers URLs here. It never updates the
		// bureaucracy's refs, which its journal pusher may be writing.
		return name == "config.lock" || name == "config.worktree.lock"
	case fetchLocks:
		return name == "shallow.lock" || name == "packed-refs.lock" || name == "FETCH_HEAD.lock"
	default:
		switch name {
		case "HEAD.lock", "config.lock", "config.worktree.lock", "index.lock",
			"shallow.lock", "packed-refs.lock", "FETCH_HEAD.lock", "ORIG_HEAD.lock":
			return true
		}
		return false
	}
}

func (area lockArea) child(entry os.DirEntry) (lockArea, bool) {
	if area == refsLocks {
		return refsLocks, !area.isTemporary(entry.Name()) && (entry.IsDir() || entry.Type()&os.ModeSymlink != 0)
	}
	if area == checkoutLocks || area == fetchLocks {
		switch entry.Name() {
		case "refs":
			return refsLocks, true
		case "reftable":
			return reftableLocks, true
		}
	}
	return 0, false
}

func (s transferLocks) restore() error {
	var result error
	for dir, inventory := range s {
		if err := checkDirectory(dir, inventory.snapshot.info); err != nil {
			result = errors.Join(result, fmt.Errorf("retain Git locks in %s: %w", dir, err))
			continue
		}
		result = errors.Join(result, inventory.snapshot.restore(dir, inventory.area))
	}
	return result
}

// Report a replacement that survived a failed transfer. Even a regular file
// may have been present before the transfer and belong to someone else.
func (s transferLocks) retainedPackedRefs() error {
	var result error
	for dir, inventory := range s {
		if !inventory.area.isTemporary(packedRefsTemp) || checkDirectory(dir, inventory.snapshot.info) != nil {
			continue
		}
		path := filepath.Join(dir, packedRefsTemp)
		if _, err := os.Lstat(path); err == nil {
			result = errors.Join(result, fmt.Errorf(
				"retained Git temporary file %s. Confirm Git is idle, set the file aside if confirmed stale, then retry moe sync", path))
		}
	}
	return result
}

func (s *lockDirectory) restore(path string, area lockArea) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect Git locks in %s: %w", path, err)
	}
	if !info.IsDir() || (s != nil && !os.SameFile(s.info, info)) {
		return fmt.Errorf("retain Git locks in %s: uncertain directory identity", path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("inspect Git locks in %s: %w", path, err)
	}
	var result error
	for _, entry := range entries {
		name := entry.Name()
		child := filepath.Join(path, name)
		if area.isTemporary(name) {
			if s != nil && s.existing[name] {
				continue
			}
			info, err := entry.Info()
			if err == nil {
				if !info.Mode().IsRegular() {
					err = errors.New("uncertain lock type")
				} else {
					err = os.Remove(child)
				}
			}
			if err != nil {
				result = errors.Join(result, fmt.Errorf("retain Git lock %s: %w", child, err))
			}
		} else if childArea, ok := area.child(entry); ok {
			var before *lockDirectory
			if s != nil {
				before = s.children[name]
			}
			result = errors.Join(result, before.restore(child, childArea))
		}
	}
	return result
}

// runPointerTransfer scopes interactive credential policy to this headless
// operation. Defer optional maintenance and commit-graph writes to ordinary
// Git invocations so recovery only has to cover transfer metadata.
func runPointerTransfer(ctx context.Context, dir string, locks transferLocks, args ...string) (string, error) {
	if ctx.Done() == nil {
		return git.Combined(dir, args...)
	}
	args = append([]string{"-c", "maintenance.auto=false", "-c", "fetch.writeCommitGraph=false"}, args...)
	out, err := git.CombinedHeadless(ctx, dir, args...)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		err = errors.Join(err, locks.restore())
	}
	if err != nil {
		err = errors.Join(err, locks.retainedPackedRefs())
	}
	return out, err
}

// FetchPointerOrigin fetches from the canonical checkout under repolock.
// Recursive fetch can also use retained nested Git directories, including
// those whose checkouts are empty.
func FetchPointerOrigin(ctx context.Context, checkout string) (string, error) {
	var locks transferLocks
	if ctx.Done() != nil {
		locks = make(transferLocks)
		if err := snapshotFetchLocks(checkout, locks); err != nil {
			return "", fmt.Errorf("prepare interrupted-fetch recovery: %w", err)
		}
	}
	return runPointerTransfer(ctx, checkout, locks, "fetch", "origin")
}

func snapshotFetchLocks(checkout string, locks transferLocks) error {
	dir, err := locks.addCheckout(checkout, fetchLocks)
	if err != nil {
		return err
	}
	if _, err := snapshotModuleStore(filepath.Join(dir, "modules"), false, locks, fetchLocks); err != nil {
		return err
	}
	// Older submodules can still keep a Git directory in the checkout rather
	// than the parent's modules directory. Include those if populated.
	if _, err := os.Lstat(filepath.Join(checkout, ".gitmodules")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	out, err := git.Output(checkout, "submodule", "foreach", "--quiet", "--recursive", `printf '%s\000' "$PWD"`)
	if err != nil {
		return err
	}
	for nested := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if nested == "" {
			continue
		}
		nestedDir, err := resolveGitDirectory(nested, "--git-dir")
		if err != nil {
			return err
		}
		if _, inventoried := locks[nestedDir]; inventoried {
			continue
		}
		common, err := resolveGitDirectory(nested, "--git-common-dir")
		if err != nil {
			return err
		}
		// A legacy embedded store is part of this checkout. An
		// unregistered gitfile pointing elsewhere does not give us
		// ownership of that other repository.
		if nestedDir != filepath.Join(nested, ".git") || common != nestedDir {
			return fmt.Errorf("uncertain nested module store %s for %s", nestedDir, nested)
		}
		if _, err := snapshotModuleStore(nestedDir, true, locks, fetchLocks); err != nil {
			return err
		}
	}
	return nil
}
