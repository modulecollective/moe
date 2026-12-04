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
	if passed, err := reviewStageGate(root, md); err != nil || !passed {
		return
	}
	body, exists, err := journal.Read(root, run.ContentPath(md.Project, md.ID, "review"))
	if err != nil || !exists {
		return
	}
	extras, err := readReviewGateExtras(string(body))
	if err != nil {
		return
	}
	consent := walkConsent()
	if consent == "" {
		consent = rideNone.String()
	}
	var names []string
	nominated := make(map[string]bool)
	for _, raw := range extras.Chores {
		name := strings.TrimSpace(raw)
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
			tr.Project, tr.Run = owner.Project, owner.ID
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
	if !idx.ChoreSkipped[d.Key()].IsZero() {
		return nil, false, nil
	}
	owner, adoptedIdea, err := resolveAbsenceOwner(root, d, idx)
	if err != nil {
		return nil, false, err
	}
	if owner != nil {
		if run.IsTerminal(owner.Status) || adoptedIdea {
			return nil, false, nil
		}
		if err := checkDocketRun(docket.Entry{Project: owner.Project, Slug: owner.ID}, owner); err != nil {
			return nil, false, err
		}
	}
	body, _, err := journal.Read(root, docket.FileName)
	if err != nil {
		return nil, false, err
	}
	entries, err := docket.Parse(body)
	if err != nil {
		return nil, false, err
	}
	if owner == nil {
		if docket.IndexOf(entries, d.Key()) >= 0 {
			return nil, false, fmt.Errorf("docket entry %s has no verifiable chore owner", d.Key())
		}
		return nil, true, nil
	}
	key := owner.Project + "/" + owner.ID
	if docket.IndexOf(entries, key) >= 0 {
		return nil, false, nil
	}
	listed, err := docket.WasListed(root, key)
	return owner, !listed && err == nil, err
}

func resolveAbsenceOwner(root string, d chore.Definition, idx *run.JournalIndex) (*run.Metadata, bool, error) {
	prefix := d.Project + "/"
	candidates := make(map[string]bool)
	add := func(key string) {
		slug, sameProject := strings.CutPrefix(key, prefix)
		if !sameProject || !run.ValidID(slug) {
			return
		}
		linked := idx.ChoreByRun[key]
		if linked == d.Key() || (linked == "" && slugBaseMatches([]string{slug}, d.Name)) {
			candidates[key] = true
		}
	}
	runsDir := filepath.Join(root, project.Dir(d.Project), "runs")
	dirs, err := os.ReadDir(runsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	for _, dir := range dirs {
		if dir.IsDir() {
			add(prefix + dir.Name())
		}
	}
	for key := range idx.LastActivity {
		add(key)
	}

	owners := make(map[string]*run.Metadata)
	adoptedIdea := false
	for key := range candidates {
		md, err := loadAbsenceOwner(root, d.Project, key)
		if err != nil {
			return nil, false, err
		}
		if md.Workflow == dash.IdeaWorkflow {
			dest := idx.PromotedTo[key]
			if dest == "" {
				// A destination open can land before the source mark.
				for candidate := range candidates {
					if idx.IdeaByRun[candidate] != md.ID {
						continue
					}
					if dest != "" {
						return nil, false, fmt.Errorf("ambiguous promotion of %s", key)
					}
					dest = candidate
				}
			}
			if dest != "" {
				adoptedIdea = adoptedIdea || idx.ChoreByRun[key] == d.Key()
				if linked := idx.ChoreByRun[dest]; linked != "" && linked != d.Key() {
					return nil, false, fmt.Errorf("promotion of %s points to another chore's owner %s", key, dest)
				}
				md, err = loadAbsenceOwner(root, d.Project, dest)
				if err != nil {
					return nil, false, err
				}
				if md.Workflow != sdlcWorkflow {
					return nil, false, fmt.Errorf("promotion of %s does not name an SDLC run", key)
				}
				key = dest
			} else if md.Status == run.StatusPromoted {
				return nil, false, fmt.Errorf("cannot verify promotion destination of %s", key)
			}
		} else if md.Workflow != sdlcWorkflow && idx.ChoreByRun[key] != d.Key() {
			continue
		}
		owners[key] = md
	}
	if len(owners) > 1 {
		return nil, false, fmt.Errorf("ambiguous owners for %s", d.Key())
	}
	for _, owner := range owners {
		return owner, adoptedIdea, nil
	}
	return nil, false, nil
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

func choreAbsenceState(root string, s chore.State) string {
	if !s.LastCompleted.IsZero() {
		return "one-time — admission spent"
	}
	missing, detail, err := chore.ObserveAbsence(root, s.Definition)
	if err != nil {
		return "one-time — inspection failed: " + err.Error()
	}
	if missing {
		return "one-time — " + detail + ", checked at review"
	}
	return "one-time — " + detail
}

// One-time seeds need the canonical checkout's observation, including
// content that could not have travelled with the session worktree.
func oneTimeChorePrompt(root string, md *run.Metadata) string {
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return ""
	}
	runKey := md.Project + "/" + md.ID
	choreKey := idx.ChoreByRun[runKey]
	if choreKey == "" && idx.IdeaByRun[runKey] != "" {
		choreKey = idx.ChoreByRun[md.Project+"/"+idx.IdeaByRun[runKey]]
	}
	name, sameProject := strings.CutPrefix(choreKey, md.Project+"/")
	if !sameProject {
		return ""
	}
	spec, err := chore.LoadSpec(root, md.Project, name)
	if err != nil || spec.OnceIfMissing == "" {
		return ""
	}
	d := chore.Definition{Project: md.Project, Name: name, OnceIfMissing: spec.OnceIfMissing}
	_, detail, err := chore.ObserveAbsence(root, d)
	if err != nil {
		detail = "inspection failed: " + err.Error()
	}
	return fmt.Sprintf("## One-time chore target\n\nCanonical project directory (read-only context)\n\n    %s\n\nAt stage entry, %q: %s.\n",
		filepath.Join(root, project.Dir(md.Project)), spec.OnceIfMissing, detail)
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
					d.Name, d.OnceIfMissing, choreAbsenceState(root, chore.State{Definition: d}))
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
