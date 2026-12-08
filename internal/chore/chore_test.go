package chore

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
)

// writeChore lays down projects/<proj>/chores/<name>/ with the given
// files under root, creating parents as needed.
func writeChore(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAllReadsChoreJSON(t *testing.T) {
	root := t.TempDir()
	writeChore(t, root, "projects/moe/project.json", `{"id":"moe"}`)
	writeChore(t, root, "projects/moe/chores/bump-deps/chore.json",
		`{"trigger":"go.mod","workflow":"sdlc","cadence":"720h","cooldown":"48h"}`)
	writeChore(t, root, "projects/moe/chores/bump-deps/prompt.md", "bump the deps\n")

	defs, err := LoadAll(root)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(defs) != 1 {
		t.Fatalf("len(defs)=%d, want 1", len(defs))
	}
	got := defs[0]
	want := Definition{
		Project:  "moe",
		Name:     "bump-deps",
		Trigger:  "go.mod",
		Workflow: "sdlc",
		Cadence:  720 * time.Hour,
		Cooldown: 48 * time.Hour,
		Prompt:   "bump the deps\n",
	}
	got.EditedAt = time.Time{} // git log on a non-repo temp dir; not under test
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("def=%+v\nwant=%+v", got, want)
	}
}

func TestLoadAllDefaultsWorkflowAndDayShorthand(t *testing.T) {
	root := t.TempDir()
	writeChore(t, root, "projects/moe/project.json", `{"id":"moe"}`)
	// workflow omitted -> DefaultWorkflow; cooldown uses the d shorthand.
	writeChore(t, root, "projects/moe/chores/readme/chore.json", `{"trigger":"*","cooldown":"7d"}`)

	defs, err := LoadAll(root)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(defs) != 1 {
		t.Fatalf("len(defs)=%d, want 1", len(defs))
	}
	if got := defs[0].Workflow; got != DefaultWorkflow {
		t.Errorf("Workflow=%q, want %q", got, DefaultWorkflow)
	}
	if got := defs[0].Cooldown; got != 7*24*time.Hour {
		t.Errorf("Cooldown=%v, want %v", got, 7*24*time.Hour)
	}
}

func TestLoadAllMissingChoreJSON(t *testing.T) {
	root := t.TempDir()
	writeChore(t, root, "projects/moe/project.json", `{"id":"moe"}`)
	// A chore directory with no chore.json is a load error, not silent zeros.
	if err := os.MkdirAll(filepath.Join(root, "projects/moe/chores/orphan"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAll(root); err == nil {
		t.Fatal("LoadAll: expected error for missing chore.json, got nil")
	}
}

func TestLoadAllMalformedChoreJSON(t *testing.T) {
	root := t.TempDir()
	writeChore(t, root, "projects/moe/project.json", `{"id":"moe"}`)
	writeChore(t, root, "projects/moe/chores/broken/chore.json", `{not json`)
	if _, err := LoadAll(root); err == nil {
		t.Fatal("LoadAll: expected error for malformed chore.json, got nil")
	}
}

func TestEvaluateDueFromTouchedAfterCompletion(t *testing.T) {
	now := time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC)
	def := Definition{
		Project:  "moe",
		Name:     "readme-refresh",
		Trigger:  "README.md",
		Workflow: "sdlc",
	}
	mds := []*run.Metadata{{
		Project: "moe",
		ID:      "readme-refresh-2026-05-20",
		Status:  run.StatusMerged,
	}}
	idx := &run.JournalIndex{
		LastActivity: map[string]time.Time{
			"moe/readme-refresh-2026-05-20": now.Add(-48 * time.Hour),
		},
		ChoreOpens: map[string]run.ChoreEvent{
			"moe/readme-refresh-2026-05-20": {Key: "moe/readme-refresh"},
		},
		ChoreTouched: map[string]time.Time{
			"moe/readme-refresh": now.Add(-time.Hour),
		},
	}

	state := Evaluate(def, mds, idx, now)
	if !state.Due {
		t.Fatalf("expected chore due")
	}
	if got, want := state.Reasons, []string{"changed paths"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reasons=%v want %v", got, want)
	}
}

func TestEvaluateCooldownBlocksDue(t *testing.T) {
	now := time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC)
	def := Definition{
		Project:  "moe",
		Name:     "readme-refresh",
		Trigger:  "*",
		Workflow: "sdlc",
		Cooldown: 24 * time.Hour,
	}
	mds := []*run.Metadata{{Project: "moe", ID: "readme-refresh-2026-05-28", Status: run.StatusMerged}}
	idx := &run.JournalIndex{
		LastActivity: map[string]time.Time{"moe/readme-refresh-2026-05-28": now.Add(-time.Hour)},
		ChoreOpens:   map[string]run.ChoreEvent{"moe/readme-refresh-2026-05-28": {Key: "moe/readme-refresh"}},
		ChoreTouched: map[string]time.Time{"moe/readme-refresh": now},
	}

	state := Evaluate(def, mds, idx, now)
	if state.Due {
		t.Fatalf("cooldown should block due state")
	}
	if !state.CooldownBlocking {
		t.Fatalf("expected cooldown blocking")
	}
}

func TestEvaluateSkipClearsDue(t *testing.T) {
	// A chore due from a changed-path trigger drops off once a later
	// skip folds into LastCompleted: the touch no longer postdates it.
	now := time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC)
	def := Definition{
		Project:  "moe",
		Name:     "readme-refresh",
		Trigger:  "README.md",
		Workflow: "sdlc",
	}
	idx := &run.JournalIndex{
		ChoreTouched: map[string]time.Time{"moe/readme-refresh": now.Add(-2 * time.Hour)},
		ChoreSkipped: map[string]time.Time{"moe/readme-refresh": now.Add(-time.Hour)},
	}

	state := Evaluate(def, nil, idx, now)
	if state.Due {
		t.Fatalf("skip after touch should clear due; reasons=%v", state.Reasons)
	}
	if !state.LastCompleted.Equal(now.Add(-time.Hour)) {
		t.Fatalf("LastCompleted=%v, want skip time %v", state.LastCompleted, now.Add(-time.Hour))
	}
}

func TestEvaluateSkipImposesCooldown(t *testing.T) {
	// Decision 2: a skip behaves like a completion, so the cooldown
	// window holds from the skip time even with a fresh trigger.
	now := time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC)
	def := Definition{
		Project:  "moe",
		Name:     "readme-refresh",
		Trigger:  "*",
		Workflow: "sdlc",
		Cooldown: 24 * time.Hour,
	}
	idx := &run.JournalIndex{
		ChoreTouched: map[string]time.Time{"moe/readme-refresh": now},
		ChoreSkipped: map[string]time.Time{"moe/readme-refresh": now.Add(-time.Hour)},
	}

	state := Evaluate(def, nil, idx, now)
	if state.Due {
		t.Fatalf("cooldown from skip should block due; reasons=%v", state.Reasons)
	}
	if !state.CooldownBlocking {
		t.Fatalf("expected cooldown blocking after skip")
	}
}

func TestEvaluateSkipDoesNotMaskNewerTouch(t *testing.T) {
	// A trigger landing after the skip re-surfaces the chore — the skip
	// only satisfies it up to the skip time.
	now := time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC)
	def := Definition{
		Project:  "moe",
		Name:     "readme-refresh",
		Trigger:  "README.md",
		Workflow: "sdlc",
	}
	idx := &run.JournalIndex{
		ChoreSkipped: map[string]time.Time{"moe/readme-refresh": now.Add(-2 * time.Hour)},
		ChoreTouched: map[string]time.Time{"moe/readme-refresh": now.Add(-time.Hour)},
	}

	state := Evaluate(def, nil, idx, now)
	if !state.Due {
		t.Fatalf("touch after skip should re-surface the chore")
	}
}

func TestMatchChangedPaths(t *testing.T) {
	defs := []Definition{
		{Project: "moe", Name: "docs", Trigger: "docs/*.md"},
		{Project: "moe", Name: "any", Trigger: "*"},
		{Project: "other", Name: "docs", Trigger: "*"},
	}
	got := MatchChangedPaths(defs, "moe", []string{"docs/readme.md", "internal/x.go"})
	want := []string{"moe/any", "moe/docs"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matches=%v want %v", got, want)
	}
}

func TestLoadAllReadsWhenCriterion(t *testing.T) {
	root := t.TempDir()
	writeChore(t, root, "projects/moe/project.json", `{"id":"moe"}`)
	writeChore(t, root, "projects/moe/chores/readme-update/chore.json",
		`{"when":"a landed change altered user-facing behavior","cooldown":"7d"}`)

	defs, err := LoadAll(root)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(defs) != 1 {
		t.Fatalf("len(defs)=%d, want 1", len(defs))
	}
	if got, want := defs[0].When, "a landed change altered user-facing behavior"; got != want {
		t.Errorf("When=%q, want %q", got, want)
	}
	if !defs[0].Judged() {
		t.Error("a chore with a when criterion should read as judged")
	}
	// Cooldown composes with the judged family: it is the anti-flap, not
	// a second due-ness master.
	if got := defs[0].Cooldown; got != 7*24*time.Hour {
		t.Errorf("Cooldown=%v, want %v", got, 7*24*time.Hour)
	}
}

func TestValidateDueNessFamilies(t *testing.T) {
	base := Definition{Project: "moe", Name: "x", Workflow: "sdlc"}
	cases := []struct {
		name    string
		mutate  func(*Definition)
		wantErr bool
	}{
		{"judged alone", func(d *Definition) { d.When = "the docs lie" }, false},
		{"trigger alone", func(d *Definition) { d.Trigger = "*" }, false},
		{"cadence alone", func(d *Definition) { d.Cadence = time.Hour }, false},
		{"judged with trigger", func(d *Definition) { d.When, d.Trigger = "the docs lie", "*" }, true},
		{"judged with cadence", func(d *Definition) { d.When, d.Cadence = "the docs lie", time.Hour }, true},
		{"no family at all", func(d *Definition) {}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := base
			tc.mutate(&d)
			err := validate(d)
			if tc.wantErr && err == nil {
				t.Fatalf("validate(%+v) = nil, want an error", d)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("validate(%+v) = %v, want nil", d, err)
			}
		})
	}
}

func TestValidateNegativeDurations(t *testing.T) {
	cases := []struct {
		name  string
		def   Definition
		field string
	}{
		{"cadence alone", Definition{Cadence: -time.Hour}, "cadence"},
		{"cadence with trigger", Definition{Trigger: "*", Cadence: -time.Hour}, "cadence"},
		{"cadence with when", Definition{When: "docs changed", Cadence: -time.Hour}, "cadence"},
		{"cooldown with trigger", Definition{Trigger: "*", Cooldown: -time.Hour}, "cooldown"},
		{"cooldown with cadence", Definition{Cadence: time.Hour, Cooldown: -time.Hour}, "cooldown"},
		{"cooldown with when", Definition{When: "docs changed", Cooldown: -time.Hour}, "cooldown"},
		{"tiny cadence", Definition{Trigger: "*", Cadence: -time.Nanosecond}, "cadence"},
		{"tiny cooldown", Definition{When: "docs changed", Cooldown: -time.Nanosecond}, "cooldown"},
		{"both negative", Definition{Trigger: "*", Cadence: -time.Hour, Cooldown: -time.Hour}, "cadence"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := tc.def
			d.Project, d.Name, d.Workflow = "moe", "audit", DefaultWorkflow
			want := "chore moe/audit: " + tc.field + " must be non-negative"
			if err := validate(d); err == nil || err.Error() != want {
				t.Fatalf("validate(%+v) = %v, want %q", d, err, want)
			}
		})
	}
}

// TestEvaluateJudgedChoreIsNeverDue is the noise-resistance property the
// family lives on: nothing mechanical may make a judged chore due —
// not a `*`-shaped touch (it has no trigger to match), not its own
// definition changing, not time passing. The pulse's judgment is the
// only door. Everything else Evaluate computes still has to work, since
// the nomination path reads it.
func TestEvaluateJudgedChoreIsNeverDue(t *testing.T) {
	now := time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC)
	def := Definition{
		Project:  "moe",
		Name:     "readme-update",
		When:     "a landed change altered user-facing behavior",
		Workflow: "sdlc",
		Cooldown: 7 * 24 * time.Hour,
		EditedAt: now.Add(-time.Hour),
	}
	idx := &run.JournalIndex{
		ChoreTouched: map[string]time.Time{"moe/readme-update": now.Add(-time.Hour)},
	}

	state := Evaluate(def, nil, idx, now)
	if state.Due {
		t.Fatalf("judged chore went due mechanically: reasons=%v", state.Reasons)
	}
	if len(state.Reasons) != 0 {
		t.Errorf("reasons=%v, want none", state.Reasons)
	}

	// …but the guards the nomination keeps still compute.
	idx.ChoreSkipped = map[string]time.Time{"moe/readme-update": now.Add(-24 * time.Hour)}
	cooling := Evaluate(def, nil, idx, now)
	if !cooling.CooldownBlocking {
		t.Error("a judged chore inside its cooldown must still read as cooling down")
	}
	if cooling.LastCompleted.IsZero() {
		t.Error("LastCompleted must still fold in a skip for a judged chore")
	}
}

// TestMatchChangedPathsIgnoresJudged: the merge-time path matcher walks
// every definition, and a judged chore has no glob to match — it must
// not fall through to some default.
func TestMatchChangedPathsIgnoresJudged(t *testing.T) {
	defs := []Definition{
		{Project: "moe", Name: "judged", When: "the docs lie"},
		{Project: "moe", Name: "any", Trigger: "*"},
	}
	got := MatchChangedPaths(defs, "moe", []string{"README.md"})
	want := []string{"moe/any"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matches=%v want %v", got, want)
	}
}
