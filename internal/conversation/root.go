package conversation

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/git"
)

// LiveRoot resolves a linked stage worktree to its repository's primary
// checkout. All live clients must reach one owner, not a queue on each branch.
// Store deliberately does not use this: forensic readers can pin another ref.
func LiveRoot(root string) (string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	out, err := git.Output(root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(out, "\x00")
	main, ok := strings.CutPrefix(first, "worktree ")
	if !ok || !filepath.IsAbs(main) {
		return "", errors.New("conversation: missing primary worktree")
	}
	return filepath.EvalSymlinks(main)
}
