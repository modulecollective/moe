// Package scratch owns the private temporary directory MoE hands one
// agent invocation as its TMPDIR, and the removal of that directory
// once the agent returns.
//
// Only the directory this package created is ever removed. Dir holds
// it open from creation and, at removal, refuses a path that no longer
// names that same directory (a replacement or a symlink swapped in)
// and, on Linux, a tree with a mount at or below it. os.RemoveAll
// removes symlinks inside the tree as links and never follows them.
// The tree is assumed quiescent: the agent that wrote it has returned.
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
// or a tree with a mount at or below it, is left in place and reported.
func (d *Dir) Remove() error {
	d.once.Do(func() {
		d.err = d.remove()
		d.held.Close()
	})
	return d.err
}

func (d *Dir) remove() error {
	held, err := d.held.Stat()
	if err != nil {
		return fmt.Errorf("scratch %s: %w", d.Path, err)
	}
	cur, err := os.Lstat(d.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("scratch %s: %w", d.Path, err)
	}
	if !os.SameFile(held, cur) {
		return fmt.Errorf("scratch %s: replaced after it was created; left in place", d.Path)
	}
	if err := checkMounts(d.Path); err != nil {
		return fmt.Errorf("scratch %s: %w; left in place", d.Path, err)
	}
	if err := os.RemoveAll(d.Path); err != nil {
		return fmt.Errorf("scratch %s: %w", d.Path, err)
	}
	return nil
}
