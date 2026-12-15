package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/sandbox/sandboxtest"
)

func entryPaths(entries []git.StatusEntry) []string {
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, e.Path)
	}
	return paths
}

// TestDropMountTargetsDropsEmptyReadOnlyFiles: the outside view of a
// mount target — an untracked 0-byte 0444 regular file — is dropped at
// the root, under `.claude/` (including a name that is a directory in a
// real project), and at a name no list of masked paths would carry.
func TestDropMountTargetsDropsEmptyReadOnlyFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	planted := []string{".mcp.json", ".claude/settings.json", ".claude/skills", ".zshrc", "nowhere-listed.cfg"}
	var entries []git.StatusEntry
	for _, rel := range planted {
		sandboxtest.PlantMountTarget(t, filepath.Join(dir, rel))
		entries = append(entries, git.StatusEntry{XY: "??", Path: rel})
	}
	if got := DropMountTargets(dir, entries); len(got) != 0 {
		t.Fatalf("DropMountTargets kept %v; want none", entryPaths(got))
	}
}

// TestDropMountTargetsKeepsNearMisses: each entry differs from the
// mount-target shape in one way and is an agent edit, so it stays.
func TestDropMountTargetsKeepsNearMisses(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	write("__init__.py", "", 0o644)         // empty, umask mode
	write("private.txt", "", 0o600)         // empty, tight umask mode
	write("frozen.txt", "data\n", 0o444)    // 0444 but not empty
	write("tracked.go", "", 0o444)          // tracked, truncated, 0444
	write("link-target-outside", "", 0o444) // never listed itself
	if err := os.Symlink("link-target-outside", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	entries := []git.StatusEntry{
		{XY: "??", Path: "__init__.py"},
		{XY: "??", Path: "private.txt"},
		{XY: "??", Path: "frozen.txt"},
		{XY: " M", Path: "tracked.go"},
		{XY: " D", Path: "gone.go"},
		{XY: "??", Path: "link"},
	}
	want := entryPaths(entries)
	got := entryPaths(DropMountTargets(dir, entries))
	if !slices.Equal(got, want) {
		t.Fatalf("DropMountTargets kept %v; want every near miss %v", got, want)
	}
}

// TestDropMountTargetsDropsCharDevices pins the inside view: a target
// read from within the sandbox is bind-mounted /dev/null.
//
// Uses a symlink to /dev/null instead of mknod so the test doesn't
// need CAP_MKNOD — os.Stat follows the symlink and reports the device
// mode bits from the target, which is the same shape the filter sees
// inside the sandbox.
func TestDropMountTargetsDropsCharDevices(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink-to-/dev/null shape not available on windows")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "real.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", filepath.Join(dir, ".bashrc")); err != nil {
		t.Skipf("symlink /dev/null: %v", err)
	}
	entries := []git.StatusEntry{
		{XY: "??", Path: "real.go"},
		{XY: "??", Path: ".bashrc"},
	}
	got := DropMountTargets(dir, entries)
	if len(got) != 1 || got[0].Path != "real.go" {
		t.Fatalf("DropMountTargets kept %v; want only real.go", entryPaths(got))
	}
}

// TestDropMountTargetsKeepsRegularFiles: the steady state. Ordinary
// edits pass through unchanged, so a real uncommitted edit still gates.
func TestDropMountTargetsKeepsRegularFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.go", "b.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entries := []git.StatusEntry{
		{XY: " M", Path: "a.go"},
		{XY: "??", Path: "b.go"},
	}
	if got := DropMountTargets(dir, entries); len(got) != 2 {
		t.Fatalf("DropMountTargets dropped a regular file: %v", entryPaths(got))
	}
}
