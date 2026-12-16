// Package mountinfo reads the mount points out of a Linux
// /proc/<pid>/mountinfo table. Parsing is plain string work, so it
// builds everywhere; only Linux callers have a table to hand it.
package mountinfo

import (
	"errors"
	"path/filepath"
	"strings"
)

var pathDecoder = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// Below reports whether table lists a mount point at root or under it.
// A malformed table is an error, so a caller deciding whether a tree is
// safe to remove never reads an unparsed table as "no mounts".
func Below(root, table string) (bool, error) {
	for line := range strings.SplitSeq(strings.TrimSuffix(table, "\n"), "\n") {
		// Only ASCII spaces separate fields. In the fifth field, the mount
		// point, the kernel escapes spaces, tabs, newlines and backslashes.
		fields := strings.SplitN(line, " ", 6)
		if len(fields) != 6 || !filepath.IsAbs(fields[4]) {
			return false, errors.New("invalid mountinfo entry")
		}
		point := pathDecoder.Replace(fields[4])
		if point == root || strings.HasPrefix(point, root+"/") {
			return true, nil
		}
	}
	return false, nil
}
