package docket

import (
	"regexp"
	"strings"

	"github.com/modulecollective/moe/internal/git"
)

// WasListed checks reachable changes to the exact entry, including removals.
// The caller must establish that the journal is not shallow.
func WasListed(root, key string) (bool, error) {
	out, err := git.Output(root, "log", "--full-history", "--root", "-m", "--format=", "--patch", "--unified=0",
		"--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--text", "-G", regexp.QuoteMeta(key), "HEAD", "--", FileName)
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if len(line) == 0 || (line[0] != '+' && line[0] != '-') {
			continue
		}
		fields := strings.Fields(line[1:])
		if len(fields) > 0 && fields[0] == key {
			return true, nil
		}
	}
	return false, nil
}
