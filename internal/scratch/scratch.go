// Package scratch owns the private temporary directory MoE hands one
// agent invocation as its TMPDIR, and the removal of that directory
// once the agent returns.
//
// Only the directory this package created is ever removed. Dir holds
// it open from creation and, at removal, refuses a path that no longer
// names that same directory (a replacement or a symlink swapped in)
// and, on Linux, a tree with a mount at or below it. os.RemoveAll
// removes symlinks inside the tree as links and never follows them.
// When a directory in the tree lacks owner write or search permission
// (a Go module cache, a copied read-only tree) and removal fails on
// it, Remove repeats those checks, gives each directory in the tree
// the missing owner bits through a handle opened inside the tree, and
// tries once more. It never changes a file's mode or anything outside
// the tree. The tree is assumed quiescent: the agent that wrote it has
// returned.
package scratch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// Dir is one invocation's private scratch directory.
type Dir struct {
	// Path is the directory's absolute path.
	Path string
	held *os.File
	once sync.Once
	err  error
}

// New makes a fresh 0700 directory with a short name under /tmp,
// falling back to the process's temp directory when /tmp is not
// writable (a surrounding sandbox can make it read-only).
func New() (*Dir, error) {
	d, err := NewIn("/tmp")
	if err == nil {
		return d, nil
	}
	if alt := os.TempDir(); filepath.Clean(alt) != "/tmp" {
		d, altErr := NewIn(alt)
		if altErr == nil {
			return d, nil
		}
		err = errors.Join(err, altErr)
	}
	return nil, fmt.Errorf("allocate agent scratch: %w", err)
}

// NewIn makes a fresh 0700 directory under parent.
func NewIn(parent string) (*Dir, error) {
	parent, err := filepath.Abs(parent)
	if err != nil {
		return nil, err
	}
	// Resolve the parent so the mount check compares against the
	// path the kernel's mount table names.
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		parent = resolved
	}
	path, err := os.MkdirTemp(parent, "moe-")
	if err != nil {
		return nil, err
	}
	held, err := os.Open(path)
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	return &Dir{Path: path, held: held}, nil
}

// Remove deletes the directory and everything under it. It runs once;
// later calls return the first result. A directory already gone is
// not an error. A path that no longer names the directory New made,
// or a tree with a mount at or below it, is left in place and reported,
// with no mode changed. A permission failure is retried once after
// restoring owner write and search on the tree's directories.
func (d *Dir) Remove() error {
	d.once.Do(func() {
		d.err = d.remove()
		d.held.Close()
	})
	return d.err
}

func (d *Dir) remove() error {
	if gone, err := d.check(); gone || err != nil {
		if err != nil {
			return fmt.Errorf("scratch %s: %w; left in place", d.Path, err)
		}
		return nil
	}
	cause := os.RemoveAll(d.Path)
	if cause == nil {
		return nil
	}
	if !errors.Is(cause, fs.ErrPermission) {
		return fmt.Errorf("scratch %s: %w", d.Path, cause)
	}
	// A directory without owner write or search permission (a Go module
	// cache, a copied read-only tree) stops unlinking beneath it. Give
	// every directory in the tree those bits back, then try once more.
	if gone, err := d.check(); gone || err != nil {
		if err != nil {
			return fmt.Errorf("scratch %s: %w; before restoring permissions: %w; left in place", d.Path, cause, err)
		}
		return nil
	}
	if err := d.restore(); err != nil {
		if errors.Is(err, errReplaced) {
			return fmt.Errorf("scratch %s: %w; restoring permissions: %w; left in place", d.Path, cause, err)
		}
		return fmt.Errorf("scratch %s: %w; restoring permissions: %w", d.Path, cause, err)
	}
	if err := os.RemoveAll(d.Path); err != nil {
		return fmt.Errorf("scratch %s: %w; retry after restoring permissions: %w", d.Path, cause, err)
	}
	return nil
}

var errReplaced = errors.New("replaced after it was created")

// check reports whether d.Path still names the directory New made and
// has no mount at or below it. A path that no longer exists is gone.
func (d *Dir) check() (gone bool, err error) {
	held, err := d.held.Stat()
	if err != nil {
		return false, err
	}
	cur, err := os.Lstat(d.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !os.SameFile(held, cur) {
		return false, errReplaced
	}
	return false, checkMounts(d.Path)
}

// restore adds owner write and search permission to every directory in
// the tree, top down, starting with the held root. It opens each
// directory relative to the checked root, confirms the handle is the
// entry it listed, and changes only directory handles: symlinks are
// never followed, and files (which may be hard-linked from outside
// scratch) keep their modes.
func (d *Dir) restore() error {
	if err := addOwnerAccess(d.held); err != nil {
		return err
	}
	held, err := d.held.Stat()
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(d.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	return restoreDir(root, ".", held)
}

// restoreDir opens name under root, requires it to be the directory
// want describes, restores its owner access and recurses into its
// subdirectories. Each handle is closed before its children are opened.
func restoreDir(root *os.Root, name string, want fs.FileInfo) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	entries, err := func() ([]fs.DirEntry, error) {
		defer f.Close()
		got, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if !os.SameFile(want, got) {
			if name == "." {
				return nil, errReplaced
			}
			return nil, fmt.Errorf("%s: %w", name, errReplaced)
		}
		if err := addOwnerAccess(f); err != nil {
			return nil, err
		}
		return f.ReadDir(-1)
	}()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		child := filepath.Join(name, e.Name())
		info, err := root.Lstat(child)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			continue
		}
		if err := restoreDir(root, child, info); err != nil {
			return err
		}
	}
	return nil
}

// addOwnerAccess adds whichever of owner write and search f lacks,
// keeping every other mode bit.
func addOwnerAccess(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&0o300 == 0o300 {
		return nil
	}
	return f.Chmod(fi.Mode() | 0o300)
}
