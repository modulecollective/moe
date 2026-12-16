//go:build linux

package scratch

import (
	"errors"
	"os"

	"github.com/modulecollective/moe/internal/mountinfo"
)

// mountTable reads this process's mount table; tests swap it for a
// synthetic one.
var mountTable = func() (string, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	return string(b), err
}

func checkMounts(path string) error {
	table, err := mountTable()
	if err != nil {
		return err
	}
	nested, err := mountinfo.Below(path, table)
	if err != nil {
		return err
	}
	if nested {
		return errors.New("mount at or below scratch")
	}
	return nil
}
