package run

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
)

// ReopenSuccessors lists the qualified keys ("<project>/<slug>") of the
// runs whose open commit names slug in projectID as its MoE-Reopen-Of
// prior, sorted. Reopens are same-project, so a matching value only
// counts when its key sits in projectID. A nil index has none.
func ReopenSuccessors(idx *JournalIndex, projectID, slug string) []string {
	if idx == nil {
		return nil
	}
	var out []string
	for key, prior := range idx.ReopenedFrom {
		if prior != slug {
			continue
		}
		if proj, _, ok := strings.Cut(key, "/"); ok && proj == projectID {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// ReopenRevision is a digest of a run's direct reopen successors: what a
// reopen form binds to when it renders and what the reopen re-reads
// under the repository lock. A successor opened in between, by a
// replayed form or by `moe sdlc reopen`, changes it.
func ReopenRevision(idx *JournalIndex, projectID, slug string) string {
	h := sha256.New()
	for _, key := range ReopenSuccessors(idx, projectID, slug) {
		h.Write([]byte(key))
		h.Write([]byte{0})
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
