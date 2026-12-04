package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/bureaucracy"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

func init() {
	g := NewCommandGroup("chore", "project chores")
	g.Register(&Command{Shared: []sharedOperation{choreListOperation}, Name: "list", Summary: "list due project chores", Run: runChoreList})
	g.Register(&Command{Shared: []sharedOperation{choreCheckOperation}, Name: "check", Summary: "dry-run chore validation and due-state evaluation", Run: runChoreCheck})
	g.Register(&Command{Shared: []sharedOperation{choreOpenOperation}, Name: "open", Summary: "open the workflow run for a due chore", Run: runChoreOpen})
	g.Register(&Command{Shared: []sharedOperation{choreSkipOperation}, Name: "skip", Summary: "clear a due chore until it is next triggered", Run: runChoreSkip})
	g.Register(&Command{Shared: []sharedOperation{choreSpecOperation("new")}, Name: "new", Summary: "register a chore: $EDITOR on its definition", Run: runChoreNew})
	g.Register(&Command{Shared: []sharedOperation{choreSpecOperation("edit")}, Name: "edit", Summary: "change a chore: set flags, or $EDITOR on its definition", Run: runChoreEdit})
	g.Register(&Command{Shared: []sharedOperation{choreSpecOperation("rm")}, Name: "rm", Summary: "remove a chore's definition (its history stays)", Run: runChoreRm})
	RegisterGroup(g)
}

type choreCheckRequest struct {
	Project string `json:"project"`
	Chore   string `json:"chore"`
}

var choreListOperation = sharedRead("", "List due project chores.",
	properties{"project": textProperty}, nil,
	func(_ context.Context, root string, q projectRequest) ([]chore.State, error) {
		states, err := gatherChoreStates(root, q.Project)
		return slices.DeleteFunc(states, func(s chore.State) bool { return !s.Due }), err
	})

var choreCheckOperation = sharedRead("", "Read chore definitions and eligibility, including running work and cooldown.",
	properties{"project": textProperty, "chore": textProperty}, nil, readChoreCheckEvidence)

func readChoreCheck(_ context.Context, root string, q choreCheckRequest) ([]chore.State, error) {
	states, err := gatherChoreStates(root, q.Project)
	if err != nil || q.Chore == "" {
		return states, err
	}
	for _, state := range states {
		if state.Definition.Key() == q.Chore {
			return []chore.State{state}, nil
		}
	}
	return nil, fmt.Errorf("chore check: %s not found", q.Chore)
}

func runChoreList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chore list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	projectFilter := fs.String("project", "", "only list chores for this project")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe chore list [--project <project>]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	root, ok := choreRoot(stderr)
	if !ok {
		return 1
	}
	states, err := gatherChoreStates(root, *projectFilter)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	count := 0
	for _, s := range states {
		if s.Due {
			count++
		}
	}
	moePrintf(stdout, "CHORES (%d)\n", count)
	if count == 0 {
		moePrintln(stdout, "  (none)")
		return 0
	}
	now := time.Now()
	for _, s := range states {
		if !s.Due {
			continue
		}
		when := s.LastCompleted
		if touched := s.Definition.EditedAt; touched.After(when) {
			when = touched
		}
		moePrintf(stdout, "  %s\t%s\t%s\n", s.Definition.Key(), humanChoreAgo(now, when), s.ReasonString())
	}
	return 0
}

func runChoreCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chore check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	projectFilter := fs.String("project", "", "only check chores for this project")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe chore check [--project <project>] [<project>/<chore>]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return 2
	}
	root, ok := choreRoot(stderr)
	if !ok {
		return 1
	}
	states, err := gatherChoreStates(root, *projectFilter)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	want := ""
	if fs.NArg() == 1 {
		want = fs.Arg(0)
	}
	found := false
	for _, s := range states {
		if want != "" && s.Definition.Key() != want {
			continue
		}
		found = true
		status := "not due"
		switch {
		case s.Definition.OnceIfMissing != "":
			status = s.Status()
		case s.Definition.Judged():
			// A judged chore has no due/not-due answer to give — a review
			// decides. Saying "not due" would read as a schedule that
			// hasn't fired yet; "judged" says the registration is live and
			// waiting on a judgment.
			status = "judged"
		case s.Due:
			status = "due"
		}
		if s.OpenRun != "" {
			status = "open: " + s.Definition.Project + "/" + s.OpenRun
		}
		if s.CooldownBlocking {
			// Local and zone-marked: the operator reads this to answer
			// "when can this open again?", and a UTC RFC3339 stamp made
			// them do the arithmetic. Nothing parses this column.
			status = "cooldown until " + s.NextEligible.Local().Format("2006-01-02 15:04 MST")
		}
		if s.Definition.OnceIfMissing != "" {
			moePrintf(stdout, "%s\t%s\tworkflow=%s\tonce_if_missing=%s\n", s.Definition.Key(), status, s.Definition.Workflow, s.Definition.OnceIfMissing)
			continue
		}
		moePrintf(stdout, "%s\t%s\tworkflow=%s\treason=%s\n", s.Definition.Key(), status, s.Definition.Workflow, s.ReasonString())
	}
	if want != "" && !found {
		moePrintf(stderr, "chore check: %s not found\n", want)
		return 1
	}
	return 0
}

func runChoreOpen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chore open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	now := fs.Bool("now", false, "open even if cooling down or not yet due (still refuses if a run is already open)")
	park := fs.Bool("park", false, "open the run and stop: print the next-stage hint instead of prompting to run it")
	// The consent ladder, same pair the stage verbs and `new` carry
	// (`!!` / `!!!`). Mutually exclusive with each other and --park.
	ship := fs.Bool("ship", false, "open the run and cascade every stage headless to the ship (the flag twin of !! at the chain prompt; mutually exclusive with --park)")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe chore open [--now] [--park|--ship] <project>/<chore>")
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	cascade := ""
	if *ship {
		cascade = "!!"
	}
	// The chore's target workflow is only known after the open, so the
	// cascade-can't-cascade preflight can't run here; parkCascadeExclusive
	// is the parse-time half, and mintTail's own cascade guard is the
	// other.
	if code := parkCascadeExclusive("chore open", *park, cascade, stderr); code != 0 {
		return code
	}
	projectID, choreName, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "chore open: %v\n", err)
		return 2
	}
	root, ok := choreRoot(stderr)
	if !ok {
		return 1
	}
	md, code := openDueChore(root, projectID, choreName, *now, stdout, stderr)
	if code != 0 {
		return code
	}
	return mintTail(root, md, *park, cascade, stdout, stderr)
}

// openDueChore is the CLI-facing wrapper around openChoreInProcess: it
// maps the typed guard errors back to the stderr messages + exit 1 that
// `moe chore open` prints, and emits the
// "opened chore …" stdout line on success.
func openDueChore(root, projectID, choreName string, force bool, stdout, stderr io.Writer) (*run.Metadata, int) {
	mode := choreOpenNormal
	if force {
		mode = choreOpenForced
	}
	res, err := openChoreInProcess(root, projectID, choreName, mode)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return nil, 1
	}
	moePrintf(stdout, "opened chore %s/%s as %s/%s\n", projectID, choreName, res.Metadata.Project, res.Metadata.ID)
	return res.Metadata, 0
}

// choreNotFoundError is returned by openChoreInProcess when no chore
// matches project/name. serve maps it to 404.
type choreNotFoundError struct {
	Project string
	Name    string
}

func (e *choreNotFoundError) Error() string {
	return fmt.Sprintf("chore open: %s/%s not found", e.Project, e.Name)
}

func (e *choreNotFoundError) Unwrap() error { return chore.ErrNotFound }

// choreNotOpenableError is returned when the chore exists but its state
// forbids opening (an open run already exists, it's cooling down, or
// it's simply not due). serve maps it to 409. Reason is the human tail
// appended after the chore key.
type choreNotOpenableError struct {
	Key    string
	Reason string
	// OpenRun is the run already holding this chore, when that is what
	// forbade the open, and "" otherwise. A review's judged nomination
	// reports it rather than opening a second run.
	OpenRun string
}

func (e *choreNotOpenableError) Error() string {
	return fmt.Sprintf("chore open: %s %s", e.Key, e.Reason)
}

func (e *choreNotOpenableError) Unwrap() error { return chore.ErrNotOpenable }

// choreOpenResult carries what a successful in-process chore open
// produced: the destination run metadata plus the workflow + first
// stage that callers must spawn to host the run (serve can't look the
// workflow up itself — it stays registry-free).
type choreOpenResult struct {
	Metadata   *run.Metadata
	Workflow   string
	FirstStage string
}

// choreOpenMode says which soft due-state guards an open honours. The
// open-run guard is outside it entirely — two runs both stamping
// MoE-Chore for one chore is broken state, not an override.
type choreOpenMode int

const (
	// choreOpenNormal is plain `moe chore open` (and the docket ride's
	// mechanical auto-open): the chore must be due and not cooling down.
	choreOpenNormal choreOpenMode = iota
	// choreOpenForced is `--now`. Conversation receipts fingerprint its
	// historical wire value.
	choreOpenForced choreOpenMode = 2
)

// openChoreInProcess is the single chore-open pipeline shared by the CLI
// verb and the docket ride: gather → guard →
// workflow lookup → run.New with the Chore trailer. Guard failures
// come back as typed errors (*choreNotFoundError /
// *choreNotOpenableError) so callers can branch on HTTP status or print
// to stderr; everything else is a plain error.
func openChoreInProcess(root, projectID, choreName string, mode choreOpenMode) (*choreOpenResult, error) {
	return openChoreWithOrigin(root, projectID, choreName, mode, nil, false)
}

func openChoreWithOrigin(root, projectID, choreName string, mode choreOpenMode, origin *actionorigin.Origin, recovering bool) (*choreOpenResult, error) {
	bound, err := origin.Bind(struct {
		Operation, Project, Chore string
		Mode                      choreOpenMode
	}{"chore-open", projectID, choreName, mode})
	if err != nil {
		return nil, err
	}
	key := projectID + "/" + choreName
	var result *choreOpenResult
	err = repolock.With(root, repolock.Options{Purpose: "chore-open", Run: key}, func() error {
		receipt, found, err := actionorigin.Find(root, bound)
		if err != nil {
			return err
		}
		if found {
			if receipt.Project != projectID {
				return actionorigin.ErrConflict
			}
			md, err := run.Load(root, receipt.Project, receipt.Run)
			if err != nil {
				return err
			}
			w, err := LookupWorkflow(md.Workflow)
			if err != nil {
				return err
			}
			stages := w.Stages()
			if len(stages) == 0 {
				return fmt.Errorf("chore open: workflow %q has no stages", md.Workflow)
			}
			result = &choreOpenResult{Metadata: md, Workflow: md.Workflow, FirstStage: stages[0]}
			return nil
		}
		if recovering {
			return actionorigin.ErrMissing
		}
		result, err = openChoreLocked(root, projectID, choreName, mode, bound)
		return err
	})
	return result, err
}

func openChoreLocked(root, projectID, choreName string, mode choreOpenMode, bound trailers.Block) (*choreOpenResult, error) {
	states, err := gatherChoreStates(root, projectID)
	if err != nil {
		return nil, err
	}
	var state *chore.State
	for i := range states {
		if states[i].Definition.Name == choreName {
			state = &states[i]
			break
		}
	}
	if state == nil {
		return nil, refusal.Mark(&choreNotFoundError{Project: projectID, Name: choreName})
	}
	if state.OpenRun != "" {
		return nil, refusal.Mark(&choreNotOpenableError{
			Key:     state.Definition.Key(),
			Reason:  fmt.Sprintf("already has open run %s/%s", projectID, state.OpenRun),
			OpenRun: state.OpenRun,
		})
	}
	if mode != choreOpenForced && state.CooldownBlocking {
		// Every consumer of this Reason is operator-read (`chore open`
		// stderr, review's not-opened line, serve's 409 body), so the
		// stamp matches `chore check`: local, zone-marked.
		return nil, refusal.Mark(&choreNotOpenableError{Key: state.Definition.Key(), Reason: "is cooling down until " + state.NextEligible.Local().Format("2006-01-02 15:04 MST")})
	}
	if mode == choreOpenNormal && !state.Due {
		reason := "is not due"
		if state.Definition.Judged() {
			reason = "is judged — a review nominates it (--now overrides)"
		}
		if state.Definition.OnceIfMissing != "" {
			reason = "has a one-time condition checked at review (--now overrides)"
		}
		return nil, refusal.Mark(&choreNotOpenableError{Key: state.Definition.Key(), Reason: reason})
	}
	if state.Definition.OnceIfMissing != "" {
		idx, err := run.BuildJournalIndex(root)
		if err != nil {
			return nil, err
		}
		owner, _, err := resolveAbsenceOwner(root, state.Definition, idx)
		if err != nil {
			return nil, err
		}
		if owner != nil && !run.IsTerminal(owner.Status) {
			return nil, refusal.Mark(&choreNotOpenableError{
				Key: state.Definition.Key(), OpenRun: owner.ID,
				Reason: fmt.Sprintf("already has open run %s/%s", owner.Project, owner.ID),
			})
		}
	}
	bound.Consent = walkConsent()
	return newChoreRun(root, state.Definition, bound, false)
}

func newChoreRun(root string, d chore.Definition, bound trailers.Block, enqueue bool) (*choreOpenResult, error) {
	wf, err := LookupWorkflow(d.Workflow)
	if err != nil {
		return nil, err
	}
	stages := wf.Stages()
	if len(stages) == 0 {
		return nil, fmt.Errorf("chore open: workflow %q has no stages", d.Workflow)
	}
	prompt := d.Prompt
	if strings.TrimSpace(prompt) == "" {
		prompt = "# " + d.Name + "\n"
	}
	bound.Chore = d.Key()
	opts := run.Options{
		IDBase:   d.Name,
		Workflow: d.Workflow,
		SeedDocs: map[string]string{stages[0]: prompt},
		Trailers: bound,
	}
	if enqueue {
		opts.OpenFiles = func(md *run.Metadata) (map[string][]byte, error) {
			entry := docket.Entry{Project: md.Project, Slug: md.ID}
			if err := checkDocketRun(entry, md); err != nil {
				return nil, err
			}
			var alreadyListed bool
			body, _, err := docket.Rewrite(root, func(current []docket.Entry) []docket.Entry {
				alreadyListed = docket.IndexOf(current, entry.Key()) >= 0
				if alreadyListed {
					return current
				}
				return append(current, entry)
			})
			if err != nil {
				return nil, err
			}
			if alreadyListed {
				return nil, docket.Refuse(entry, "already on the docket")
			}
			return map[string][]byte{docket.FileName: body}, nil
		}
	}
	md, err := run.New(root, d.Project, opts)
	if err != nil {
		return nil, err
	}
	return &choreOpenResult{Metadata: md, Workflow: d.Workflow, FirstStage: stages[0]}, nil
}

func runChoreSkip(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chore skip", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe chore skip <project>/<chore>")
		moePrintln(stderr, "")
		moePrintln(stderr, "Records the chore as satisfied as of now, clearing it from the")
		moePrintln(stderr, "dash until it is next triggered (a matching change, a definition")
		moePrintln(stderr, "edit, or the cadence elapsing). For a one-time chore, skip spends its")
		moePrintln(stderr, "automatic admission. Use skip to decline a chore or mark it done by hand.")
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	projectID, choreName, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "chore skip: %v\n", err)
		return 2
	}
	root, ok := choreRoot(stderr)
	if !ok {
		return 1
	}
	if err := skipChore(root, projectID, choreName, nil, false); err != nil {
		moePrintf(stderr, "chore skip: %v\n", err)
		return 1
	}
	moePrintf(stdout, "skipped chore %s/%s\n", projectID, choreName)
	return 0
}

func skipChore(root, projectID, choreName string, origin *actionorigin.Origin, recovering bool) error {
	key := projectID + "/" + choreName
	bound, err := origin.Bind(struct{ Operation, Chore string }{"chore-skip", key})
	if err != nil {
		return err
	}
	bound.ChoreSkipped = key
	if origin != nil {
		bound.ConversationTarget = "chore/" + key
	}
	return repolock.With(root, repolock.Options{Purpose: "chore-skip", Run: key}, func() error {
		_, found, err := actionorigin.Find(root, bound)
		if found || err != nil {
			return err
		}
		if recovering {
			return actionorigin.ErrMissing
		}
		states, err := gatherChoreStates(root, projectID)
		if err != nil {
			return err
		}
		for _, s := range states {
			if s.Definition.Name != choreName {
				continue
			}
			if s.OpenRun != "" {
				return refusal.Mark(&choreNotOpenableError{Key: key, Reason: fmt.Sprintf("has open run %s/%s — close it instead", projectID, s.OpenRun)})
			}
			return git.Run(root, "commit", "--allow-empty", "--only", "-m", "Skip chore "+key+"\n\n"+bound.String())
		}
		return refusal.Mark(&choreNotFoundError{Project: projectID, Name: choreName})
	})
}

func gatherChoreStates(root, projectFilter string) ([]chore.State, error) {
	defs, err := chore.LoadAll(root)
	if err != nil {
		return nil, err
	}
	if projectFilter != "" {
		filtered := defs[:0]
		for _, d := range defs {
			if d.Project == projectFilter {
				filtered = append(filtered, d)
			}
		}
		defs = filtered
	}
	mds, err := run.Scan(root)
	if err != nil {
		return nil, err
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return nil, err
	}
	states := chore.EvaluateAll(defs, mds, idx, time.Now())
	for i := range states {
		if states[i].Definition.OnceIfMissing != "" {
			states[i].AbsenceState = choreAbsenceState(root, states[i])
		}
	}
	return states, nil
}

func choreRoot(stderr io.Writer) (string, bool) {
	cwd, err := os.Getwd()
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return "", false
	}
	root, err := bureaucracy.Find(cwd, os.Getenv)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return "", false
	}
	return root, true
}

func humanChoreAgo(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := now.Sub(t)
	switch {
	case d < time.Hour:
		return "just now"
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
