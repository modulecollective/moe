//go:build linux

package scratch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoveSkipsMountedTree(t *testing.T) {
	for _, tc := range []struct {
		name  string
		point func(path string) string
		hold  bool
	}{
		{"at", func(p string) string { return p }, true},
		{"below", func(p string) string { return p + "/deps" }, true},
		{"sibling", func(p string) string { return p + "x/deps" }, false},
		{"parent", func(p string) string { return filepath.Dir(p) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := NewIn(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(d.Path, "f"), "x")
			orig := mountTable
			mountTable = func() (string, error) {
				return "1 2 3:4 / / rw - tmpfs tmpfs rw\n3 1 3:4 /outside " + tc.point(d.Path) + " rw - tmpfs tmpfs rw\n", nil
			}
			defer func() { mountTable = orig }()
			err = d.Remove()
			_, statErr := os.Stat(filepath.Join(d.Path, "f"))
			if tc.hold {
				if err == nil || !strings.Contains(err.Error(), "mount") || statErr != nil {
					t.Fatalf("mounted tree removed: err=%v stat=%v", err, statErr)
				}
				os.RemoveAll(d.Path)
				return
			}
			if err != nil || !os.IsNotExist(statErr) {
				t.Fatalf("err=%v stat=%v", err, statErr)
			}
		})
	}
}

func TestRemoveRefusesUnreadableMountTable(t *testing.T) {
	d, err := NewIn(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	orig := mountTable
	mountTable = func() (string, error) { return "malformed\n", nil }
	defer func() { mountTable = orig }()
	if err := d.Remove(); err == nil {
		t.Fatal("malformed mount table accepted")
	}
	if _, err := os.Stat(d.Path); err != nil {
		t.Fatalf("scratch removed without a readable table: %v", err)
	}
}

func TestRemoveRealMountTable(t *testing.T) {
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d.Path, "a", "b"), "x")
	if err := d.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(d.Path); !os.IsNotExist(err) {
		t.Fatalf("scratch survived: %v", err)
	}
}

// mountAt is a synthetic mount table with a mount at path.
func mountAt(path string) string {
	return "1 2 3:4 / / rw - tmpfs tmpfs rw\n3 1 3:4 /outside " + path + " rw - tmpfs tmpfs rw\n"
}

// lockedTree populates scratch with a read-only directory the first
// removal attempt cannot empty.
func lockedTree(t *testing.T, d *Dir) string {
	t.Helper()
	ro := filepath.Join(d.Path, "ro")
	write(t, filepath.Join(ro, "f"), "x")
	chmod(t, ro, 0o555)
	return ro
}

func checkLocked(t *testing.T, d *Dir, ro string, rootMode os.FileMode) {
	t.Helper()
	if m := mode(t, d.Path); m != rootMode {
		t.Fatalf("scratch root mode changed to %v", m)
	}
	if m := mode(t, ro); m != 0o555 {
		t.Fatalf("read-only directory mode changed to %v", m)
	}
	if b, err := os.ReadFile(filepath.Join(ro, "f")); err != nil || string(b) != "x" {
		t.Fatalf("read-only contents changed: %q %v", b, err)
	}
}

// A mount at or below scratch, or a mount table that cannot be read,
// stops removal and the permission repair alike: at the first check,
// and when it only appears at the check that precedes the repair.
func TestRemoveMountRefusalKeepsReadOnlyModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		// table answers the n-th mount-table read (from 1).
		table func(path string, n int) (string, error)
		// first is whether the refusal comes before any removal.
		first bool
	}{
		{"mount at first check", func(p string, n int) (string, error) { return mountAt(p), nil }, true},
		{"mount below at first check", func(p string, n int) (string, error) { return mountAt(p + "/ro"), nil }, true},
		{"malformed at first check", func(p string, n int) (string, error) { return "malformed\n", nil }, true},
		{"unreadable at first check", func(p string, n int) (string, error) { return "", os.ErrPermission }, true},
		{"mount before repair", func(p string, n int) (string, error) {
			if n == 1 {
				return mountAt("/elsewhere"), nil
			}
			return mountAt(p + "/ro"), nil
		}, false},
		{"malformed before repair", func(p string, n int) (string, error) {
			if n == 1 {
				return mountAt("/elsewhere"), nil
			}
			return "malformed\n", nil
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.first {
				needsPermissionFailure(t)
			}
			d, err := NewIn(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ro := lockedTree(t, d)
			if tc.first {
				// A read-only root too: nothing may be chmodded.
				chmod(t, d.Path, 0o555)
			}
			orig := mountTable
			n := 0
			mountTable = func() (string, error) { n++; return tc.table(d.Path, n) }
			defer func() { mountTable = orig }()
			err = d.Remove()
			if err == nil || !strings.Contains(err.Error(), d.Path) || !strings.Contains(err.Error(), "left in place") {
				t.Fatalf("refusal not reported: %v", err)
			}
			t.Logf("reported: %v", err)
			want := 2
			rootMode := os.FileMode(0o700)
			if tc.first {
				want, rootMode = 1, 0o555
			}
			if n != want {
				t.Fatalf("mount table read %d times, want %d", n, want)
			}
			checkLocked(t, d, ro, rootMode)
		})
	}
}

// A path swapped for a read-only replacement after the repair's own
// identity check is caught when the walk opens it, before any of the
// replacement's modes change.
func TestRemoveRepairRefusesSwappedRoot(t *testing.T) {
	needsPermissionFailure(t)
	d, err := NewIn(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ro := lockedTree(t, d)
	moved := d.Path + ".moved"
	t.Cleanup(func() { os.Chmod(filepath.Join(moved, "ro"), 0o700) })
	orig := mountTable
	n := 0
	mountTable = func() (string, error) {
		n++
		if n == 2 {
			if err := os.Rename(d.Path, moved); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(ro, "f"), "x")
			chmod(t, ro, 0o555)
		}
		return mountAt("/elsewhere"), nil
	}
	defer func() { mountTable = orig }()
	err = d.Remove()
	if err == nil || !strings.Contains(err.Error(), d.Path) || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("swap not reported: %v", err)
	}
	t.Logf("reported: %v", err)
	checkLocked(t, d, ro, 0o700)
}
