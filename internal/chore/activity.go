package chore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
)

// TemplateAt reads the association at a typed open. A successful read
// (including an unmarked definition) is immutable for this commit.
func TemplateAt(root, revision, projectID, name string) (string, error) {
	if !project.ValidID(projectID) || !namePattern.MatchString(name) {
		return "", fmt.Errorf("invalid chore key %q", projectID+"/"+name)
	}
	key := [3]string{root, revision, Dir(projectID, name) + "/chore.json"}
	if value, ok := templateAtMemo.Load(key); ok {
		return value.(string), nil
	}
	cfg, err := choreConfigAt(root, revision, key[2])
	if err != nil {
		return "", err
	}
	templateAtMemo.Store(key, cfg.Template)
	return cfg.Template, nil
}

var templateAtMemo sync.Map

func choreConfigAt(root, revision, path string) (choreJSON, error) {
	body, exists, err := journal.ReadAt(root, revision, path)
	if err != nil {
		return choreJSON{}, err
	}
	if !exists {
		return choreJSON{}, fmt.Errorf("%s missing at %s: %w", path, revision, os.ErrNotExist)
	}
	cfg, err := decodeActivityChore(body)
	if err != nil {
		return choreJSON{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func decodeActivityChore(body []byte) (choreJSON, error) {
	var cfg *choreJSON
	if err := json.Unmarshal(body, &cfg); err != nil {
		return choreJSON{}, err
	}
	if cfg == nil {
		return choreJSON{}, errors.New("expected a chore definition object")
	}
	return *cfg, nil
}

// InstalledTemplateAt finds the definitions carrying the selected template
// at this snapshot. A broken definition is reported alongside readable ones.
func InstalledTemplateAt(root, revision, projectID, template string) ([]Definition, error) {
	if !project.ValidID(projectID) {
		return nil, fmt.Errorf("invalid project %q", projectID)
	}
	base := project.Dir(projectID) + "/chores/"
	paths, err := git.OutputLocal(root, "ls-tree", "--name-only", "-r", "-z", revision, "--", base)
	if err != nil {
		return nil, err
	}
	var configPaths []string
	for path := range strings.SplitSeq(paths, "\x00") {
		if name, ok := strings.CutSuffix(strings.TrimPrefix(path, base), "/chore.json"); ok && namePattern.MatchString(name) {
			configPaths = append(configPaths, path)
		}
	}
	files, problems := journal.ReadFilesAt(root, revision, configPaths)
	var defs []Definition
	for _, path := range configPaths {
		name := strings.TrimSuffix(strings.TrimPrefix(path, base), "/chore.json")
		file, ok := files[path]
		if !ok {
			problems = errors.Join(problems, fmt.Errorf("%s is missing from the activity snapshot", path))
			continue
		}
		var cfg choreJSON
		err := file.Err
		if err == nil {
			cfg, err = decodeActivityChore([]byte(file.Body))
		}
		if err != nil {
			problems = errors.Join(problems, fmt.Errorf("%s: %w", path, err))
			continue
		}
		if cfg.Template != template {
			continue
		}
		spec := cfg.spec("")
		d, err := spec.parse(projectID, name)
		if err == nil {
			err = validate(d)
		}
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		d.EditedAt, err = definitionEditAt(root, revision, Dir(projectID, name))
		if err != nil {
			problems = errors.Join(problems, fmt.Errorf("chore %s edit history: %w", d.Key(), err))
		}
		defs = append(defs, d)
	}
	return defs, problems
}
