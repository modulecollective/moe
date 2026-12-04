package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// applyReviewChores runs after clean settlement of the outer review. A
// refused admission is reported independently of the source review's verdict.
func applyReviewChores(root string, md *run.Metadata, stderr io.Writer) {
	extras, passed, err := committedReviewGate(root, md)
	if err != nil || !passed {
		return
	}
	consent := walkConsent()
	if consent == "" {
		consent = rideNone.String()
	}
	var names []string
	nominated := make(map[string]bool)
	for _, raw := range extras.Chores {
		name := strings.TrimSpace(string(raw))
		if name != "" && !nominated[name] {
			names = append(names, name)
			nominated[name] = true
		}
	}
	defs, err := chore.LoadProject(root, md.Project)
	if err != nil {
		moePrintf(stderr, "review: read chores for %s: %v\n", md.Project, err)
	}
	for _, d := range defs {
		if d.OnceIfMissing != "" && d.Name != chore.SeedDigitalTwin && !nominated[d.Name] {
			names = append(names, d.Name)
		}
	}
	if !nominated[chore.SeedDigitalTwin] {
		names = append(names, chore.SeedDigitalTwin)
	}
	for _, name := range names {
		key := md.Project + "/" + name
		var outcome string
		err := repolock.With(root, repolock.Options{Purpose: "review-chore", Run: key}, func() error {
			var err error
			outcome, err = admitReviewChore(root, md.Project, name, consent, nominated[name])
			return err
		})
		if err != nil {
			moePrintf(stderr, "review: chore %s not opened: %v\n", key, err)
		} else if outcome != "" {
			moePrintf(stderr, "review: %s\n", outcome)
		}
	}
}

func admitReviewChore(root, projectID, name, consent string, nominated bool) (string, error) {
	if err := requireProject(root, projectID); err != nil {
		return "", err
	}
	d, err := chore.LoadCommitted(root, projectID, name)
	install := name == chore.SeedDigitalTwin && errors.Is(err, chore.ErrNotFound)
	if install {
		unused, err := chore.DefaultUnused(root, projectID, name)
		if err != nil || !unused {
			return "", err
		}
		d, err = chore.DefaultDefinition(projectID, name)
		if err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}

	tr := trailers.Block{Consent: consent, Chore: d.Key()}
	switch {
	case d.OnceIfMissing != "":
		owner, available, err := reviewAbsenceAdmission(root, d)
		if err != nil || !available {
			return "", err
		}
		if install {
			if err := chore.InstallDefaultLocked(root, d, consent); err != nil {
				return "", err
			}
			d, err = chore.LoadCommitted(root, projectID, name)
			if err != nil {
				return "", err
			}
			// Installation alone is no receipt. Check again before the
			// admission commit, including files outside the journal.
			owner, available, err = reviewAbsenceAdmission(root, d)
			if err != nil || !available {
				return "", err
			}
		}
		if owner != nil {
			entry := docket.Entry{Project: owner.Project, Slug: owner.ID}
			tr.Project, tr.Run, tr.Kind = owner.Project, owner.ID, trailers.KindChoreAdopt
			_, err := docket.UpdateLocked(root, docket.Change{
				Subject: "Docket " + entry.Key() + " for chore " + d.Key(), Trailers: tr,
				Edit:  func(current []docket.Entry) ([]docket.Entry, error) { return append(current, entry), nil },
				Check: func(e docket.Entry) error { return checkDocketRun(e, owner) },
			})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("queued existing %s for chore %s", entry.Key(), d.Key()), nil
		}
	case !nominated:
		return "", nil
	case !d.Judged():
		return "", fmt.Errorf("has no when criterion")
	default:
		mds, err := run.ScanPrefix(root, projectID+"/")
		if err != nil {
			return "", err
		}
		idx, err := run.BuildJournalIndex(root)
		if err != nil {
			return "", err
		}
		state := chore.Evaluate(d, mds, idx, time.Now())
		if state.OpenRun != "" || state.CooldownBlocking {
			return "", errors.New(state.Status())
		}
	}
	res, err := newChoreRun(root, d, tr, true)
	if err != nil {
		return "", err
	}
	family := "one-time"
	if d.Judged() {
		family = "judged"
	}
	return fmt.Sprintf("opened %s chore %s as %s/%s and appended it to the docket", family, d.Key(), projectID, res.Metadata.ID), nil
}

// reviewAbsenceAdmission returns a live, never-docketed owner to adopt,
// or nil when a fresh run may open. A spent condition is a normal no-op.
func reviewAbsenceAdmission(root string, d chore.Definition) (*run.Metadata, bool, error) {
	missing, _, err := chore.ObserveAbsence(root, d)
	if err != nil || !missing {
		return nil, false, err
	}
	if err := chore.CheckHistory(root); err != nil {
		return nil, false, err
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return nil, false, err
	}
	ownership, err := resolveAbsenceOwnership(root, d, idx)
	if err != nil || ownership.spent {
		return nil, false, err
	}
	body, _, err := journal.Read(root, docket.FileName)
	if err != nil {
		return nil, false, err
	}
	entries, err := docket.Parse(body)
	if err != nil {
		return nil, false, err
	}
	owner := ownership.open
	if owner == nil {
		if docket.IndexOf(entries, d.Key()) >= 0 {
			return nil, false, fmt.Errorf("docket entry %s has no verifiable chore owner", d.Key())
		}
		return nil, true, nil
	}
	if err := checkDocketRun(docket.Entry{Project: owner.Project, Slug: owner.ID}, owner); err != nil {
		return nil, false, err
	}
	for _, key := range ownership.entryKeys {
		// During a docket promotion, the source holds the entry until
		// the destination replaces it in the promotion mark.
		if docket.IndexOf(entries, key) >= 0 {
			return nil, false, nil
		}
		listed, err := docket.WasListed(root, key)
		if err != nil || listed {
			return nil, false, err
		}
	}
	return owner, true, nil
}

type absenceOwnership struct {
	open          *run.Metadata
	entryKeys     []string
	spent         bool
	lastCompleted time.Time
}

// resolveAbsenceOwnership distinguishes a live owner from facts that spend
// automatic admission. A promotion has one owner and can have two docket keys.
func resolveAbsenceOwnership(root string, d chore.Definition, idx *run.JournalIndex) (absenceOwnership, error) {
	var result absenceOwnership
	key := d.Key()
	prefix := d.Project + "/"
	result.lastCompleted = idx.ChoreSkipped[key]
	result.spent = !result.lastCompleted.IsZero()
	linkedChore := func(ref string) string {
		if adoption := idx.ChoreAdoptions[ref]; adoption.Key != "" {
			return adoption.Key
		}
		return idx.ChoreOpens[ref].Key
	}

	candidates := make(map[string]bool)
	add := func(ref string) {
		slug, sameProject := strings.CutPrefix(ref, prefix)
		if !sameProject || !run.ValidID(slug) {
			return
		}
		linked := linkedChore(ref)
		if linked == key || (linked == "" && slugBaseMatches([]string{slug}, d.Name)) {
			candidates[ref] = true
		}
	}
	runsDir := filepath.Join(root, project.Dir(d.Project), "runs")
	dirs, err := os.ReadDir(runsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	for _, dir := range dirs {
		if dir.IsDir() {
			add(prefix + dir.Name())
		}
	}
	for ref := range idx.LastActivity {
		add(ref)
	}
	destinations := make(map[string][]string)
	for ref, idea := range idx.IdeaByRun {
		if strings.HasPrefix(ref, prefix) {
			destinations[prefix+idea] = append(destinations[prefix+idea], ref)
		}
	}

	owners := make(map[string]*run.Metadata)
	sources := make(map[string][]string)
	for ref := range candidates {
		md, err := loadAbsenceOwner(root, d.Project, ref)
		if err != nil {
			return result, err
		}
		if idx.ChoreAdoptions[ref].Key == key {
			result.spent = true
		}
		if md.Workflow == dash.IdeaWorkflow {
			dest := idx.PromotedTo[ref]
			if dest == "" {
				switch pending := destinations[ref]; len(pending) {
				case 0:
				case 1:
					dest = pending[0]
				default:
					return result, fmt.Errorf("ambiguous promotion of %s", ref)
				}
			}
			if dest == "" && md.Status == run.StatusPromoted {
				return result, fmt.Errorf("cannot verify promotion destination of %s", ref)
			}
			if dest != "" {
				if linked := linkedChore(dest); linked != "" && linked != key {
					return result, fmt.Errorf("promotion of %s points to another chore's owner %s", ref, dest)
				}
				md, err = loadAbsenceOwner(root, d.Project, dest)
				if err != nil {
					return result, err
				}
				if md.Workflow != sdlcWorkflow {
					return result, fmt.Errorf("promotion of %s does not name an SDLC run", ref)
				}
				sources[dest] = append(sources[dest], ref)
				ref = dest
			}
		} else if md.Workflow != sdlcWorkflow && linkedChore(ref) != key {
			continue
		}
		owners[ref] = md
	}
	for ref, owner := range owners {
		if run.IsTerminal(owner.Status) {
			result.spent = true
			if when := idx.LastActivity[ref]; when.After(result.lastCompleted) {
				result.lastCompleted = when
			}
			continue
		}
		if result.open != nil {
			return result, fmt.Errorf("ambiguous owners for %s", key)
		}
		result.open = owner
		result.entryKeys = append(sources[ref], ref)
	}
	return result, nil
}

func loadAbsenceOwner(root, projectID, key string) (*run.Metadata, error) {
	p, slug, err := docket.SplitRef(key)
	if err != nil || p != projectID {
		return nil, fmt.Errorf("cannot verify chore owner %q", key)
	}
	md, err := run.LoadCommitted(root, p, slug)
	if err != nil {
		return nil, fmt.Errorf("cannot verify chore owner %s: %w", key, err)
	}
	if md.ID != slug || md.Project != p {
		return nil, fmt.Errorf("chore owner %s has mismatched metadata", key)
	}
	return md, nil
}

func evaluateChoreState(root string, d chore.Definition, mds []*run.Metadata, idx *run.JournalIndex, now time.Time) chore.State {
	if d.OnceIfMissing == "" {
		return chore.Evaluate(d, mds, idx, now)
	}
	st := chore.State{Definition: d}
	ownership, err := resolveAbsenceOwnership(root, d, idx)
	if err != nil {
		st.OwnershipProblem = err.Error()
		return st
	}
	st.LastCompleted = ownership.lastCompleted
	switch {
	case ownership.open != nil:
		st.OpenRun = ownership.open.ID
	case ownership.spent:
		st.AbsenceState = "one-time — admission spent"
	default:
		st.AbsenceState = choreAbsenceState(root, d)
	}
	return st
}

func choreAbsenceState(root string, d chore.Definition) string {
	missing, detail, err := chore.ObserveAbsence(root, d)
	if err != nil {
		return "one-time — inspection failed: " + err.Error()
	}
	if missing {
		return "one-time — " + detail + ", checked at review"
	}
	return "one-time — " + detail
}

// One-time seeds inspect the target recorded when the run was opened or
// adopted. The canonical checkout includes content absent from a stage worktree.
func oneTimeChorePrompt(root string, md *run.Metadata) string {
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return ""
	}
	runKey := md.Project + "/" + md.ID
	for _, event := range []run.ChoreEvent{idx.ChoreOpenForRun(runKey), idx.ChoreAdoptionForRun(runKey)} {
		name, sameProject := strings.CutPrefix(event.Key, md.Project+"/")
		if !sameProject {
			continue
		}
		path, err := chore.AbsenceTargetAt(root, event.Revision, md.Project, name)
		if err != nil {
			return fmt.Sprintf("## One-time chore target\n\nCould not read the target for %s from its journal commit: %v.\n", event.Key, err)
		}
		if path == "" {
			continue
		}
		d := chore.Definition{Project: md.Project, Name: name, OnceIfMissing: path}
		_, detail, err := chore.ObserveAbsence(root, d)
		if err != nil {
			detail = "inspection failed: " + err.Error()
		}
		return fmt.Sprintf("## One-time chore target\n\nCanonical project directory (read-only context)\n\n    %s\n\nAt stage entry, %q: %s.\n",
			filepath.Join(root, project.Dir(md.Project)), path, detail)
	}
	return ""
}

func reviewChoresSection(root string, md *run.Metadata) string {
	states, err := gatherChoreStates(root, md.Project)
	if err != nil {
		return ""
	}
	var judged, oneTime strings.Builder
	for _, st := range states {
		d := st.Definition
		if d.OnceIfMissing != "" {
			fmt.Fprintf(&oneTime, "- `%s` — `%s`: %s\n", d.Name, d.OnceIfMissing, st.Status())
		} else if d.Judged() && st.OpenRun == "" && !st.CooldownBlocking {
			fmt.Fprintf(&judged, "- `%s` — when %s\n", d.Name, d.When)
		}
	}
	if d, err := chore.DefaultDefinition(md.Project, chore.SeedDigitalTwin); err == nil {
		if unused, err := chore.DefaultUnused(root, md.Project, d.Name); err == nil && unused {
			if _, available, err := reviewAbsenceAdmission(root, d); err == nil && available {
				fmt.Fprintf(&oneTime, "- `%s` — `%s`: %s (shipped definition installs on admission)\n",
					d.Name, d.OnceIfMissing, choreAbsenceState(root, d))
			}
		}
	}
	var out strings.Builder
	if judged.Len() > 0 {
		out.WriteString("## Judged chores\n\n" +
			"Name chores whose `when` this run satisfies in the review gate's `chores` list.\n" +
			"A passing review queues eligible nominations on the docket.\n\n")
		out.WriteString(judged.String())
	}
	if oneTime.Len() > 0 {
		out.WriteString("\n## One-time chores\n\n" +
			"A passing review checks these conditions and queues eligible work on the docket.\n\n")
		out.WriteString(oneTime.String())
	}
	return out.String()
}
