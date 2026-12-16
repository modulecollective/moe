package scratch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNewIsPrivateAndDistinct(t *testing.T) {
	a, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Remove()
	b, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Remove()
	if a.Path == b.Path {
		t.Fatalf("two allocations share %s", a.Path)
	}
	for _, d := range []*Dir{a, b} {
		fi, err := os.Stat(d.Path)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.IsDir() || fi.Mode().Perm() != 0o700 || !filepath.IsAbs(d.Path) {
			t.Fatalf("%s: mode %v", d.Path, fi.Mode())
		}
		if !strings.HasPrefix(filepath.Base(d.Path), "moe-") {
			t.Fatalf("unexpected name %s", d.Path)
		}
	}
}

func TestRemoveLeavesSiblingsAndLinkTargets(t *testing.T) {
	parent := t.TempDir()
	a, err := NewIn(parent)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewIn(parent)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "target")
	write(t, filepath.Join(outside, "keep"), "x")
	write(t, filepath.Join(a.Path, "nested", "deep", "f"), "y")
	write(t, filepath.Join(b.Path, "sibling"), "z")
	if err := os.Symlink(outside, filepath.Join(a.Path, "link")); err != nil {
		t.Fatal(err)
	}
	if err := a.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(a.Path); !os.IsNotExist(err) {
		t.Fatalf("scratch survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(b.Path, "sibling")); err != nil {
		t.Fatalf("sibling allocation touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatalf("symlink target followed: %v", err)
	}
	if err := a.Remove(); err != nil {
		t.Fatalf("second Remove: %v", err)
	}
	if err := b.Remove(); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveMissingIsFine(t *testing.T) {
	d, err := NewIn(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d.Path); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(); err != nil {
		t.Fatalf("missing scratch reported: %v", err)
	}
}

func TestRemoveSkipsReplacement(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			d, err := NewIn(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(d.Path); err != nil {
				t.Fatal(err)
			}
			keep := filepath.Join(d.Path, "keep")
			if kind == "directory" {
				write(t, keep, "replacement")
			} else {
				other := t.TempDir()
				write(t, filepath.Join(other, "keep"), "replacement")
				if err := os.Symlink(other, d.Path); err != nil {
					t.Fatal(err)
				}
			}
			err = d.Remove()
			if err == nil || !strings.Contains(err.Error(), d.Path) || !strings.Contains(err.Error(), "replaced") {
				t.Fatalf("replacement not reported: %v", err)
			}
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("replacement removed: %v", err)
			}
		})
	}
}

// chmod sets path's mode and, in test cleanup, makes it owner-writable
// and searchable again so t.TempDir can remove whatever survived.
func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
			os.Chmod(path, 0o700)
		}
	})
}

// needsPermissionFailure skips a test whose first removal attempt must
// fail on a read-only directory: root's removal succeeds regardless of
// directory modes, so the repair under test never runs.
func needsPermissionFailure(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("running as root — directory modes do not stop removal")
	}
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// readOnlyFixture is a populated directory outside scratch whose mode
// and contents Remove must not change.
type readOnlyFixture struct{ dir, file string }

func externalFixture(t *testing.T, parent string) readOnlyFixture {
	t.Helper()
	f := readOnlyFixture{dir: filepath.Join(parent, "external"), file: filepath.Join(parent, "hardlinked")}
	write(t, filepath.Join(f.dir, "keep"), "external")
	write(t, f.file, "outside")
	chmod(t, f.dir, 0o555)
	if err := os.Chmod(f.file, 0o444); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f readOnlyFixture) check(t *testing.T) {
	t.Helper()
	if m := mode(t, f.dir); m != 0o555 {
		t.Fatalf("external directory mode changed to %v", m)
	}
	if b, err := os.ReadFile(filepath.Join(f.dir, "keep")); err != nil || string(b) != "external" {
		t.Fatalf("external contents changed: %q %v", b, err)
	}
	if m := mode(t, f.file); m != 0o444 {
		t.Fatalf("hard-linked outside file mode changed to %v", m)
	}
	if b, err := os.ReadFile(f.file); err != nil || string(b) != "outside" {
		t.Fatalf("hard-linked outside file changed: %q %v", b, err)
	}
}

// A tree whose directories lost owner write or search permission (a Go
// module cache without -modcacherw, a cp -a of a read-only tree) is
// still removed whole, without following links out of scratch or
// changing anything they reach.
func TestRemoveRestoresDirectoryPermissions(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lock sets modes inside the populated scratch at root.
		lock func(t *testing.T, root string)
	}{
		{"nested 0555", func(t *testing.T, root string) {
			chmod(t, filepath.Join(root, "a", "b"), 0o555)
			chmod(t, filepath.Join(root, "a"), 0o555)
		}},
		{"nested 0500", func(t *testing.T, root string) {
			chmod(t, filepath.Join(root, "a", "b"), 0o500)
			chmod(t, filepath.Join(root, "a"), 0o500)
		}},
		{"directory missing search", func(t *testing.T, root string) {
			chmod(t, filepath.Join(root, "a", "b"), 0o444)
		}},
		{"read-only root", func(t *testing.T, root string) {
			chmod(t, filepath.Join(root, "a", "b"), 0o555)
			chmod(t, root, 0o555)
		}},
		{"root missing search", func(t *testing.T, root string) {
			chmod(t, root, 0o444)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			ext := externalFixture(t, parent)
			d, err := NewIn(parent)
			if err != nil {
				t.Fatal(err)
			}
			inner := filepath.Join(d.Path, "a", "b")
			write(t, filepath.Join(inner, "f.go"), "package f")
			write(t, filepath.Join(d.Path, "a", "sibling"), "s")
			// The links sit in the inner directory, so the first attempt
			// cannot unlink them before permissions are restored.
			if err := os.Symlink(ext.dir, filepath.Join(inner, "link")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(parent, "missing"), filepath.Join(inner, "dangling")); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(ext.file, filepath.Join(inner, "hardlink")); err != nil {
				t.Fatal(err)
			}
			tc.lock(t, d.Path)
			for i := range 2 {
				if err := d.Remove(); err != nil {
					t.Fatalf("Remove #%d: %v", i+1, err)
				}
			}
			if _, err := os.Lstat(d.Path); !os.IsNotExist(err) {
				t.Fatalf("scratch survived: %v", err)
			}
			ext.check(t)
		})
	}
}

// A permission failure that restoring the scratch tree cannot fix (here
// the fixture parent denies removing the root) is reported with the
// scratch path, adds only owner bits, and stays the cached result.
func TestRemovePersistentPermissionError(t *testing.T) {
	needsPermissionFailure(t)
	parent := t.TempDir()
	d, err := NewIn(parent)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d.Path, "a", "f"), "x")
	chmod(t, d.Path, 0o555)
	chmod(t, parent, 0o500)
	err = d.Remove()
	if err == nil || !strings.Contains(err.Error(), d.Path) {
		t.Fatalf("persistent failure not reported with the path: %v", err)
	}
	t.Logf("reported: %v", err)
	if m := mode(t, parent); m != 0o500 {
		t.Fatalf("parent mode changed to %v", m)
	}
	if m := mode(t, d.Path); m != 0o755 {
		t.Fatalf("scratch root mode %v, want 0755", m)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if again := d.Remove(); again == nil || again.Error() != err.Error() {
		t.Fatalf("second Remove = %v, want cached %v", again, err)
	}
	if _, err := os.Lstat(d.Path); err != nil {
		t.Fatalf("second Remove deleted the root: %v", err)
	}
}

// A replacement holding read-only directories keeps both its contents
// and its modes.
func TestRemoveSkipsReadOnlyReplacement(t *testing.T) {
	d, err := NewIn(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(d.Path); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(d.Path, "ro", "keep")
	write(t, keep, "replacement")
	chmod(t, filepath.Dir(keep), 0o555)
	chmod(t, d.Path, 0o555)
	if err := d.Remove(); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("replacement not reported: %v", err)
	}
	if m := mode(t, d.Path); m != 0o555 {
		t.Fatalf("replacement root mode changed to %v", m)
	}
	if m := mode(t, filepath.Dir(keep)); m != 0o555 {
		t.Fatalf("replacement directory mode changed to %v", m)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "replacement" {
		t.Fatalf("replacement contents changed: %q %v", b, err)
	}
}
