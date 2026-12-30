package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/activity"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

var projectActivityOperation = sharedRead("", "Read project activity in journal publication order. Outside summaries include their covered source range and canvas. An incomplete lookup fails. Use the newest summary as a boundary only after a successful lookup.",
	properties{"project": textProperty, "source": enumProperty(activity.All, activity.MoE, activity.Outside)}, []string{"project"},
	func(_ context.Context, root string, q struct {
		Project string `json:"project"`
		Source  string `json:"source"`
	}) (activity.Result, error) {
		if q.Source == "" {
			q.Source = activity.All
		}
		result, err := projectActivity(root, activity.Query{Project: q.Project, Source: q.Source})
		if err == nil && len(result.Problems) > 0 {
			// The tool bridge carries failure text to the caller. Include the
			// partial result so an error does not discard readable entries.
			body, marshalErr := json.Marshal(result)
			if marshalErr != nil {
				return result, errors.Join(errors.New(strings.Join(result.Problems, "\n")), marshalErr)
			}
			err = fmt.Errorf("incomplete project activity: %s", body)
		}
		return result, err
	})

func runProjectActivity(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("project activity", flag.ContinueOnError)
	fs.SetOutput(stderr)
	source := fs.String("source", activity.All, "all, moe or outside")
	fs.Usage = func() { moePrintln(stderr, "usage: moe project activity <project> [--source all|moe|outside]") }
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 || !activity.ValidSource(*source) {
		fs.Usage()
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	result, err := projectActivity(root, activity.Query{Project: fs.Arg(0), Source: *source})
	if err == nil {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(result)
	}
	if err != nil {
		moePrintf(stderr, "project activity: %v\n", err)
		return 1
	}
	for _, problem := range result.Problems {
		moePrintf(stderr, "project activity: %s\n", problem)
	}
	if len(result.Problems) > 0 {
		return 1
	}
	return 0
}

func projectActivity(root string, q activity.Query) (activity.Result, error) {
	if !project.ValidID(q.Project) {
		return activity.Result{}, fmt.Errorf("unknown project %q: %w", q.Project, os.ErrNotExist)
	}
	if !activity.ValidSource(q.Source) {
		return activity.Result{}, fmt.Errorf("unknown activity source %q", q.Source)
	}
	head, commits, idx, indexErr := run.JournalSnapshot(root)
	result := activity.Result{Revision: head, Entries: []activity.Entry{}}
	if head == "" {
		if indexErr != nil {
			return result, indexErr
		}
		return result, fmt.Errorf("unknown project %q: %w", q.Project, os.ErrNotExist)
	}
	problem := func(err error) {
		if err != nil {
			result.Problems = append(result.Problems, err.Error())
		}
	}
	historyProblem := func(err error) {
		if err != nil {
			result.OutsideIncomplete = true
			problem(err)
		}
	}
	path := filepath.ToSlash(filepath.Join(project.Dir(q.Project), "project.json"))
	body, exists, err := journal.ReadAt(root, head, path)
	if err == nil && !exists {
		return result, fmt.Errorf("unknown project %q: %w", q.Project, os.ErrNotExist)
	}
	var p *project.Metadata
	if err == nil {
		p, err = project.ParseMetadata(q.Project, body)
	}
	if err != nil {
		historyProblem(fmt.Errorf("activity settings %s: %w", path, err))
	} else {
		result.Remote = p.Remote
		if strings.TrimSpace(p.DefaultBranch) == "" {
			historyProblem(fmt.Errorf("activity settings %s: missing default branch", path))
		} else {
			result.Branch = p.DefaultBranch
		}
	}
	shallow, err := git.OutputLocal(root, "rev-parse", "--is-shallow-repository")
	historyProblem(err)
	if strings.TrimSpace(shallow) == "true" {
		historyProblem(errors.New("activity history is incomplete in this shallow journal"))
	}
	var outside map[string]string
	if q.Source != activity.MoE || q.PageSize > 0 {
		historyProblem(indexErr)
		outside = activityChores(root, q, idx, &result, problem, historyProblem)
	}
	var history []activity.Entry
	turns, merges := map[string]bool{}, map[string]bool{}
	for i := range commits {
		c := &commits[i]
		if firstTrailer(c, "MoE-Project") != q.Project {
			continue
		}
		slug := firstTrailer(c, "MoE-Run")
		if !run.ValidID(slug) {
			continue
		}
		entry := activity.Entry{Slug: slug, Run: q.Project + "/" + slug, Publication: c.SHA, Published: c.When}
		if !merges[slug] {
			if landing := firstTrailer(c, "MoE-Merged"); fullActivitySHA.MatchString(landing) {
				merges[slug] = true
				if q.Source != activity.Outside {
					entry.Source, entry.Landing = activity.MoE, landing
					history = append(history, entry)
				}
				continue
			}
		}
		if outside[slug] != run.StatusClosed || turns[slug] || firstTrailer(c, "MoE-Document") != "design" || firstTrailer(c, "MoE-Kind") != trailers.KindTurn {
			continue
		}
		turns[slug] = true
		entry.Source = activity.Outside
		entry.Canvas = filepath.ToSlash(run.ContentPath(q.Project, slug, "design"))
		copy, err := readOutsideCopy(root, entry.Publication, entry.Canvas)
		if err != nil {
			historyProblem(fmt.Errorf("outside summary %s: %w", entry.Run, err))
		}
		if !copy.published {
			continue
		}
		entry.Title, entry.Body, entry.Range, entry.Quiet = copy.title, copy.body, copy.covered, copy.quiet
		if entry.Title == "" {
			entry.Title = entry.Slug
		}
		if !result.HasOutside {
			result.BoundaryUnclear = entry.Range == nil
		}
		result.HasOutside = true
		if q.Source != activity.MoE {
			history = append(history, entry)
		}
	}
	if q.Before != "" {
		i := slices.IndexFunc(history, func(e activity.Entry) bool { return e.Slug == q.Before })
		if i < 0 {
			result.Stale = true
			if !result.OutsideIncomplete {
				return result, nil
			}
		} else {
			history = history[i+1:]
		}
	}
	if q.PageSize > 0 && len(history) > q.PageSize {
		history = history[:q.PageSize]
		result.Next = history[len(history)-1].Slug
	}
	result.Entries = append(result.Entries, history...)
	readActivityMerges(root, q.Project, &result, problem)
	return result, nil
}

func firstTrailer(c *run.JournalCommit, key string) string {
	for _, t := range c.Trailers {
		if t.Key == key {
			return t.Value
		}
	}
	return ""
}

func activityChores(root string, q activity.Query, idx *run.JournalIndex, result *activity.Result, problem, historyProblem func(error)) map[string]string {
	associated := make(map[string]string)
	installed := map[string]bool{}
	if q.PageSize > 0 {
		defs, err := chore.InstalledTemplateAt(root, result.Revision, q.Project, chore.OutsideActivity)
		if err != nil {
			result.ChoreSettingsIncomplete = true
			problem(fmt.Errorf("outside chore settings: %w", err))
		}
		for _, d := range defs {
			installed[d.Key()] = true
			result.Chores = append(result.Chores, chore.State{Definition: d})
		}
	}
	paths := map[string]string{}
	projectPrefix := q.Project + "/"
	record := func(slug string) {
		paths[slug] = filepath.ToSlash(filepath.Join(run.Dir(q.Project, slug), "run.json"))
	}
	for _, key := range slices.Sorted(maps.Keys(idx.ChoreOpens)) {
		open := idx.ChoreOpens[key]
		slug, sameProject := strings.CutPrefix(key, projectPrefix)
		if !sameProject || !open.Owns(key) {
			continue
		}
		name := strings.TrimPrefix(open.Key, projectPrefix)
		if installed[open.Key] {
			record(slug)
		}
		template, err := chore.TemplateAt(root, open.Revision, q.Project, name)
		if err != nil {
			historyProblem(fmt.Errorf("chore open %s: %w", key, err))
			continue
		}
		if template == chore.OutsideActivity {
			associated[slug] = ""
			record(slug)
		}
	}
	for key, adoption := range idx.ChoreAdoptions {
		if slug, ok := strings.CutPrefix(key, projectPrefix); ok && adoption.Owns(key) && installed[adoption.Key] {
			record(slug)
		}
	}

	var absenceRefs []string
	var absenceErr error
	if slices.ContainsFunc(result.Chores, func(st chore.State) bool { return st.Definition.OnceIfMissing != "" }) {
		absenceRefs, absenceErr = activityRunRefs(root, result.Revision, q.Project)
	}
	candidates := make(map[string][]string)
	for _, st := range result.Chores {
		d := st.Definition
		if d.OnceIfMissing != "" {
			refs := absenceOwnerCandidates(d, idx, absenceRefs)
			candidates[d.Key()] = refs
			for _, ref := range refs {
				record(strings.TrimPrefix(ref, projectPrefix))
			}
		}
	}
	files, err := journal.ReadFilesAt(root, result.Revision, slices.Sorted(maps.Values(paths)))
	problem(err)
	var mds []*run.Metadata
	byRef := map[string]*run.Metadata{}
	readErrors := map[string]error{}
	scheduleErrors := map[string]error{}
	for _, slug := range slices.Sorted(maps.Keys(paths)) {
		path := paths[slug]
		file, exists := files[path]
		ref := projectPrefix + slug
		err := file.Err
		if !exists {
			err = errors.New("run.json missing from the activity snapshot")
		}
		var md *run.Metadata
		if err == nil {
			md, err = run.ParseSnapshotMetadata(q.Project, slug, []byte(file.Body))
		}
		if err != nil {
			err = fmt.Errorf("could not read run metadata for %s: %w", ref, err)
			readErrors[ref] = err
			if _, marked := associated[slug]; marked {
				historyProblem(err)
				delete(associated, slug)
			}
			for _, event := range []run.ChoreEvent{idx.ChoreOpens[ref], idx.ChoreAdoptions[ref]} {
				if event.Owns(ref) && installed[event.Key] {
					scheduleErrors[event.Key] = err
				}
			}
			continue
		}
		mds = append(mds, md)
		byRef[ref] = md
		if _, marked := associated[slug]; !marked || md.Workflow != sdlcWorkflow {
			delete(associated, slug)
		} else {
			associated[slug] = md.Status
			if !run.IsTerminal(md.Status) {
				result.OpenRuns = append(result.OpenRuns, slug)
			}
		}
	}
	now := time.Now()
	for i, st := range result.Chores {
		d := st.Definition
		if d.OnceIfMissing == "" {
			switch {
			case scheduleErrors[d.Key()] != nil:
				result.Chores[i].ScheduleProblem = scheduleErrors[d.Key()].Error()
			case d.EditedAt.IsZero() && !d.ReviewOnly():
				result.Chores[i].ScheduleProblem = "definition edit history is unavailable"
			default:
				result.Chores[i] = evaluateChoreState(root, d, mds, idx, now)
			}
			continue
		}
		ownership, err := evaluateAbsenceOwnership(d, idx, candidates[d.Key()], func(ref string) (*run.Metadata, error) {
			return byRef[ref], readErrors[ref]
		})
		result.Chores[i] = absenceChoreState(d, ownership, errors.Join(absenceErr, err), func() string {
			return "one-time — see chore details for the current path check"
		})
	}
	return associated
}

func activityRunRefs(root, revision, projectID string) ([]string, error) {
	base := project.Dir(projectID) + "/runs/"
	out, err := git.OutputLocal(root, "ls-tree", "-d", "--name-only", "-z", revision, "--", base)
	if err != nil {
		return nil, err
	}
	var refs []string
	for path := range strings.SplitSeq(out, "\x00") {
		if slug := strings.TrimPrefix(path, base); run.ValidID(slug) {
			refs = append(refs, projectID+"/"+slug)
		}
	}
	return refs, nil
}

var fullActivitySHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
var activityRange = regexp.MustCompile(`^Range: ([0-9a-f]{40}|[0-9a-f]{64})\.\.([0-9a-f]{40}|[0-9a-f]{64}) \(([0-9]{4}-[0-9]{2}-[0-9]{2}) to ([0-9]{4}-[0-9]{2}-[0-9]{2})\)$`)

type outsideCopy struct {
	published, quiet bool
	title, body      string
	covered          *activity.Range
}

var outsideCopyMemo sync.Map

func readOutsideCopy(root, revision, path string) (outsideCopy, error) {
	key := [3]string{root, revision, path}
	if copy, ok := outsideCopyMemo.Load(key); ok {
		return copy.(outsideCopy), nil
	}
	body, exists, err := journal.ReadAt(root, revision, path)
	if err != nil {
		return outsideCopy{}, err
	}
	if !exists {
		return outsideCopy{}, errors.New("the Design turn has no canvas")
	}
	text := string(body)
	gate, err := parseStageGate(text, "design", "")
	if err != nil {
		return outsideCopy{}, fmt.Errorf("could not read the Design gate: %w", err)
	}
	var copy outsideCopy
	if gate.Status == "close" {
		copy = parseOutsideCopy(text)
	}
	outsideCopyMemo.Store(key, copy)
	return copy, nil
}

func parseOutsideCopy(text string) outsideCopy {
	copy := outsideCopy{published: true}
	start, end, _ := stageGateLines(text)
	var prose []string
	var summary, firstLine, gateHeading bool
	for i, line := range strings.Split(text, "\n") {
		trim := strings.TrimSpace(line)
		if i+1 >= start && i+1 <= end {
			continue
		}
		if copy.title == "" && strings.HasPrefix(trim, "# ") {
			copy.title = activityTitle(trim)
			copy.quiet = copy.title == "No outside changes"
			continue
		}
		if !gateHeading && trim == "## Gate" {
			gateHeading = true
			continue
		}
		if !summary && trim == "## Summary" {
			summary, firstLine = true, true
			continue
		}
		if firstLine && trim != "" {
			firstLine = false
			if m := activityRange.FindStringSubmatch(trim); m != nil && len(m[1]) == len(m[2]) {
				if _, a := time.Parse(time.DateOnly, m[3]); a == nil {
					if _, b := time.Parse(time.DateOnly, m[4]); b == nil {
						copy.covered = &activity.Range{From: m[1], To: m[2], FromDate: m[3], ToDate: m[4]}
						continue
					}
				}
			}
		}
		prose = append(prose, line)
	}
	copy.body = strings.TrimSpace(strings.Join(prose, "\n"))
	return copy
}

func readActivityMerges(root, projectID string, result *activity.Result, problem func(error)) {
	for i := range result.Entries {
		e := &result.Entries[i]
		if e.Source != activity.MoE {
			continue
		}
		build := filepath.ToSlash(run.ContentFilePath(projectID, e.Slug, "build", "code.md"))
		design := filepath.ToSlash(run.ContentPath(projectID, e.Slug, "design"))
		push := filepath.ToSlash(run.ContentPath(projectID, e.Slug, "push"))
		files, err := journal.ReadFilesAt(root, e.Publication, []string{build, design, push})
		problem(err)
		for path, file := range files {
			if file.Err != nil {
				problem(fmt.Errorf("%s: %w", path, file.Err))
			}
		}
		draft := extractMarkdownSection(files[build].Body, "PR draft")
		title, draftProse, _ := strings.Cut(draft, "\n")
		e.Title, e.Canvas = activityTitle(title), build
		if e.Title == "" || strings.HasPrefix(e.Title, "(agent fills") {
			e.Title, e.Canvas = activityHeading(files[design].Body), design
			draftProse = ""
		}
		if e.Title == "" {
			e.Title = e.Slug
		}
		e.Body = extractMarkdownSection(files[push].Body, "PR body")
		if e.Body == "" || e.Body == extractMarkdownSection(pushCanvasSkeleton, "PR body") || strings.HasPrefix(e.Body, "Shipped by fast-forward merge.") {
			e.Body = strings.TrimSpace(draftProse)
		}
	}
}

func activityHeading(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		if heading, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
			return activityTitle(heading)
		}
	}
	return ""
}

func activityTitle(title string) string {
	title = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(title), "#"))
	for _, wrapper := range []string{"**", "__", "`"} {
		if strings.HasPrefix(title, wrapper) && strings.HasSuffix(title, wrapper) && len(title) > 2*len(wrapper) {
			return strings.TrimSpace(title[len(wrapper) : len(title)-len(wrapper)])
		}
	}
	return title
}
