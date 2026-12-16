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
