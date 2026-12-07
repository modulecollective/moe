package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"path/filepath"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
)

// `moe run review` reads where a run's code review lives in Git: the
// diff of its source tree as it stands, what build ended with, each diff
// a code comment was made on and what the merge shipped, each as a pair
// of commits in a named repository with its review ref and the page that
// renders it. It is the read an agent or a script takes to find a run's
// diffs after the source tree is gone; the Diff pages render the same
// ranges.

type reviewRequest struct {
	Project string `json:"project"`
	Run     string `json:"run"`
}

// reviewRange is one diff of the run: Base..Head in Repository (relative
// to the bureaucracy root), the refs that keep its ends when there are
// any, the page that shows it, and its files.
type reviewRange struct {
	Repository string `json:"repository"`
	Base       string `json:"base"`
	Head       string `json:"head"`
	BaseRef    string `json:"base_ref,omitempty"`
	HeadRef    string `json:"head_ref,omitempty"`
	// Pinned says the head is kept in the canonical repository; a range
	// read from the source tree alone goes when the tree does.
	Pinned bool         `json:"pinned"`
	Page   string       `json:"page,omitempty"`
	Note   string       `json:"note,omitempty"`
	Files  []reviewFile `json:"files"`
}

type reviewFile struct {
	Path    string `json:"path"`
	OldPath string `json:"old_path,omitempty"`
	Status  string `json:"status"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

// reviewedRange is a diff code comments were made on, with their ids.
type reviewedRange struct {
	reviewRange
	Comments []int `json:"comments"`
}

type reviewRecord struct {
	Project string `json:"project"`
	Run     string `json:"run"`
	Status  string `json:"status"`
	Branch  string `json:"branch"`
	Default string `json:"default_branch"`
	// Canonical is the project's canonical repository, where review refs
	// live, relative to the bureaucracy root.
	Canonical string `json:"canonical"`
	// Tree is the run branch in its source tree against its merge base,
	// while the tree is on this box.
	Tree *reviewRange `json:"tree,omitempty"`
	// Final is what build ended with, pinned when the tree was released.
	Final *reviewRange `json:"final,omitempty"`
	// Reviewed lists each diff code comments were made on, in the order
	// its first comment was made.
	Reviewed []reviewedRange `json:"reviewed"`
	// Shipped is what the merge shipped, for a merged run.
	Shipped *reviewRange `json:"shipped,omitempty"`
	// Missing says, one line each, which of these the run does not have.
	Missing []string `json:"missing,omitempty"`
}

var runReviewOperation = sharedRead("read_review",
	"Read where a run's code review lives in Git: its source tree's diff, what build ended with, each diff a code comment was made on, and what its merge shipped, each as base and head commits in a named repository with its review refs, Diff page and changed files.",
	properties{"project": textProperty, "run": textProperty}, []string{"project", "run"}, readRunReview)

func registerRunReview(g *CommandGroup) {
	g.Register(&Command{Name: "review", Summary: "read where a run's diffs live in Git: tree, final, reviewed heads, shipped range",
		Shared: []sharedOperation{runReviewOperation},
		Run: jsonReadCommand("run review", func(fs *flag.FlagSet, q *reviewRequest) {
			fs.StringVar(&q.Project, "project", "", "registered project ID")
			fs.StringVar(&q.Run, "run", "", "run slug within the project")
		}, readRunReview)})
}

func readRunReview(ctx context.Context, root string, q reviewRequest) (reviewRecord, error) {
	if q.Project == "" || !run.ValidID(q.Run) {
		return reviewRecord{}, errors.New("read review: project and run are required")
	}
	md, err := run.Load(root, q.Project, q.Run)
	if err != nil {
		return reviewRecord{}, err
	}
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return reviewRecord{}, err
	}
	src, err := runSource(root, q.Project, q.Run)
	if err != nil {
		return reviewRecord{}, err
	}
	rel := func(dir string) string {
		if r, err := filepath.Rel(root, dir); err == nil {
			return filepath.ToSlash(r)
		}
		return dir
	}
	page := func(stage, query string) string {
		if stage == "" {
			return ""
		}
		p := "/run/" + q.Project + "/" + q.Run + "/canvas/" + stage + "/diff"
		if query != "" {
			p += "?" + query
		}
		return p
	}
	rec := reviewRecord{Project: q.Project, Run: q.Run, Status: md.Status, Branch: src.Branch,
		Default: src.Default, Canonical: project.SubmoduleDir(q.Project), Reviewed: []reviewedRange{}}
	read := func(dir, base, head string) (reviewRange, error) {
		d, err := rundiff.ReadBetween(dir, src.Branch, base, head)
		if err != nil {
			return reviewRange{}, err
		}
		r := reviewRange{Repository: rel(dir), Base: base, Head: head, Files: []reviewFile{}}
		for _, f := range d.Files {
			rf := reviewFile{Path: f.Path(), Status: string(f.Status), Added: f.Added, Removed: f.Removed}
			if f.Status == 'R' || f.Status == 'C' {
				rf.OldPath = f.OldPath
			}
			r.Files = append(r.Files, rf)
		}
		return r, nil
	}

	if base, head, err := rundiff.Ends(src); err == nil && base != head {
		r, err := read(src.Dir, base, head)
		if err != nil {
			return rec, err
		}
		r.Page = page(wf.DiffStage(), "")
		rec.Tree = &r
	} else {
		rec.Missing = append(rec.Missing, "tree: no source tree with commits past its base on this box")
	}

	base, final, pinned := rundiff.Pins(src.Canonical, q.Run)
	if pinned {
		r, err := read(src.Canonical, base, final)
		if err != nil {
			return rec, err
		}
		r.BaseRef, r.HeadRef, r.Pinned = rundiff.ReviewRef(q.Run, rundiff.BasePin), rundiff.ReviewRef(q.Run, rundiff.FinalPin), true
		r.Page = page(wf.DiffStage(), "")
		rec.Final = &r
	} else {
		rec.Missing = append(rec.Missing, "final: not pinned; the run has not been pushed or its source tree released since MoE kept a run's diff")
	}

	if err := ctx.Err(); err != nil {
		return rec, err
	}
	notes, err := input.Load(root, q.Project, q.Run)
	if err != nil {
		return rec, err
	}
	byHead := map[string]int{}
	for _, e := range notes.Notes {
		a := e.Anchor
		if a == nil || !a.IsCode() || a.Head == "" || a.Base == "" {
			continue
		}
		if i, ok := byHead[a.Head]; ok {
			rec.Reviewed[i].Comments = append(rec.Reviewed[i].Comments, e.ID)
			continue
		}
		rr := reviewedRange{Comments: []int{e.ID}}
		rr.Repository, rr.Base, rr.Head = "", a.Base, a.Head
		ref := rundiff.ReviewRef(q.Run, a.Head)
		for _, dir := range []string{src.Canonical, src.Dir} {
			if rundiff.HasCommit(dir, a.Head) && rundiff.HasCommit(dir, a.Base) {
				r, err := read(dir, a.Base, a.Head)
				if err != nil {
					return rec, err
				}
				rr.reviewRange = r
				break
			}
		}
		rr.Pinned = src.Canonical != "" && git.HasRef(src.Canonical, ref)
		if rr.Pinned {
			rr.HeadRef = ref
		}
		if rr.Repository == "" {
			rr.Base, rr.Head, rr.Files = a.Base, a.Head, []reviewFile{}
			rr.Note = "neither the canonical repository nor the source tree holds this head; each comment's stored hunk keeps its context"
		} else {
			rr.Page = page(wf.DiffStage(), url.Values{"at": {a.Head}}.Encode())
		}
		byHead[a.Head] = len(rec.Reviewed)
		rec.Reviewed = append(rec.Reviewed, rr)
	}

	if md.Status == run.StatusMerged {
		idx, err := run.BuildJournalIndex(root)
		if err != nil {
			return rec, err
		}
		merged := idx.Merged[q.Project+"/"+q.Run]
		switch {
		case merged == "":
			rec.Missing = append(rec.Missing, "shipped: the journal records no merged commit")
		case !pinned:
			rec.Missing = append(rec.Missing, "shipped: no final pin; this run shipped before MoE kept a run's diff")
		case !rundiff.HasCommit(src.Canonical, merged):
			rec.Missing = append(rec.Missing, fmt.Sprintf("shipped: the merge %s is not in the canonical repository yet; the pointer bump after a merge fetches it", merged))
		default:
			rng, err := rundiff.ShippedRange(src.Canonical, merged, final, base)
			if err != nil {
				return rec, err
			}
			r, err := read(src.Canonical, rng.Base, rng.Head)
			if err != nil {
				return rec, err
			}
			r.Pinned = true
			r.Page = page(wf.ShippedStage(), "")
			if !rng.Exact {
				r.Note = "the merge's last commit alone: the merged result is not the run's branch merged onto any one commit"
			}
			rec.Shipped = &r
		}
	}
	return rec, nil
}
