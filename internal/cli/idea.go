package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// The idea workflow is retired: work is captured as an sdlc run whose
// design canvas holds the brief. It stays registered with no stages, the
// way chat is, so closed and promoted ideas still load and their pages
// render. `moe idea convert` turns the ideas still open into sdlc runs in
// place; once it has been run everywhere, the verb and this group go.

func init() {
	g := NewCommandGroup(dash.IdeaWorkflow, "retired idea records")
	g.Register(&Command{CLIOnly: true,
		Name:    "convert",
		Summary: "turn every open idea into a parked sdlc run under the same slug (safe to run again)",
		Run:     runIdeaConvert,
	})
	RegisterGroup(g)
	w := NewWorkflow(dash.IdeaWorkflow)
	w.RegisterDoc(dash.IdeaDocID)
	RegisterWorkflow(w)
}

// ideaConvertHint is the reason every surface that meets an unconverted
// open idea gives.
const ideaConvertHint = "is an open idea from before ideas became runs; run `moe idea convert`"

func runIdeaConvert(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("idea convert", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe idea convert")
		moePrintln(stderr, "")
		moePrintln(stderr, "Turns every open idea into a parked sdlc run under the same slug: the")
		moePrintln(stderr, "canvas and its images move to the design document. Safe to run again.")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	converted, err := convertIdeas(root)
	for _, key := range converted {
		moePrintf(stdout, "converted %s\n", key)
	}
	if err != nil {
		moePrintf(stderr, "idea convert: %v\n", err)
		return 1
	}
	if len(converted) == 0 {
		moePrintln(stdout, "no open ideas to convert")
	}
	return 0
}

// convertIdeas converts every open idea in the bureaucracy and returns
// the converted keys in order. Each idea is its own commit: run.json's
// workflow becomes sdlc and loses the idea session binding, and the
// canvas and the images beside it move from documents/idea/ to
// documents/design/. Transcripts of an earlier chat stay where they are.
// The slug does not change, so the docket entry, input, intent link and
// every filing that names the idea keep pointing at it.
func convertIdeas(root string) ([]string, error) {
	mds, err := run.Scan(root)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, md := range mds {
		if md.Workflow == dash.IdeaWorkflow && md.Status == run.StatusInProgress {
			keys = append(keys, md.Project+"/"+md.ID)
		}
	}
	sort.Strings(keys)
	var done []string
	for _, key := range keys {
		projectID, slug, _ := strings.Cut(key, "/")
		if err := convertIdea(root, projectID, slug); err != nil {
			return done, fmt.Errorf("%s: %w", key, err)
		}
		done = append(done, key)
	}
	return done, nil
}

func convertIdea(root, projectID, slug string) error {
	key := projectID + "/" + slug
	return repolock.With(root, repolock.Options{Purpose: "idea-convert", Run: key}, func() error {
		md, err := run.LoadCommitted(root, projectID, slug)
		if err != nil {
			return err
		}
		if md.Workflow != dash.IdeaWorkflow || md.Status != run.StatusInProgress {
			return nil
		}
		md.Workflow = sdlcWorkflow
		delete(md.Documents, dash.IdeaDocID)
		body, err := json.MarshalIndent(md, "", "  ")
		if err != nil {
			return err
		}
		tr := trailers.Block{Run: slug, Project: projectID, Workflow: sdlcWorkflow}
		change := journal.Change{
			Message: fmt.Sprintf("Convert idea %s to an sdlc run\n\n", key) + tr.String(),
			Files:   map[string][]byte{filepath.Join(run.Dir(projectID, slug), "run.json"): append(body, '\n')},
			Moves:   map[string]string{},
		}
		from := filepath.ToSlash(run.DocDir(projectID, slug, dash.IdeaDocID))
		to := filepath.ToSlash(run.DocDir(projectID, slug, "design"))
		out, err := git.Output(root, "ls-tree", "-r", "--name-only", "-z", "HEAD", "--", from+"/")
		if err != nil {
			return err
		}
		for _, p := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
			rest, ok := strings.CutPrefix(p, from+"/")
			if !ok || !convertMoves(rest) {
				continue
			}
			change.Moves[to+"/"+rest] = p
		}
		_, err = journal.Commit(root, change)
		return err
	})
}

// convertMoves reports whether a file under an idea's document moves to
// design: the canvas and the images beside it. A transcript or prompt
// stays.
func convertMoves(name string) bool {
	if name == "content.md" {
		return true
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg":
		return true
	}
	return false
}
