package run

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/trailers"
)

// fixedNow returns an Options.Now that always yields t — so tests that
// assert on a dated slug suffix aren't sensitive to wall-clock drift.
func fixedNow(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

// newTestRoot initializes a throwaway git repo with scoped config so
// run.New can commit without touching ~/.gitconfig. The "-b main"
// rename matches the production root layout — tests that assert on
// branch names depend on it.
func newTestRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	return root
}

func TestNewRequiresWorkflow(t *testing.T) {
	root := newTestRoot(t)
	// Register the project so New's "project registered" check passes.
	if err := os.MkdirAll(filepath.Join(root, "projects", "tele"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(root, "projects", "tele", "project.json"),
		[]byte(`{"id":"tele"}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	_, err := New(root, "tele", Options{ID: "fix-it", Workflow: ""})
	if err == nil {
		t.Fatal("expected error for empty workflow, got nil")
	}
	if !strings.Contains(err.Error(), "workflow is required") {
		t.Fatalf("error should name the required field, got: %v", err)
	}
}

// seedProject registers projectID and commits the project.json so
// run.New's "working tree clean" precondition passes.
func seedProject(t *testing.T, root, projectID string) {
	t.Helper()
	rel := filepath.Join("projects", projectID, "project.json")
	if err := os.MkdirAll(filepath.Join(root, "projects", projectID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(root, rel),
		[]byte(`{"id":"`+projectID+`"}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", rel)
	gittest.Run(t, root, "commit", "-m", "register project "+projectID)
}

// TestNewExplicitSlugRefusesHistoryWithSuggestion: an operator-typed
// slug is never auto-suffixed, but if the caller picks a slug that's
// already in history we should refuse loudly *and* hand back a free
// alternative so the operator doesn't have to play the suffix game by
// hand.
func TestNewExplicitSlugRefusesHistoryWithSuggestion(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")

	if _, err := New(root, "tele", Options{Workflow: "sdlc", ID: "fix-it"}); err != nil {
		t.Fatalf("first New: %v", err)
	}
	deleteRunDir(t, root, "tele", "fix-it")

	_, err := New(root, "tele", Options{Workflow: "kb", ID: "fix-it"})
	if err == nil {
		t.Fatal("expected error reusing a historical slug explicitly, got nil")
	}
	msg := err.Error()
	for _, want := range []string{`"fix-it"`, "tele", "fix-it-2"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q:\n%s", want, msg)
		}
	}
}

// TestNewSlugNotInOtherProject is the guard against over-eager
// uniqueness: a slug used in project A must still be usable in project
// B. The history check is per-project.
func TestNewSlugNotInOtherProject(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "a")
	seedProject(t, root, "b")

	if _, err := New(root, "a", Options{ID: "fix-it", Workflow: "sdlc"}); err != nil {
		t.Fatalf("project a New: %v", err)
	}
	md, err := New(root, "b", Options{ID: "fix-it", Workflow: "sdlc"})
	if err != nil {
		t.Fatalf("project b New: %v", err)
	}
	if md.ID != "fix-it" {
		t.Fatalf("project b id = %q, want %q (cross-project slug reuse is legal)", md.ID, "fix-it")
	}
}

// TestNewPersistsReopenOf pins that Options.ReopenOf round-trips
// through run.json. The stage prompt assembler reads Metadata.ReopenOf
// to surface prior-run lineage without walking git per turn — if the
// field is lost on write, the section silently disappears for every
// reopen and the agent loses the cue.
func TestNewPersistsReopenOf(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")

	if _, err := New(root, "tele", Options{
		Workflow: "sdlc",
		ID:       "prior-slug",
	}); err != nil {
		t.Fatalf("seed prior: %v", err)
	}

	md, err := New(root, "tele", Options{
		Workflow: "sdlc",
		ID:       "new-slug",
		ReopenOf: "prior-slug",
	})
	if err != nil {
		t.Fatalf("New reopen: %v", err)
	}
	if md.ReopenOf != "prior-slug" {
		t.Fatalf("returned metadata ReopenOf = %q, want %q", md.ReopenOf, "prior-slug")
	}

	// And the value is durable on disk — the stage prompt re-loads
	// run.json on every turn, so the field must round-trip the JSON
	// boundary, not just live on the in-memory struct.
	loaded, err := Load(root, "tele", "new-slug")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.ReopenOf != "prior-slug" {
		t.Errorf("loaded ReopenOf = %q, want %q", loaded.ReopenOf, "prior-slug")
	}

	// Read the raw run.json so the json tag is pinned too — a typo
	// in the struct tag would still let the value round-trip through
	// the same encoder/decoder pair, but break any external reader.
	raw, err := os.ReadFile(filepath.Join(root, Dir("tele", "new-slug"), "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"reopen_of": "prior-slug"`) {
		t.Errorf("run.json missing reopen_of field:\n%s", raw)
	}

	// And the field is omitempty: a non-reopen run's run.json must
	// not carry an empty "reopen_of" key.
	fresh, err := New(root, "tele", Options{Workflow: "sdlc", ID: "no-reopen"})
	if err != nil {
		t.Fatalf("fresh New: %v", err)
	}
	if fresh.ReopenOf != "" {
		t.Errorf("non-reopen ReopenOf = %q, want empty", fresh.ReopenOf)
	}
	rawFresh, err := os.ReadFile(filepath.Join(root, Dir("tele", "no-reopen"), "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawFresh), "reopen_of") {
		t.Errorf("non-reopen run.json should omit reopen_of:\n%s", rawFresh)
	}
}

// TestLegacyPromoteToLoadsInert: a run.json written while ideas carried a
// workflow tag still loads; the field is read and nothing acts on it.
func TestLegacyPromoteToLoadsInert(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")
	md, err := New(root, "tele", Options{Workflow: "idea", ID: "cleanup-foo"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	path := filepath.Join(root, Dir("tele", md.ID), "run.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "promote_to") || strings.Contains(string(raw), "design_only") {
		t.Fatalf("a new run.json carries a retired field:\n%s", raw)
	}
	legacy := strings.Replace(string(raw), "{", `{"promote_to": "sdlc", "design_only": true,`, 1)
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(root, "tele", md.ID)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if loaded.PromoteTo != "sdlc" || !loaded.DesignOnly {
		t.Fatalf("legacy fields not read back: %+v", loaded)
	}
}

// deleteRunDir removes a run dir and commits the removal, so the
// working tree is clean again while the original `Open run` commit
// still sits in history — the state a manual `rm -rf` + commit leaves
// behind.
func deleteRunDir(t *testing.T, root, projectID, id string) {
	t.Helper()
	gittest.Run(t, root, "rm", "-rf", "--", Dir(projectID, id))
	gittest.Run(t, root, "commit", "-m", "delete run "+projectID+"/"+id)
}

// TestNewIDBaseFreeSlugNoSuffix covers the no-collision path through
// the IDBase branch: when runs/<base> is free, the slug is the base
// verbatim, no date. Unreachable via the CLI today (idea run dirs
// persist post-promote) but the code path exists and stays covered.
func TestNewIDBaseFreeSlugNoSuffix(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")

	md, err := New(root, "tele", Options{
		Workflow: "sdlc",
		IDBase:   "my-idea-slug",
		Now:      fixedNow(time.Date(2026, 4, 22, 9, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if md.ID != "my-idea-slug" {
		t.Fatalf("id = %q, want %q (free base should not date-suffix)", md.ID, "my-idea-slug")
	}
}

// TestNewIDBaseCollisionGetsDateSuffix is the main IDBase behavior:
// when the base is already taken, the slug becomes base-YYYY-MM-DD.
// Unlike Slugify-derived collisions (which get -N), IDBase collisions
// get an honest date that tells a reader *when* the second run opened.
func TestNewIDBaseCollisionGetsDateSuffix(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")

	// Seed the idea-shaped occupant at my-idea-slug.
	if _, err := New(root, "tele", Options{
		Workflow: "idea",
		ID:       "my-idea-slug",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Promote-style call with IDBase set; collision should resolve to
	// the dated form.
	md, err := New(root, "tele", Options{
		Workflow: "sdlc",
		IDBase:   "my-idea-slug",
		Now:      fixedNow(time.Date(2026, 4, 22, 9, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if md.ID != "my-idea-slug-2026-04-22" {
		t.Fatalf("id = %q, want %q", md.ID, "my-idea-slug-2026-04-22")
	}
}

// TestNewIDBaseSameDayDoubleCollisionFallsBackToCounter locks in the
// rare-but-real case where two promotes of the same idea slug happen
// on the same calendar day. The first resolves to base-YYYY-MM-DD; the
// second falls back to base-YYYY-MM-DD-2.
func TestNewIDBaseSameDayDoubleCollisionFallsBackToCounter(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")

	fixedDay := fixedNow(time.Date(2026, 4, 22, 9, 0, 0, 0, time.UTC))

	// Occupy both my-idea-slug and my-idea-slug-2026-04-22.
	if _, err := New(root, "tele", Options{
		Workflow: "idea",
		ID:       "my-idea-slug",
	}); err != nil {
		t.Fatalf("seed base: %v", err)
	}
	if _, err := New(root, "tele", Options{
		Workflow: "sdlc",
		IDBase:   "my-idea-slug",
		Now:      fixedDay,
	}); err != nil {
		t.Fatalf("seed dated: %v", err)
	}

	md, err := New(root, "tele", Options{
		Workflow: "sdlc",
		IDBase:   "my-idea-slug",
		Now:      fixedDay,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if md.ID != "my-idea-slug-2026-04-22-2" {
		t.Fatalf("id = %q, want %q", md.ID, "my-idea-slug-2026-04-22-2")
	}
}

// TestLoadMissingRunIsErrRunNotFound: a typo in the project or run id
// must surface as ErrRunNotFound so callers can render a clean message
// instead of leaking the per-turn worktree path through the raw os
// error. The default %v formatting must include both ids and not the
// path, since that path is what the operator actually sees on stderr.
func TestLoadMissingRunIsErrRunNotFound(t *testing.T) {
	root := newTestRoot(t)
	_, err := Load(root, "ghost", "missing")
	if err == nil {
		t.Fatal("expected error loading nonexistent run, got nil")
	}
	if !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("error should match ErrRunNotFound, got: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "ghost/missing") {
		t.Fatalf("error should name the project/run pair, got: %v", err)
	}
	if strings.Contains(msg, root) {
		t.Fatalf("error should not leak the on-disk path, got: %v", err)
	}
}

func TestLoadRequiresWorkflow(t *testing.T) {
	root := newTestRoot(t)
	runDir := filepath.Join(root, Dir("tele", "fix-it"))
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Intentionally omit the "workflow" key.
	md := map[string]any{
		"id":        "fix-it",
		"project":   "tele",
		"status":    StatusInProgress,
		"created":   "2026-04-01",
		"documents": map[string]any{},
	}
	b, err := json.Marshal(md)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "run.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = Load(root, "tele", "fix-it")
	if err == nil {
		t.Fatal("expected error loading run.json without workflow key, got nil")
	}
	if !strings.Contains(err.Error(), "workflow is required") {
		t.Fatalf("error should name the required field, got: %v", err)
	}
}

// TestJournalIndexLastActivityMatchesLastActivity is the load-bearing
// equivalence check: the batched index and the per-slug git log must
// agree for every run on disk. The board relies on that — replacing
// N×LastActivity with one map lookup is only safe if both return the
// same answer.
func TestJournalIndexLastActivityMatchesLastActivity(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string, when time.Time) {
		t.Helper()
		args := []string{"commit", "--allow-empty", "-m", subject + "\n\n" + body}
		if !when.IsZero() {
			stamp := when.Format(time.RFC3339)
			gittest.RunWithEnv(t, root, []string{
				"GIT_AUTHOR_DATE=" + stamp,
				"GIT_COMMITTER_DATE=" + stamp,
			}, args...)
			return
		}
		gittest.Run(t, root, args...)
	}
	// Two slugs, multiple commits each, including a backdated commit on
	// HEAD — that's the case `git log -1 --grep` resolves topologically
	// rather than by committer date, and the index has to agree. Both
	// carry MoE-Project so the index and the oracle key runs the same
	// qualified way.
	commitWith("Open run x/alpha", "MoE-Project: x\nMoE-Run: alpha\n", time.Time{})
	commitWith("Open run x/beta", "MoE-Project: x\nMoE-Run: beta\n", time.Time{})
	commitWith("work on alpha", "MoE-Project: x\nMoE-Run: alpha\n", time.Now().Add(-2*time.Hour))
	commitWith("work on beta backdated", "MoE-Project: x\nMoE-Run: beta\n",
		time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	for _, slug := range []string{"alpha", "beta"} {
		want, err := LastActivity(root, "x", slug)
		if err != nil {
			t.Fatalf("LastActivity %q: %v", slug, err)
		}
		key := "x/" + slug
		if !idx.LastActivity[key].Equal(want) {
			t.Errorf("slug %q: index=%v LastActivity=%v", slug, idx.LastActivity[key], want)
		}
	}
	// Runs not present in any commit are absent (zero time on lookup).
	if v, ok := idx.LastActivity["x/never"]; ok {
		t.Errorf("expected unknown run to be absent, got %v", v)
	}
}

// TestJournalIndexMemoizedOnHEAD pins the memo's three-part contract:
// while HEAD holds still a second call is served from cache, a new
// commit invalidates it and the rebuild sees the new trailer, and two
// roots never share an entry. Pointer identity is the observable — a
// rebuild allocates a fresh index, so `==` distinguishes hit from miss
// without exporting cache internals.
func TestJournalIndexMemoizedOnHEAD(t *testing.T) {
	root := newTestRoot(t)
	gittest.Commit(t, root, "Open run x/alpha\n\nMoE-Project: x\nMoE-Run: alpha\n")

	first, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	again, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex (same HEAD): %v", err)
	}
	if again != first {
		t.Error("same HEAD should serve the cached index, got a rebuild")
	}
	if _, ok := first.LastActivity["x/beta"]; ok {
		t.Fatal("beta is not committed yet — bad fixture")
	}

	gittest.Commit(t, root, "Open run x/beta\n\nMoE-Project: x\nMoE-Run: beta\n")
	after, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex (new HEAD): %v", err)
	}
	if after == first {
		t.Fatal("a new commit must invalidate the memo")
	}
	if _, ok := after.LastActivity["x/beta"]; !ok {
		t.Error("rebuilt index is missing the run committed after the first build")
	}

	// A second bureaucracy gets its own entry rather than the first
	// root's index.
	other := newTestRoot(t)
	gittest.Commit(t, other, "Open run y/gamma\n\nMoE-Project: y\nMoE-Run: gamma\n")
	otherIdx, err := BuildJournalIndex(other)
	if err != nil {
		t.Fatalf("BuildJournalIndex (other root): %v", err)
	}
	if otherIdx == after {
		t.Fatal("a distinct root must not share the first root's index")
	}
	if _, ok := otherIdx.LastActivity["y/gamma"]; !ok {
		t.Error("second root's index is missing its own run")
	}
	if _, ok := otherIdx.LastActivity["x/alpha"]; ok {
		t.Error("second root's index leaked the first root's runs")
	}
}

// TestJournalIndexDailyRunCount pins the histogram metric: a day's
// count is the number of *distinct* run slugs that committed that UTC
// day, so a run committing twice in a day counts once and two runs the
// same day count two.
func TestJournalIndexDailyRunCount(t *testing.T) {
	root := newTestRoot(t)
	commitOn := func(slug string, when time.Time) {
		t.Helper()
		stamp := when.Format(time.RFC3339)
		gittest.RunWithEnv(t, root, []string{
			"GIT_AUTHOR_DATE=" + stamp,
			"GIT_COMMITTER_DATE=" + stamp,
		}, "commit", "--allow-empty", "-m", "work\n\nMoE-Run: "+slug+"\n")
	}

	day1 := time.Date(2026, 6, 18, 9, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 6, 19, 9, 0, 0, 0, time.UTC)
	// day1: alpha commits twice (counts once), beta once → 2 distinct.
	commitOn("alpha", day1)
	commitOn("alpha", day1.Add(3*time.Hour))
	commitOn("beta", day1)
	// day2: only alpha → 1 distinct.
	commitOn("alpha", day2)

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got := idx.DailyRunCount["2026-06-18"]; got != 2 {
		t.Errorf("day1 count = %d, want 2 (alpha+beta, alpha deduped)", got)
	}
	if got := idx.DailyRunCount["2026-06-19"]; got != 1 {
		t.Errorf("day2 count = %d, want 1", got)
	}
	// A day with no activity is absent (zero on lookup).
	if got, ok := idx.DailyRunCount["2026-06-20"]; ok {
		t.Errorf("quiet day present with %d, want absent", got)
	}
}

// TestJournalIndexDailyRunCountByProject pins the per-(project,day)
// slice and the cross-project collision fix: two different runs that
// happen to share a slug, active the same day in different projects,
// count as two distinct runs globally and one in each project — keying
// on bare slug would have collapsed them to one.
func TestJournalIndexDailyRunCountByProject(t *testing.T) {
	root := newTestRoot(t)
	commitOn := func(project, slug string, when time.Time) {
		t.Helper()
		stamp := when.Format(time.RFC3339)
		gittest.RunWithEnv(t, root, []string{
			"GIT_AUTHOR_DATE=" + stamp,
			"GIT_COMMITTER_DATE=" + stamp,
		}, "commit", "--allow-empty", "-m",
			"work\n\nMoE-Project: "+project+"\nMoE-Run: "+slug+"\n")
	}

	day := time.Date(2026, 6, 18, 9, 0, 0, 0, time.UTC)
	// Same slug "shared" in two projects on the same day, plus an extra
	// run in alpha — global is the count of distinct (project, slug) pairs.
	commitOn("alpha", "shared", day)
	commitOn("beta", "shared", day)
	commitOn("alpha", "solo", day)

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	// Global: alpha/shared, beta/shared, alpha/solo → 3 distinct pairs.
	// A bare-slug key would have collapsed the two "shared" runs to 2.
	if got := idx.DailyRunCount["2026-06-18"]; got != 3 {
		t.Errorf("global count = %d, want 3 (alpha/shared, beta/shared, alpha/solo)", got)
	}
	if got := idx.DailyRunCountByProject["alpha"]["2026-06-18"]; got != 2 {
		t.Errorf("alpha count = %d, want 2 (shared+solo)", got)
	}
	if got := idx.DailyRunCountByProject["beta"]["2026-06-18"]; got != 1 {
		t.Errorf("beta count = %d, want 1 (shared)", got)
	}
	// An unknown project's slice is nil — reads as all-zero, which the
	// gather collapses to the (quiet) state.
	if got := idx.DailyRunCountByProject["ghost"]["2026-06-18"]; got != 0 {
		t.Errorf("unknown project count = %d, want 0", got)
	}
}

// TestJournalIndexCapturesPromotedToAndPRURL pins the multi-trailer
// extraction: PromotedTo/PRURL on a run-scoped commit must surface in
// the index without a second git log walk. Replaces N trailerValue
// forks dash used to do per row.
func TestJournalIndexCapturesPromotedToAndPRURL(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	// idea promoted to a run; the promotion commit carries both trailers.
	commitWith("Promote idea p/idea-x → p/run-y",
		"MoE-Run: idea-x\nMoE-Project: p\nMoE-Workflow: idea\nMoE-Promoted-To: p/run-y\n")
	// run pushed; the push commit carries MoE-PR alongside MoE-Run.
	commitWith("x",
		"MoE-Run: run-y\nMoE-Project: p\nMoE-PR: https://example.com/pr/42\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got := idx.PromotedTo["p/idea-x"]; got != "p/run-y" {
		t.Errorf("PromotedTo[p/idea-x] = %q, want %q", got, "p/run-y")
	}
	if got := idx.PRURL["p/run-y"]; got != "https://example.com/pr/42" {
		t.Errorf("PRURL[p/run-y] = %q, want %q", got, "https://example.com/pr/42")
	}
	// Unrelated runs read as the zero value, so callers don't need
	// presence checks.
	if got := idx.PromotedTo["p/never"]; got != "" {
		t.Errorf("PromotedTo[p/never] = %q, want \"\"", got)
	}
}

// TestJournalIndexWorkTurnTimeMatchesLatestWorkTurnSHA pins the
// load-bearing equivalence for the indexed stage-satisfaction path:
// every (project, run, doc) the index claims a time for must match
// what LatestWorkTurnSHA would return for the same key. Workflow.Next
// WithIndex relies on that — collapsing M×N forks into a map lookup
// is only safe when both produce the same answer.
func TestJournalIndexWorkTurnTimeMatchesLatestWorkTurnSHA(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string, when time.Time) {
		t.Helper()
		args := []string{"commit", "--allow-empty", "-m", subject + "\n\n" + body}
		if !when.IsZero() {
			stamp := when.Format(time.RFC3339)
			gittest.RunWithEnv(t, root, []string{
				"GIT_AUTHOR_DATE=" + stamp,
				"GIT_COMMITTER_DATE=" + stamp,
			}, args...)
			return
		}
		gittest.Run(t, root, args...)
	}
	workTurn := func(projectID, runID, docID string, when time.Time) {
		commitWith(
			"x",
			"MoE-Run: "+runID+"\nMoE-Project: "+projectID+"\nMoE-Workflow: sdlc\nMoE-Document: "+docID+"\nMoE-Kind: turn\n",
			when,
		)
	}
	// Two projects, same slug — the project leg of WorkTurnKey is the
	// thing keeping these from cross-satisfying each other (the same
	// invariant TestWorkflowNextIgnoresOtherProjectSameSlug pins for
	// the forking path).
	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	workTurn("a", "fix-bug", "design", t0)
	workTurn("a", "fix-bug", "code", t0.Add(time.Hour))
	workTurn("b", "fix-bug", "design", t0.Add(2*time.Hour))
	// Session-start commit must not register a work turn — it carries
	// no kind, which keeps it out of both paths.
	commitWith(
		"x",
		"MoE-Run: fix-bug\nMoE-Project: c\nMoE-Workflow: sdlc\nMoE-Document: code\n",
		t0.Add(3*time.Hour),
	)

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	cases := []struct {
		project, run, doc string
	}{
		{"a", "fix-bug", "design"},
		{"a", "fix-bug", "code"},
		{"b", "fix-bug", "design"},
		{"b", "fix-bug", "code"}, // never committed; both paths return zero
		{"c", "fix-bug", "code"}, // only a session-start; both paths return zero
		{"never", "nope", "design"},
	}
	for _, tc := range cases {
		_, want, err := LatestWorkTurnSHA(root, tc.project, tc.run, tc.doc)
		if err != nil {
			t.Fatalf("LatestWorkTurnSHA(%v): %v", tc, err)
		}
		got := idx.WorkTurnTime[WorkTurnKey{Project: tc.project, Run: tc.run, Doc: tc.doc}]
		if !got.Equal(want) {
			t.Errorf("(%s/%s/%s): index=%v LatestWorkTurnSHA=%v", tc.project, tc.run, tc.doc, got, want)
		}
	}
}

// TestJournalIndexAdvanceTimeMatchesLatestAdvanceSHA is the advance-marker
// twin of TestJournalIndexWorkTurnTimeMatchesLatestWorkTurnSHA: every
// (project, run, doc) the index claims an AdvanceTime for must match what
// LatestAdvanceSHA returns for the same key. stageSatisfied's advance
// check reads AdvanceTime on the dash index path and LatestAdvanceSHA on
// the per-call fork — they must agree or dash picks a different next stage
// than the chain prompt. Also pins that a work turn does not register an
// advance time (and vice versa): the two kinds key disjoint maps.
func TestJournalIndexAdvanceTimeMatchesLatestAdvanceSHA(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string, when time.Time) {
		t.Helper()
		args := []string{"commit", "--allow-empty", "-m", subject + "\n\n" + body}
		if !when.IsZero() {
			stamp := when.Format(time.RFC3339)
			gittest.RunWithEnv(t, root, []string{
				"GIT_AUTHOR_DATE=" + stamp,
				"GIT_COMMITTER_DATE=" + stamp,
			}, args...)
			return
		}
		gittest.Run(t, root, args...)
	}
	commit := func(kind, projectID, runID, docID string, when time.Time) {
		commitWith(
			"x",
			"MoE-Run: "+runID+"\nMoE-Project: "+projectID+"\nMoE-Workflow: sdlc\nMoE-Document: "+docID+"\nMoE-Kind: "+kind+"\n",
			when,
		)
	}
	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	// design advanced; code worked but never advanced.
	commit("turn", "a", "fix-bug", "design", t0)
	commit("advance", "a", "fix-bug", "design", t0.Add(time.Minute))
	commit("turn", "a", "fix-bug", "code", t0.Add(time.Hour))
	// Same slug in another project must not cross-satisfy.
	commit("advance", "b", "fix-bug", "design", t0.Add(2*time.Hour))

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	cases := []struct {
		project, run, doc string
	}{
		{"a", "fix-bug", "design"}, // has an advance marker
		{"a", "fix-bug", "code"},   // work-turn only, no advance → zero
		{"b", "fix-bug", "design"}, // advance in the other project
		{"never", "nope", "design"},
	}
	for _, tc := range cases {
		_, want, err := LatestAdvanceSHA(root, tc.project, tc.run, tc.doc)
		if err != nil {
			t.Fatalf("LatestAdvanceSHA(%v): %v", tc, err)
		}
		got := idx.AdvanceTime[WorkTurnKey{Project: tc.project, Run: tc.run, Doc: tc.doc}]
		if !got.Equal(want) {
			t.Errorf("(%s/%s/%s): index=%v LatestAdvanceSHA=%v", tc.project, tc.run, tc.doc, got, want)
		}
	}
	// A work-turn commit must not leak into AdvanceTime, and the advance
	// marker must not leak into WorkTurnTime — disjoint kinds, disjoint
	// maps.
	codeKey := WorkTurnKey{Project: "a", Run: "fix-bug", Doc: "code"}
	if v, ok := idx.AdvanceTime[codeKey]; ok {
		t.Errorf("code has no advance marker but AdvanceTime[code]=%v", v)
	}
	designKey := WorkTurnKey{Project: "a", Run: "fix-bug", Doc: "design"}
	if idx.WorkTurnTime[designKey].IsZero() {
		t.Errorf("design has a work-turn but WorkTurnTime[design] is zero")
	}
}

// TestJournalIndexPicksMostRecentTrailerValue: when a slug shows up
// on multiple commits each carrying a different MoE-PR (the closed →
// reopened case), the most recent value wins — same answer the
// per-row trailerValue used to give.
func TestJournalIndexPicksMostRecentTrailerValue(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	commitWith("push: first attempt", "MoE-Run: r\nMoE-Project: p\nMoE-PR: https://example.com/pr/1\n")
	commitWith("push: re-pushed after close", "MoE-Run: r\nMoE-Project: p\nMoE-PR: https://example.com/pr/2\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got := idx.PRURL["p/r"]; got != "https://example.com/pr/2" {
		t.Errorf("PRURL[p/r] = %q, want %q (most recent wins)", got, "https://example.com/pr/2")
	}
}

// TestJournalIndexPRHeadIsNewestAndLeavesPushFactsAlone: a head-only
// update record (MoE-PR-Head, no MoE-PR) moves PRHead to the newer sha
// while the PR URL and the push-consent pin stay on the first record.
func TestJournalIndexPRHeadIsNewestAndLeavesPushFactsAlone(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	commitWith("Push p/r", "MoE-Run: r\nMoE-Project: p\nMoE-Document: push\nMoE-PR: https://example.com/pr/1\nMoE-PR-Head: aaa\nMoE-Consent: dynamic\n")
	commitWith("Push p/r — PR head", "MoE-Run: r\nMoE-Project: p\nMoE-Document: push\nMoE-PR-Head: bbb\nMoE-Consent: static\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got := idx.PRHead["p/r"]; got != "bbb" {
		t.Errorf("PRHead[p/r] = %q, want bbb (newest wins)", got)
	}
	if got := idx.PRURL["p/r"]; got != "https://example.com/pr/1" {
		t.Errorf("PRURL[p/r] = %q, want the first record's URL", got)
	}
	if got := idx.PushConsent["p/r"]; got != "dynamic" {
		t.Errorf("PushConsent[p/r] = %q, want dynamic (the head record must not pin push consent)", got)
	}
}

// TestJournalIndexCapturesReopenedFrom: a reopen commit's
// MoE-Reopen-Of trailer lands in the index keyed by the new run's
// slug (the commit's MoE-Run value) → the prior slug. Mirrors the
// PromotedTo shape but read in the opposite direction; dash inverts
// the map to find unreopened candidates.
func TestJournalIndexCapturesReopenedFrom(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	// A reopen lands as an open commit on the new slug carrying
	// MoE-Reopen-Of pointing back at the prior slug.
	commitWith("Open run p/run-new from reopen of run-old",
		"MoE-Run: run-new\nMoE-Project: p\nMoE-Reopen-Of: run-old\n")
	// An unrelated run with no Reopen-Of must not pollute the map.
	commitWith("Open run p/loose",
		"MoE-Run: loose\nMoE-Project: p\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	// Key is qualified "<project>/<new-slug>"; the value stays a bare slug.
	if got := idx.ReopenedFrom["p/run-new"]; got != "run-old" {
		t.Errorf("ReopenedFrom[p/run-new] = %q, want %q", got, "run-old")
	}
	if _, ok := idx.ReopenedFrom["p/loose"]; ok {
		t.Errorf("ReopenedFrom[p/loose] should be absent for a run without the trailer")
	}
}

// TestJournalIndexCapturesSpawnedBy: a spawned run's open commit
// carries MoE-Spawned-By pointing at its spawner; the index keys it by
// the spawned run's slug → the qualified spawner, the same shape and
// direction as ReopenedFrom. A qualified trailer is kept verbatim; a
// legacy bare trailer normalizes to the spawned run's own project.
func TestJournalIndexCapturesSpawnedBy(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	// A tailed pulse opens carrying a qualified MoE-Spawned-By naming the
	// run that triggered it (the format new writers emit).
	commitWith("Open run p/pulse-2026-07-17",
		"MoE-Run: pulse-2026-07-17\nMoE-Project: p\nMoE-Spawned-By: p/ship-it\n")
	// A legacy commit carries a bare spawner slug; the builder qualifies it
	// with the spawned run's own project (all historical spawns were
	// same-project, so this is exact, not a guess).
	commitWith("Open run p/pulse-legacy",
		"MoE-Run: pulse-legacy\nMoE-Project: p\nMoE-Spawned-By: ship-it\n")
	// A run opened by hand carries no edge and must not pollute the map.
	commitWith("Open run p/loose",
		"MoE-Run: loose\nMoE-Project: p\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got := idx.SpawnedBy["p/pulse-2026-07-17"]; got != "p/ship-it" {
		t.Errorf("SpawnedBy[p/pulse-2026-07-17] = %q, want %q", got, "p/ship-it")
	}
	if got := idx.SpawnedBy["p/pulse-legacy"]; got != "p/ship-it" {
		t.Errorf("SpawnedBy[p/pulse-legacy] = %q, want legacy bare value normalized to %q", got, "p/ship-it")
	}
	if _, ok := idx.SpawnedBy["p/loose"]; ok {
		t.Errorf("SpawnedBy[p/loose] should be absent for a run without the trailer")
	}
}

// TestSlugTakenIgnoresPrefixAndCrossProjectSiblings: the anchored,
// project-scoped grep means `auth` is free when only `auth-2` (same
// project) or `auth` in another project carries history — no run dir,
// no exact same-project trailer. The old unanchored grep reported `auth`
// taken off `auth-2`'s history, walking NextFreeID further than needed
// and refusing valid slugs.
func TestSlugTakenIgnoresPrefixAndCrossProjectSiblings(t *testing.T) {
	root := newTestRoot(t)
	commit := func(body string) {
		gittest.Run(t, root, "commit", "--allow-empty", "-m", "open\n\n"+body)
	}
	// Prefix-extending sibling in the same project, and the same slug in
	// another project — neither should make alpha/auth "taken".
	commit("MoE-Project: alpha\nMoE-Run: auth-2\n")
	commit("MoE-Project: beta\nMoE-Run: auth\n")

	taken, err := SlugTaken(root, "alpha", "auth")
	if err != nil {
		t.Fatalf("SlugTaken: %v", err)
	}
	if taken {
		t.Error("SlugTaken(alpha, auth) = true; want false (only auth-2 and beta/auth have history)")
	}
	// The exact same-project run is still reported taken.
	if taken, err := SlugTaken(root, "alpha", "auth-2"); err != nil || !taken {
		t.Errorf("SlugTaken(alpha, auth-2) = (%v, %v); want (true, nil)", taken, err)
	}
}

// TestLatestWorkTurnSHAIgnoresPrefixSibling: a work turn on `auth-2`
// must not satisfy `auth`'s stage lookup — the anchored MoE-Run grep
// keeps the prefix sibling out, so a run with no work turn reads zero.
func TestLatestWorkTurnSHAIgnoresPrefixSibling(t *testing.T) {
	root := newTestRoot(t)
	gittest.Run(t, root, "commit", "--allow-empty", "-m",
		"x\n\nMoE-Project: alpha\nMoE-Run: auth-2\nMoE-Workflow: sdlc\nMoE-Document: design\nMoE-Kind: turn\n")

	sha, when, err := LatestWorkTurnSHA(root, "alpha", "auth", "design")
	if err != nil {
		t.Fatalf("LatestWorkTurnSHA: %v", err)
	}
	if sha != "" || !when.IsZero() {
		t.Errorf("LatestWorkTurnSHA(alpha, auth, design) = (%q, %v); want empty (auth-2's turn must not leak)", sha, when)
	}
}

// TestJournalIndexCrossProjectSameSlugDistinct: two runs sharing a slug
// in different projects get their own qualified index entries — a
// bare-slug key would have collapsed them, letting one project's PR /
// promotion / age read for the other's run.
func TestJournalIndexCrossProjectSameSlugDistinct(t *testing.T) {
	root := newTestRoot(t)
	commit := func(subject, body string, when time.Time) {
		stamp := when.Format(time.RFC3339)
		gittest.RunWithEnv(t, root, []string{
			"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp,
		}, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	tA := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	tB := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	// alpha/shared: a promoted idea with a PR. beta/shared: a plain run,
	// active a month later.
	commit("x",
		"MoE-Project: alpha\nMoE-Run: shared\nMoE-PR: https://example.com/pr/alpha\nMoE-Promoted-To: alpha/impl\n", tA)
	commit("x",
		"MoE-Project: beta\nMoE-Run: shared\nMoE-Workflow: sdlc\nMoE-Document: code\nMoE-Kind: turn\n", tB)

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got := idx.LastActivity["alpha/shared"]; !got.Equal(tA) {
		t.Errorf("LastActivity[alpha/shared] = %v, want %v", got, tA)
	}
	if got := idx.LastActivity["beta/shared"]; !got.Equal(tB) {
		t.Errorf("LastActivity[beta/shared] = %v, want %v", got, tB)
	}
	if got := idx.PromotedTo["alpha/shared"]; got != "alpha/impl" {
		t.Errorf("PromotedTo[alpha/shared] = %q, want alpha/impl", got)
	}
	// beta/shared carries no promotion — its entry must stay empty, not
	// borrow alpha's.
	if got := idx.PromotedTo["beta/shared"]; got != "" {
		t.Errorf("PromotedTo[beta/shared] = %q, want empty", got)
	}
	if got := idx.PRURL["beta/shared"]; got != "" {
		t.Errorf("PRURL[beta/shared] = %q, want empty (alpha's PR must not leak)", got)
	}
}

// TestJournalIndexChoreSkipped: a `moe chore skip` commit lands a
// MoE-Chore-Skipped trailer with no MoE-Run scope (like chain edits).
// The index must pick it up via the "^MoE-Chore" grep widening, and
// the most recent skip per chore wins (HEAD-first, first-seen).
func TestJournalIndexChoreSkipped(t *testing.T) {
	root := newTestRoot(t)
	commitWith := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	commitWith("chore: skip moe/readme-refresh",
		"MoE-Chore-Skipped: moe/readme-refresh\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if _, ok := idx.ChoreSkipped["moe/readme-refresh"]; !ok {
		t.Fatalf("ChoreSkipped[moe/readme-refresh] absent: %v", idx.ChoreSkipped)
	}
	// A bare MoE-Chore: line must not be misparsed as a skip.
	if _, ok := idx.ChoreSkipped["moe/other"]; ok {
		t.Errorf("ChoreSkipped should not contain an unrelated chore")
	}
}

// TestJournalIndexPushConsentPinsTheTerminalRecord: PushConsent is the
// provenance claim "this run shipped under a machine walk", so only the
// records that mean a ship may set it.
//
// The pin became load-bearing once every commit a walk lands carries
// MoE-Consent: a push stage's own session-start and work-turn commits
// carry MoE-Document: push too, so a ride whose push stage opened and
// then died would otherwise mint a shipped-by-machine hop for a run that
// never shipped. The pin is the ship's own trailers (PR, Merged or
// Closed); every headline here is junk so none of it can be read.
func TestJournalIndexUsesDocketTrailersAndKeepsLegacyChoreOpens(t *testing.T) {
	root := newTestRoot(t)
	commit := func(body string) string {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", "Record work\n\n"+body)
		return gittest.HeadSHA(t, root)
	}
	open := commit("MoE-Run: sample\nMoE-Project: a\nMoE-Chore: a/seed")
	commit("MoE-Run: sample\nMoE-Project: a\nMoE-Chore: a/older-adoption")
	commit("MoE-Run: sample\nMoE-Project: a\nMoE-Kind: chore-adopt\nMoE-Chore: a/adoption")
	commit("MoE-Docket-Added: a/sample\nMoE-Docket-Added: b/sample")
	commit("MoE-Docket-Removed: a/sample")
	// A mention in prose ends before the actual trailer block.
	commit("MoE-Docket-Added: a/unknown\nThe line above is quoted evidence.\n\nMoE-Run: other\nMoE-Project: a")
	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.ChoreOpenForRun("a/sample"); got != (ChoreEvent{Key: "a/seed", Revision: open}) {
		t.Fatalf("legacy opening provenance = %+v", got)
	}
	if got := idx.ChoreAdoptionForRun("a/sample"); got.Key != "a/adoption" {
		t.Fatalf("adoption provenance = %+v", got)
	}
	if idx.DocketEvents["a/sample"] != trailers.DocketRemoved ||
		idx.DocketEvents["b/sample"] != trailers.DocketAdded || idx.DocketEvents["a/unknown"] != "" {
		t.Fatalf("docket events = %+v", idx.DocketEvents)
	}
}

func TestJournalIndexPushConsentPinsTheTerminalRecord(t *testing.T) {
	root := newTestRoot(t)
	commit := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	// A ride that reached the push stage and got no further.
	commit("x",
		"MoE-Project: a\nMoE-Run: stalled\nMoE-Workflow: sdlc\nMoE-Document: push\nMoE-Session: 0f1e\nMoE-Consent: dynamic\n")
	commit("x",
		"MoE-Project: a\nMoE-Run: stalled\nMoE-Workflow: sdlc\nMoE-Document: push\nMoE-Kind: turn\nMoE-Session: 0f1e\nMoE-Consent: dynamic\n")
	// A ride that opened a PR, a ride that shipped, an upstream merge
	// `moe sync` reconciled and an upstream close it reconciled.
	commit("x",
		"MoE-Project: a\nMoE-Run: opened\nMoE-Workflow: sdlc\nMoE-Document: push\nMoE-PR: https://example.com/pr/9\nMoE-Consent: dynamic\n")
	commit("x",
		"MoE-Project: a\nMoE-Run: shipped\nMoE-Workflow: sdlc\nMoE-Document: push\nMoE-Merged: deadbeef\nMoE-Consent: dynamic\n")
	commit("x",
		"MoE-Project: a\nMoE-Run: reconciled\nMoE-Workflow: sdlc\nMoE-Document: push\nMoE-Merged: cafebabe\nMoE-Consent: static\n")
	commit("x",
		"MoE-Project: a\nMoE-Run: dropped\nMoE-Workflow: sdlc\nMoE-Document: push\nMoE-Closed: https://example.com/pr/8\nMoE-Consent: static\n")
	// The gitlink bump sync.BumpOne lands right after a ride's merge
	// record, and is consent-stamped so the heartbeat's sweep-exit walk
	// reads it as the machine's. Pin that it still isn't a ship record:
	// it carries no MoE-Run, so the slug gate above drops it before any
	// of these arms, and no MoE-Document either. A pin, not a
	// discriminating test — no single-line mutation of the push arm
	// makes it fail.
	commit("sync: bump project pointers", "a: 782f4cb..f07455f\n\nMoE-Consent: dynamic\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if len(idx.PushConsent) != 4 {
		t.Errorf("PushConsent = %v, want exactly the four ship records — a pointer bump is not a ship", idx.PushConsent)
	}
	if got, ok := idx.PushConsent["a/stalled"]; ok {
		t.Errorf("PushConsent[a/stalled] = %q, want absent — the run never shipped", got)
	}
	if got, want := idx.PushConsent["a/shipped"], "dynamic"; got != want {
		t.Errorf("PushConsent[a/shipped] = %q, want %q", got, want)
	}
	for key, want := range map[string]string{"a/opened": "dynamic", "a/reconciled": "static", "a/dropped": "static"} {
		if got := idx.PushConsent[key]; got != want {
			t.Errorf("PushConsent[%s] = %q, want %q", key, got, want)
		}
	}
}

// TestJournalIndexConsentUnstampedHistoryIsUnknown: commits written
// before the trailer landed must leave every consent map empty. Absence
// is unknown, and the UI's honesty rule depends on it never being
// mistaken for a positive "operator did this" claim.
func TestJournalIndexConsentUnstampedHistoryIsUnknown(t *testing.T) {
	root := newTestRoot(t)
	gittest.Run(t, root, "commit", "--allow-empty", "-m",
		"start: a/old\n\nMoE-Project: a\nMoE-Run: old\nMoE-Spawned-By: a/pulse-0\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got, want := idx.SpawnedBy["a/old"], "a/pulse-0"; got != want {
		t.Fatalf("SpawnedBy[a/old] = %q, want %q", got, want)
	}
	if _, ok := idx.SpawnConsent["a/old"]; ok {
		t.Errorf("SpawnConsent[a/old] present, want absent for pre-trailer history")
	}
}

// TestNewIgnoresUntrackedFiles: the clean-tree precondition fronts a
// path-scoped `git add` + `git commit`, so a file outside the index can
// never ride along. Counting untracked files made the guard unreachable
// from any agent sandbox, which always carries untracked `.claude/` and
// `.mcp.json` bind mounts.
func TestNewIgnoresUntrackedFiles(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")

	if err := os.WriteFile(filepath.Join(root, "stray.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(root, "tele", Options{Workflow: "idea", ID: "capture-me"}); err != nil {
		t.Fatalf("New with an untracked stray: %v", err)
	}
	// And the stray is still sitting there uncommitted — the run's
	// commit staged only its own paths.
	entries, err := gitStatusPaths(t, root)
	if err != nil {
		t.Fatal(err)
	}
	if !entries["stray.txt"] {
		t.Fatalf("stray.txt should still be untracked after the open commit, status was %v", entries)
	}
}

// TestNewRefusesStagedForeignChange is the leg the guard actually
// earns: a staged change rides any bare `git commit`, so New must still
// refuse on it after the untracked narrowing.
func TestNewRefusesStagedForeignChange(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")

	if err := os.WriteFile(filepath.Join(root, "foreign.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", "foreign.txt")

	_, err := New(root, "tele", Options{Workflow: "idea", ID: "capture-me"})
	if err == nil {
		t.Fatal("expected refusal on a staged foreign change, got nil")
	}
	if !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("error should name the dirty tree, got: %v", err)
	}
}

// TestNewRefusesModifiedTrackedFile: an unstaged edit to a tracked file
// can't ride the commit either, but refusing keeps the quiescent-tree
// stance for files the bureaucracy owns — matching git's own dirty
// definition for rebase.
func TestNewRefusesModifiedTrackedFile(t *testing.T) {
	root := newTestRoot(t)
	seedProject(t, root, "tele")

	rel := filepath.Join("projects", "tele", "project.json")
	if err := os.WriteFile(filepath.Join(root, rel), []byte(`{"id":"tele","edited":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := New(root, "tele", Options{Workflow: "idea", ID: "capture-me"})
	if err == nil {
		t.Fatal("expected refusal on a modified tracked file, got nil")
	}
	if !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("error should name the dirty tree, got: %v", err)
	}
}

// gitStatusPaths reports the porcelain status of root as a path set.
func gitStatusPaths(t *testing.T, root string) (map[string]bool, error) {
	t.Helper()
	entries, err := git.Status(root)
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, e := range entries {
		paths[e.Path] = true
	}
	return paths, nil
}

// TestJournalIndexLastOperatorActivityExcludesTheMachinesStamps is the
// index half of the kick floor's reap hold. The release rule the floor
// asks about is "did anyone touch this run by hand since the note",
// and the whole reason it can be a rule is that the machine's own
// commits are excluded — the reap's tombstone is itself a run-scoped
// commit landing after the note it writes.
func TestJournalIndexLastOperatorActivityExcludesTheMachinesStamps(t *testing.T) {
	root := newTestRoot(t)
	commit := func(subject, body string, when time.Time) {
		t.Helper()
		stamp := when.Format(time.RFC3339)
		gittest.RunWithEnv(t, root, []string{
			"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp,
		}, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	var (
		tOpen  = time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)
		tNote  = time.Date(2026, 8, 21, 9, 0, 0, 0, time.UTC)
		tReap  = time.Date(2026, 8, 22, 9, 0, 0, 0, time.UTC)
		tSpawn = time.Date(2026, 8, 23, 9, 0, 0, 0, time.UTC)
	)
	// Oldest first, so HEAD-first order is the reverse: the walk must
	// still land on the newest *unstamped* commit rather than the newest
	// commit outright.
	commit("open: alpha/held", "MoE-Project: alpha\nMoE-Run: held\n", tOpen)
	commit("input: added a note", "MoE-Project: alpha\nMoE-Run: held\nMoE-Input-Added: 1\n", tNote)
	commit("reap: alpha/held", "MoE-Project: alpha\nMoE-Run: held\nMoE-Consent: dynamic\n", tReap)
	commit("open: alpha/held", "MoE-Project: alpha\nMoE-Run: held\nMoE-Spawned-By: alpha/parent\n", tSpawn)
	// A run the machine has only ever touched has no entry at all — the
	// absence is what "nobody has touched this by hand" reads as.
	commit("reap: alpha/machine-only", "MoE-Project: alpha\nMoE-Run: machine-only\nMoE-Consent: dynamic\n", tReap)

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got := idx.LastActivity["alpha/held"]; !got.Equal(tSpawn) {
		t.Errorf("LastActivity[alpha/held] = %v, want the newest commit %v", got, tSpawn)
	}
	if got := idx.LastOperatorActivity["alpha/held"]; !got.Equal(tNote) {
		t.Errorf("LastOperatorActivity[alpha/held] = %v, want the note %v — the reap and the spawn are the machine's",
			got, tNote)
	}
	if got, ok := idx.LastOperatorActivity["alpha/machine-only"]; ok {
		t.Errorf("LastOperatorActivity[alpha/machine-only] = %v, want absent", got)
	}
	if got := idx.LastActivity["alpha/machine-only"]; !got.Equal(tReap) {
		t.Errorf("LastActivity[alpha/machine-only] = %v, want %v — the narrowing must not drop the run from LastActivity",
			got, tReap)
	}
}

// TestJournalIndexOperatorSinceTurnFollowsJournalOrder is the index half
// of the docket's gate park: whether an operator commit sits above a
// doc's latest turn is read from where the walk met it, not from
// committer seconds, so a same-second note counts and the turn commit
// never counts itself.
func TestJournalIndexOperatorSinceTurnFollowsJournalOrder(t *testing.T) {
	root := newTestRoot(t)
	commit := func(subject, body string, when time.Time) {
		t.Helper()
		stamp := when.Format(time.RFC3339)
		gittest.RunWithEnv(t, root, []string{
			"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp,
		}, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	at := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	scope := func(slug string) string { return "MoE-Project: alpha\nMoE-Run: " + slug + "\n" }
	turn := func(slug, doc, consent string) string {
		b := scope(slug) + "MoE-Document: " + doc + "\nMoE-Kind: turn\n"
		if consent != "" {
			b += "MoE-Consent: " + consent + "\n"
		}
		return b
	}
	note := func(slug string) string { return scope(slug) + "MoE-Input-Added: 1\n" }

	// Every commit below lands in the same second unless named otherwise.
	commit("turn", turn("stamped", "design", "dynamic"), at)
	commit("harvest", scope("stamped")+"MoE-Consent: dynamic\n", at)

	commit("turn", turn("noted", "design", "dynamic"), at)
	commit("input", note("noted"), at)

	commit("turn", turn("by-hand", "design", ""), at)

	commit("turn", turn("by-hand-noted", "design", ""), at)
	commit("input", note("by-hand-noted"), at)

	commit("input", note("below"), at)
	commit("turn", turn("below", "design", "dynamic"), at)

	commit("turn", turn("stepped-back", "design", "dynamic"), at)
	commit("input", note("stepped-back"), at.Add(-2*time.Second))

	commit("turn", turn("two-docs", "design", "dynamic"), at)
	commit("input", note("two-docs"), at)
	commit("turn", turn("two-docs", "build", "dynamic"), at)

	// A note on a side branch off the turn, stamped behind the turn, merged
	// after the main line moved on: the default date walk reaches the turn
	// through the main line before the note, topo order never does.
	commit("turn", turn("merged", "design", "dynamic"), at.Add(100*time.Second))
	gittest.Run(t, root, "branch", "side")
	commit("main moves", "", at.Add(200*time.Second))
	gittest.Run(t, root, "checkout", "-q", "side")
	commit("input", note("merged"), at)
	gittest.Run(t, root, "checkout", "-q", "-")
	stamp := at.Add(300 * time.Second).Format(time.RFC3339)
	gittest.RunWithEnv(t, root, []string{"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp},
		"merge", "-q", "--no-ff", "-m", "merge side", "side")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	for _, tc := range []struct {
		slug, doc string
		want      bool
		why       string
	}{
		{"stamped", "design", false, "a consent-stamped commit above the turn is the machine's"},
		{"noted", "design", true, "an unstamped note above the turn in its own second"},
		{"by-hand", "design", false, "an operator-run turn is not a touch after itself"},
		{"by-hand-noted", "design", true, "a note above an operator-run turn"},
		{"below", "design", false, "a note below the turn, same second"},
		{"stepped-back", "design", true, "a note above the turn stamped two seconds earlier"},
		{"two-docs", "design", true, "the note sits above the design turn"},
		{"two-docs", "build", false, "the note sits below the build turn"},
		{"merged", "design", true, "a note merged in from a branch off the turn"},
	} {
		k := WorkTurnKey{Project: "alpha", Run: tc.slug, Doc: tc.doc}
		if got := idx.OperatorSinceTurn[k]; got != tc.want {
			t.Errorf("OperatorSinceTurn[%s/%s] = %v, want %v: %s", tc.slug, tc.doc, got, tc.want, tc.why)
		}
		if got := idx.WorkTurnTime[k]; got.IsZero() {
			t.Errorf("WorkTurnTime[%s/%s] is zero", tc.slug, tc.doc)
		}
	}
}

// TestJournalIndexBookkeepingIsNotAnOperatorTouch: a commit moe lands as
// the consequence of a turn says so with MoE-Kind, and neither floor reads
// it as the operator's, though it carries no consent. An unstamped commit
// with no kind — the shape of a session start or any act no writer has
// classified — still counts: that is the direction an unlisted writer
// fails in.
func TestJournalIndexBookkeepingIsNotAnOperatorTouch(t *testing.T) {
	root := newTestRoot(t)
	commit := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	cases := []struct {
		slug, kind string
		touched    bool
	}{
		{"harvested", trailers.KindBookkeeping, false},
		{"diagnosed", trailers.KindDiagnostic, false},
		{"started", "", true},
	}
	for _, tc := range cases {
		scope := "MoE-Project: alpha\nMoE-Run: " + tc.slug + "\nMoE-Workflow: sdlc\n"
		// A consented turn, so the only unstamped commit is the one above it.
		commit("turn", scope+"MoE-Document: design\nMoE-Kind: turn\nMoE-Consent: dynamic\n")
		above := scope
		if tc.kind != "" {
			above += "MoE-Kind: " + tc.kind + "\n"
		}
		commit("above", above)
	}
	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		k := WorkTurnKey{Project: "alpha", Run: tc.slug, Doc: "design"}
		if got := idx.OperatorSinceTurn[k]; got != tc.touched {
			t.Errorf("OperatorSinceTurn[%s] = %v, want %v", tc.slug, got, tc.touched)
		}
		if _, got := idx.LastOperatorActivity["alpha/"+tc.slug]; got != tc.touched {
			t.Errorf("LastOperatorActivity[%s] set = %v, want %v", tc.slug, got, tc.touched)
		}
	}
}

// TestJournalIndexOpenCommitMarks: the three marks a run's *opening* can
// carry besides a spawner — a harvest source, the consent on the open
// itself, and the consent on a promotion. Each is what tells a reader
// that a run with no MoE-Spawned-By was still the machine's doing.
func TestJournalIndexOpenCommitMarks(t *testing.T) {
	root := newTestRoot(t)
	commit := func(subject, body string) {
		t.Helper()
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	// A followups harvest inside a bang cascade's close.
	commit("x",
		"MoE-Run: harvested\nMoE-Project: a\nMoE-Kind: open\nMoE-From-Run: a/source\nMoE-Consent: none\n")
	// A survey a dynamic sweep minted: consent and nothing else.
	commit("x", "MoE-Run: pulse-1\nMoE-Project: a\nMoE-Kind: open\nMoE-Consent: dynamic\n")
	// An operator's own open, and a machine work turn landing on it
	// afterwards. Every commit of a walk is consent-stamped, so without
	// the kind pin this second commit would speak for an opening
	// nobody stamped.
	commit("x", "MoE-Run: by-hand\nMoE-Project: a\nMoE-Kind: open\n")
	commit("x",
		"MoE-Run: by-hand\nMoE-Project: a\nMoE-Document: design\nMoE-Kind: turn\nMoE-Consent: static\n")
	// Two promotions, one driven by a sweep's kick and one typed.
	commit("Promote idea a/idea-1 → a/run-1",
		"MoE-Run: idea-1\nMoE-Project: a\nMoE-Promoted-To: a/run-1\nMoE-Consent: dynamic\n")
	commit("Promote idea a/idea-2 → a/run-2",
		"MoE-Run: idea-2\nMoE-Project: a\nMoE-Promoted-To: a/run-2\n")

	idx, err := BuildJournalIndex(root)
	if err != nil {
		t.Fatalf("BuildJournalIndex: %v", err)
	}
	if got, want := idx.FromRun["a/harvested"], "a/source"; got != want {
		t.Errorf("FromRun[a/harvested] = %q, want %q", got, want)
	}
	if got, want := idx.OpenConsent["a/harvested"], "none"; got != want {
		t.Errorf("OpenConsent[a/harvested] = %q, want %q", got, want)
	}
	if got, want := idx.OpenConsent["a/pulse-1"], "dynamic"; got != want {
		t.Errorf("OpenConsent[a/pulse-1] = %q, want %q", got, want)
	}
	if got, ok := idx.OpenConsent["a/by-hand"]; ok {
		t.Errorf("OpenConsent[a/by-hand] = %q, want absent — only the open commit's own consent counts", got)
	}
	if got, want := idx.PromoteConsent["a/idea-1"], "dynamic"; got != want {
		t.Errorf("PromoteConsent[a/idea-1] = %q, want %q", got, want)
	}
	if got, want := idx.PromotedTo["a/idea-2"], "a/run-2"; got != want {
		t.Fatalf("PromotedTo[a/idea-2] = %q, want %q", got, want)
	}
	if got, ok := idx.PromoteConsent["a/idea-2"]; ok {
		t.Errorf("PromoteConsent[a/idea-2] = %q, want absent — an operator promote stamps nothing", got)
	}
}

// LastActivity is the per-run oracle TestJournalIndexLastActivityMatchesLastActivity
// checks JournalIndex.LastActivity against: the committer time of the most
// recent commit carrying both MoE-Project: <projectID> and MoE-Run: <runID>,
// or the zero time. Slugs are only per-project unique, so the project leg
// keeps two same-slug runs apart; the anchored greps keep `auth` from
// matching `auth-2`.
func LastActivity(root, projectID, runID string) (time.Time, error) {
	out, err := git.Output(root,
		"log", "-1",
		"--all-match",
		"--grep", trailers.GrepPattern("MoE-Project", projectID),
		"--grep", trailers.GrepPattern("MoE-Run", runID),
		"--format=%ct",
	)
	if err != nil {
		return time.Time{}, fmt.Errorf("run: git log: %w", err)
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return time.Time{}, nil
	}
	epoch, err := strconv.ParseInt(line, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("run: parse %%ct %q: %w", line, err)
	}
	return time.Unix(epoch, 0).UTC(), nil
}

// TestWorkTurnDocsScopesToOneRun pins the journal read the review loop's
// cap counts from: only this run's work turns, newest first, across
// documents — not a sibling run's, not the same slug in another
// project, not a session-start commit, and not a commit that only has a
// work-turn headline. A looser grep here silently moves the cap.
func TestWorkTurnDocsScopesToOneRun(t *testing.T) {
	root := newTestRoot(t)
	t0 := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	i := 0
	commit := func(subject, kind, projectID, runID, docID string) {
		t.Helper()
		i++
		stamp := t0.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		if kind != "" {
			kind = "MoE-Kind: " + kind + "\n"
		}
		gittest.RunWithEnv(t, root, []string{"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp},
			"commit", "--allow-empty", "-m", subject+"\n\n"+
				"MoE-Run: "+runID+"\nMoE-Project: "+projectID+"\nMoE-Workflow: sdlc\nMoE-Document: "+docID+"\n"+kind)
	}
	commit("x", "turn", "moe", "loop", "design")
	commit("x", "turn", "moe", "loop", "build")
	commit("x", "turn", "moe", "loop", "review")
	commit("x", "turn", "moe", "other", "review")                     // sibling run
	commit("x", "turn", "lightpool", "loop", "review")                // same slug, other project
	commit("x", "", "moe", "loop", "review")                          // session start
	commit("Update review for moe/loop", "", "moe", "loop", "review") // headline, no kind
	commit("x", "turn", "moe", "loop", "build")
	commit("x", "turn", "moe", "loop", "review")

	got, err := WorkTurnDocs(root, "moe", "loop")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"review", "build", "review", "build", "design"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("WorkTurnDocs = %v, want %v", got, want)
	}

	none, err := WorkTurnDocs(root, "moe", "never")
	if err != nil || len(none) != 0 {
		t.Fatalf("WorkTurnDocs(never) = %v, %v; want empty, nil", none, err)
	}
}
