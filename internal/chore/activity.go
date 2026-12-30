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
	cfg, err := decodeChoreJSON(body)
	if err != nil {
		return choreJSON{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func decodeChoreJSON(body []byte) (choreJSON, error) {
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
	paths, err := git.OutputLocal(root, "ls-tree", "-d", "--name-only", "-z", revision, "--", base)
	if err != nil {
		return nil, err
	}
	var dirs, filesToRead []string
	for path := range strings.SplitSeq(paths, "\x00") {
		if path != "" {
			dirs = append(dirs, path)
			filesToRead = append(filesToRead, path+"/chore.json", path+"/prompt.md")
		}
	}
	files, problems := journal.ReadFilesAt(root, revision, filesToRead)
	var defs []Definition
	for _, dir := range dirs {
		name := strings.TrimPrefix(dir, base)
		if !namePattern.MatchString(name) {
			problems = errors.Join(problems, fmt.Errorf("invalid chore reference %q", projectID+"/"+name))
			continue
		}
		spec, err := loadSpec(projectID, name, func(file string) ([]byte, error) {
			f, ok := files[dir+"/"+file]
			if !ok {
				return nil, os.ErrNotExist
			}
			return []byte(f.Body), f.Err
		})
		manifest := dir + "/chore.json"
		if errors.Is(err, ErrNotFound) && definitionRemoved(root, revision, manifest) {
			continue
		}
		if err != nil {
			problems = errors.Join(problems, fmt.Errorf("%s: %w", manifest, err))
			continue
		}
		d, err := spec.parse(projectID, name)
		if err == nil {
			err = validate(d)
		}
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		if d.Template != template {
			continue
		}
		d.EditedAt, err = definitionEditAt(root, revision, dir)
		if err != nil {
			problems = errors.Join(problems, fmt.Errorf("chore %s edit history: %w", d.Key(), err))
		}
		defs = append(defs, d)
	}
	return defs, problems
}
