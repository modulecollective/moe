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
