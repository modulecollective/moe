package cli

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
)

// runFollowups backs serve.Options.RunFollowups: the ideas a run opened,
// for its run page. The edge is the MoE-From-Run trailer on each idea's
// open commit, read from the journal index, so a run from before ideas
// were opened at turn end lists the ideas its followups.md opened then.
//
// Reads the canonical bureaucracy root, so a live run's ideas appear
// once the turn that opened them lands.
func runFollowups(root, projectID, runID string) ([]serve.RunFollowup, error) {
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return nil, err
	}
	self := projectID + "/" + runID
	var refs []string
	for idea, from := range idx.FromRun {
		if from == self {
			refs = append(refs, idea)
		}
	}
	sort.Strings(refs)
	out := make([]serve.RunFollowup, 0, len(refs))
	for _, ref := range refs {
		f := serve.RunFollowup{Ref: ref, Title: ref}
		p, id, _ := strings.Cut(ref, "/")
		if md, err := run.Load(root, p, id); err == nil {
			f.URL = "/run/" + ref
			f.Status = md.Status
			if title := canvasHeading(filepath.Join(root, run.ContentPath(p, id, dash.IdeaDocID))); title != "" {
				f.Title = title
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// canvasHeading returns the text of a canvas's first `# ` heading, or ""
// when the file is unreadable or has none.
func canvasHeading(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if title, ok := strings.CutPrefix(sc.Text(), "# "); ok {
			return strings.TrimSpace(title)
		}
	}
	return ""
}
