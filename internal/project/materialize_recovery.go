package project

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/git"
)

// MaterializeCleanup holds private directories with residue from an interrupted
// init. Remove them after releasing the lock that protects the checkout.
type MaterializeCleanup struct {
	dirs []string
}

func (c *MaterializeCleanup) Remove() error {
	var result error
	for _, dir := range c.dirs {
		if err := os.RemoveAll(dir); err != nil {
			result = errors.Join(result, fmt.Errorf("remove quarantined init residue %s: %w", dir, err))
		}
	}
	return result
}

func (c *MaterializeCleanup) quarantine(parent string) (string, error) {
	dir, err := os.MkdirTemp(parent, "materialize-rollback-")
	if err == nil {
		c.dirs = append(c.dirs, dir)
	}
	return dir, err
}

type materializeSnapshot struct {
	root, mount, gitDir, storePath string
	mountInfo, gitDirInfo          os.FileInfo
	store                          *moduleStore
	locks                          transferLocks
}

// moduleStore preserves an existing entry's identity. For a Git directory
// children covers only its nested modules container. In a name namespace it
// covers all entries, including intermediate directories for names with slashes.
type moduleStore struct {
	info     os.FileInfo
	repo     bool
	children map[string]*moduleStore
}

func snapshotMaterialize(root, rel string) (*materializeSnapshot, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	mount := filepath.Join(root, rel)
	mountInfo, err := physicalDirectory(mount)
	if err != nil {
		return nil, err
	}
	name, err := registeredModuleName(root, rel)
	if err != nil {
		return nil, err
	}
	locks := make(transferLocks)
	gitDir, err := locks.addCheckout(root, superprojectLocks)
	if err != nil {
		return nil, err
	}
	gitDirInfo, err := physicalDirectory(gitDir)
	if err != nil {
		return nil, err
	}
	// Submodule stores are relative to this worktree's Git directory, which
	// can differ from both root/.git and the common Git directory.
	storePath := filepath.Join(gitDir, "modules", name)
	for path := storePath; path != gitDir; path = filepath.Dir(path) {
		if _, err := physicalDirectory(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	store, err := snapshotModuleStore(storePath, true, locks, checkoutLocks)
	if err != nil {
		return nil, err
	}
	return &materializeSnapshot{
		root: root, mount: mount, gitDir: gitDir, storePath: storePath,
		mountInfo: mountInfo, gitDirInfo: gitDirInfo, store: store, locks: locks,
	}, nil
}

func registeredModuleName(root, rel string) (string, error) {
	out, err := git.Output(root, "config", "--file", ".gitmodules", "--null", "--get-regexp", "^submodule\\..*\\.path$")
	if err != nil {
		return "", err
	}
	var name string
	for record := range strings.SplitSeq(out, "\x00") {
		key, path, ok := strings.Cut(record, "\n")
		if !ok || path != rel {
			continue
		}
		if name != "" {
			return "", fmt.Errorf("ambiguous submodule name for %s", rel)
		}
		name = strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
	}
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." {
		return "", fmt.Errorf("cannot resolve a local submodule name for %s", rel)
	}
	return name, nil
}

func snapshotModuleStore(path string, repo bool, locks transferLocks, area lockArea) (*moduleStore, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("uncertain module store at symbolic link %s", path)
	}
	node := &moduleStore{info: info, repo: repo, children: make(map[string]*moduleStore)}
	if !info.IsDir() {
		return node, nil
	}
	if node.repo {
		if err := locks.add(path, area); err != nil {
			return nil, err
		}
		node.children["modules"], err = snapshotModuleStore(filepath.Join(path, "modules"), false, locks, area)
		return node, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		child := filepath.Join(path, entry.Name())
		// Git initializes HEAD or config before starting the transport. An
		// unborn repo still has these files. Slash-separated name prefixes
		// are plain directories, with neither Git file.
		isRepo, err := isModuleGitDir(child, entry)
		if err != nil {
			return nil, err
		}
		node.children[entry.Name()], err = snapshotModuleStore(child, isRepo, locks, area)
		if err != nil {
			return nil, err
		}
	}
	return node, nil
}

func isModuleGitDir(path string, entry os.DirEntry) (bool, error) {
	if !entry.IsDir() {
		return false, nil
	}
	for _, marker := range []string{"HEAD", "config"} {
		info, err := os.Lstat(filepath.Join(path, marker))
		if err == nil && !info.IsDir() {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func physicalDirectory(path string) (os.FileInfo, error) {
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	if physical != path {
		return nil, fmt.Errorf("directory %s resolves to %s", path, physical)
	}
	info, err := os.Lstat(path)
	if err == nil && !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", path)
	}
	return info, err
}

func checkDirectory(path string, before os.FileInfo) error {
	now, err := physicalDirectory(path)
	if err != nil {
		return err
	}
	if !os.SameFile(before, now) {
		return fmt.Errorf("directory %s changed identity", path)
	}
	return nil
}

// restore runs after the cancelled Git process group has stopped and while the
// same caller still owns the checkout. Unknown paths stay in place.
func (s *materializeSnapshot) restore(cleanup *MaterializeCleanup) error {
	var mountErr error
	if err := s.restoreMount(cleanup); err != nil {
		mountErr = fmt.Errorf("restore empty mount %s: %w", s.mount, err)
	}
	if err := checkDirectory(s.gitDir, s.gitDirInfo); err != nil {
		return errors.Join(mountErr, fmt.Errorf("retain module store %s: %w", s.storePath, err))
	}
	return errors.Join(mountErr, s.store.restore(s.storePath, s.gitDir, cleanup))
}

func (s *materializeSnapshot) restoreMount(cleanup *MaterializeCleanup) error {
	if err := checkDirectory(s.mount, s.mountInfo); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.mount)
	if err != nil || len(entries) == 0 {
		return err
	}
	parent := filepath.Join(s.root, ".moe")
	if _, err := physicalDirectory(parent); err != nil {
		return err
	}
	scratch, err := cleanup.quarantine(parent)
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		result = errors.Join(result, os.Rename(filepath.Join(s.mount, entry.Name()), filepath.Join(scratch, entry.Name())))
	}
	return result
}

func (s *moduleStore) restore(path, gitDir string, cleanup *MaterializeCleanup) error {
	now, err := os.Lstat(path)
	if s == nil && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("retain module store %s: %w", path, err)
	}
	if s == nil {
		if _, err := physicalDirectory(path); err != nil {
			return fmt.Errorf("retain new module store %s: %w", path, err)
		}
		scratch, err := cleanup.quarantine(gitDir)
		if err != nil {
			return fmt.Errorf("quarantine module store %s: %w", path, err)
		}
		return os.Rename(path, filepath.Join(scratch, "store"))
	}
	if !os.SameFile(s.info, now) {
		return fmt.Errorf("retain module store %s: identity changed", path)
	}
	if !s.info.IsDir() {
		return nil
	}
	if s.repo {
		return s.children["modules"].restore(filepath.Join(path, "modules"), gitDir, cleanup)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		result = errors.Join(result, s.children[entry.Name()].restore(filepath.Join(path, entry.Name()), gitDir, cleanup))
	}
	return result
}
