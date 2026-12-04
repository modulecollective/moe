package project

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/repolock"
)

const DefaultCIRepairLimit = 3
const ciRepairLimitKey = "ci_repair_limit"

var ErrCIRepairSettingChanged = errors.New("CI repair limit changed; reload the project and retry")

type CIRepairSetting struct {
	Limit    int
	Revision string
}

// ParseCIRepairLimit returns nil for reset, which removes the override.
func ParseCIRepairLimit(value string) (*int, error) {
	if value == "reset" {
		return nil, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return nil, errors.New("CI repair limit must be a non-negative integer or reset")
	}
	return &n, nil
}

func ciRepairSetting(raw json.RawMessage) (CIRepairSetting, error) {
	s := CIRepairSetting{Limit: DefaultCIRepairLimit, Revision: fmt.Sprintf("%x", sha256.Sum256(raw))}
	if len(raw) == 0 {
		return s, nil
	}
	var n *int
	if err := json.Unmarshal(raw, &n); err != nil || n == nil || *n < 0 {
		return s, errors.New("project: ci_repair_limit must be a non-negative integer")
	}
	s.Limit = *n
	return s, nil
}

// CIRepairLimitOf reads a loaded project's setting for display.
func CIRepairLimitOf(md *Metadata) (CIRepairSetting, error) {
	return ciRepairSetting(md.CIRepairLimit)
}

func ciRepairProjectPath(id string) (string, error) {
	if !ValidID(id) {
		return "", fmt.Errorf("project: id %q must match %s", id, idPattern)
	}
	return filepath.Join(Dir(id), "project.json"), nil
}

// ReadCIRepairLimit reads the committed setting, including during claim admission.
func ReadCIRepairLimit(root, id string) (CIRepairSetting, error) {
	path, err := ciRepairProjectPath(id)
	if err != nil {
		return CIRepairSetting{}, err
	}
	body, ok, err := journal.ReadAt(root, "HEAD", path)
	if err != nil {
		return CIRepairSetting{}, err
	}
	if !ok {
		return CIRepairSetting{}, fmt.Errorf("project: missing %s", path)
	}
	var md Metadata
	if err := json.Unmarshal(body, &md); err != nil {
		return CIRepairSetting{}, fmt.Errorf("project: parse %s: %w", path, err)
	}
	if md.Remote == "" {
		return CIRepairSetting{}, fmt.Errorf("project: %s has no remote", path)
	}
	return ciRepairSetting(md.CIRepairLimit)
}

// SetCIRepairLimit is the common CLI and web writer. A web form supplies
// the revision it displayed, while an explicit CLI write uses the latest value.
func SetCIRepairLimit(root, id string, limit *int, expected string) error {
	path, err := ciRepairProjectPath(id)
	if err != nil {
		return err
	}
	if limit != nil && *limit < 0 {
		return errors.New("CI repair limit must be a non-negative integer")
	}
	return repolock.With(root, repolock.Options{Purpose: "project-ci-repair-limit"}, func() error {
		body, ok, err := journal.Read(root, path)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("project: missing %s", path)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return err
		}
		if fields == nil {
			return fmt.Errorf("project: %s has no settings object", path)
		}
		raw := fields[ciRepairLimitKey]
		current, parseErr := ciRepairSetting(raw)
		if (limit == nil && len(raw) == 0) || (limit != nil && len(raw) != 0 && parseErr == nil && current.Limit == *limit) {
			return nil
		}
		if expected != "" && current.Revision != expected {
			return ErrCIRepairSettingChanged
		}

		value := "default"
		if limit == nil {
			delete(fields, ciRepairLimitKey)
		} else {
			value = strconv.Itoa(*limit)
			fields[ciRepairLimitKey] = json.RawMessage(value)
		}
		data, err := json.MarshalIndent(fields, "", "  ")
		if err != nil {
			return err
		}
		_, err = journal.Commit(root, journal.Change{
			Message: fmt.Sprintf("Set project %s CI repair limit to %s", id, value),
			Files:   map[string][]byte{path: append(data, '\n')},
		})
		return err
	})
}
