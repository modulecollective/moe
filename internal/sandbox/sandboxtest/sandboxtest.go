// Package sandboxtest plants the files a Claude Code sandbox leaves in
// a directory it had as its launch or added directory, in the shape a
// process outside that sandbox reads them.
package sandboxtest

import (
	"os"
	"path/filepath"
	"testing"
)

// MountTargets is the planted set observed on 2026-12-15 at a build
// session's directories (run lightpool/stalled-io-fixture): the masked
// host paths, every one an empty file. `.claude/skills`, `agents`,
// `commands` and `hooks` are files here even though they are
// directories in a real project.
var MountTargets = []string{
	".mcp.json",
	".claude/agents",
	".claude/commands",
	".claude/hooks",
	".claude/launch.json",
	".claude/loop.md",
	".claude/output-styles",
	".claude/routines",
	".claude/scheduled_tasks.json",
	".claude/settings.json",
	".claude/settings.local.json",
	".claude/skills",
	".claude/workflows",
	".bashrc",
	".bash_profile",
	".gitconfig",
	".gitmodules",
	".idea",
	".vscode",
	".profile",
	".ripgreprc",
	".zprofile",
	".zshrc",
}

// PlantMountTargets writes MountTargets under dir as the outside view
// shows them: 0-byte regular files with mode 0444, plus the empty
// `.claude/.cc-writes/` directory. It returns the planted file paths.
func PlantMountTargets(t testing.TB, dir string) []string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".claude", ".cc-writes"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range MountTargets {
		PlantMountTarget(t, filepath.Join(dir, rel))
	}
	return MountTargets
}

// PlantMountTarget writes one 0-byte mode-0444 regular file at path.
// The chmod is explicit because the runtime sets the mode itself
// regardless of umask.
func PlantMountTarget(t testing.TB, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
}
