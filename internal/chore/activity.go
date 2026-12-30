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
	var cfg choreJSON
	body, exists, err := journal.ReadAt(root, revision, path)
	if err != nil {
		return cfg, err
	}
	if !exists {
		return cfg, fmt.Errorf("%s missing at %s: %w", path, revision, os.ErrNotExist)
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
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
			continue
		}
		var cfg choreJSON
		err := file.Err
		if err == nil {
			err = json.Unmarshal([]byte(file.Body), &cfg)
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
		problems = errors.Join(problems, err)
		defs = append(defs, d)
	}
	return defs, problems
}
