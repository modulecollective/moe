package sandbox

import (
	"os"
	"path/filepath"

	"github.com/modulecollective/moe/internal/git"
)

// DropMountTargets removes the status entries under dir that are a
// Claude Code sandbox's bind-mount targets rather than agent edits, and
// returns the rest. Every clean-tree refusal on an agent's working tree
// (the push pre-flight, a workspace handoff) filters through it.
//
// The runtime plants a target for each host path it masks (`.mcp.json`,
// `.claude/settings.json`, `.bashrc`, …) in every launch or added
// directory. The set of names differs between those two and between
// runtime versions, so the match is on shape, not name. Two shapes:
//
//   - Read from outside the sandbox (push and attach run after the agent
//     exits): an untracked, 0-byte regular file with mode exactly 0444.
//     The runtime sets that mode itself; an empty file an agent creates
//     takes the umask (0644 or 0600), so an uncommitted `__init__.py` or
//     `.gitkeep` is kept. Lstat, so a symlink is always kept.
//   - Read from inside the sandbox: the target is bind-mounted /dev/null,
//     a character device.
//
// An entry whose stat fails (a deleted file) is kept: refusing on an
// ambiguous entry is the safe side. The input slice is reused.
func DropMountTargets(dir string, entries []git.StatusEntry) []git.StatusEntry {
	out := entries[:0]
	for _, e := range entries {
		if isMountTarget(filepath.Join(dir, e.Path), e) {
			continue
		}
		out = append(out, e)
	}
	return out
}

func isMountTarget(path string, e git.StatusEntry) bool {
	if info, err := os.Stat(path); err == nil && info.Mode()&os.ModeDevice != 0 {
		return true
	}
	if !e.Untracked() {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Size() == 0 && info.Mode().Perm() == 0o444
}
