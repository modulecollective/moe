package chore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
)

func validateAbsencePath(path string) error {
	if !utf8.ValidString(path) || !filepath.IsLocal(path) || filepath.Clean(path) == "." || strings.ContainsAny(path, "\x00\r\n") {
		return fmt.Errorf("once_if_missing must name a literal path beneath the project: %q", path)
	}
	for part := range strings.SplitSeq(filepath.ToSlash(path), "/") {
		if part == ".." {
			return fmt.Errorf("once_if_missing must name a literal path beneath the project: %q", path)
		}
	}
	return nil
}

// AbsenceTargetAt reads the literal path in effect when the run was
// opened or adopted. A definition without an absence condition has no target.
func AbsenceTargetAt(root, revision, projectID, name string) (string, error) {
	if !project.ValidID(projectID) || !namePattern.MatchString(name) {
		return "", fmt.Errorf("invalid chore key %q", projectID+"/"+name)
	}
	body, exists, err := journal.ReadAt(root, revision, Dir(projectID, name)+"/chore.json")
	if err != nil || !exists {
		return "", err
	}
	var cfg choreJSON
	if err := json.Unmarshal(body, &cfg); err != nil {
		return "", err
	}
	return cfg.OnceIfMissing, nil
}

// ObserveAbsence inspects the checkout, including untracked and ignored
// entries. Symlinks and non-directories hold the condition, including
// along the path to the target.
func ObserveAbsence(root string, d Definition) (missing bool, detail string, err error) {
	if !project.ValidID(d.Project) {
		return false, "", fmt.Errorf("invalid project %q", d.Project)
	}
	if err := validateAbsencePath(d.OnceIfMissing); err != nil {
		return false, "", err
	}
	tree, err := os.OpenRoot(root)
	if err != nil {
		return false, "", err
	}
	defer tree.Close()
	dir := ""
	projectDir := project.Dir(d.Project)
	target := filepath.Join(projectDir, d.OnceIfMissing)
	for part := range strings.SplitSeq(filepath.ToSlash(target), "/") {
		dir = filepath.Join(dir, part)
		fi, err := tree.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) && len(dir) > len(projectDir) {
			return true, "path absent", nil
		}
		if err != nil {
			return false, "", err
		}
		if !fi.IsDir() {
			return false, "path is obstructed by a non-directory or symlink", nil
		}
	}
	f, err := tree.Open(target)
	if err != nil {
		return false, "", err
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); errors.Is(err, io.EOF) {
		return true, "directory empty", nil
	} else if err != nil {
		return false, "", err
	}
	return false, "directory has content", nil
}
