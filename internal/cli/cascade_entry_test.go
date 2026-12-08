package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// seedCascadeEntryRun stands up an isolated bureaucracy holding one
// sdlc run at status, and returns the root plus the *stale* in-memory
// metadata a chain prompt would still be carrying: in_progress, loaded
// before whatever terminated the run on disk. That gap is the whole
// subject of these tests.
func seedCascadeEntryRun(t *testing.T, status string) (string, *run.Metadata) {
	t.Helper()
	root := isolateCascadeMoeHome(t)
	if err := run.Save(root, &run.Metadata{
		ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: status,
	}); err != nil {
		t.Fatal(err)
	}
	return root, &run.Metadata{
		ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress,
	}
}

// TestDispatchCascadeRefusesTerminalRun: a bang answer typed at a
// chain prompt that has been sitting open while the run was scuttled,
// merged, or promoted from somewhere else must not drive a single
// stage. The prompt's md still says in_progress; dispatchCascade
// re-reads run.json and refuses.
func TestDispatchCascadeRefusesTerminalRun(t *testing.T) {
	for _, status := range []string{run.StatusMerged, run.StatusClosed, run.StatusPromoted} {
		t.Run(status, func(t *testing.T) {
			root, stale := seedCascadeEntryRun(t, status)
			stages := stubOpenSdlcStage(t, nil)
			pushes := stubPushFromCascade(t, 0, nil)

			var stdout, stderr bytes.Buffer
			code := dispatchCascade("!!!", "code", root, stale, &stdout, &stderr)

			if code != 1 {
				t.Fatalf("exit=%d, want 1; stderr=%q", code, stderr.String())
			}
			if want := "cascade: tele/fix-it is " + status + "; nothing to cascade"; !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
			}
			if len(*stages) != 0 {
				t.Errorf("dispatched %+v against a %s run, want none", *stages, status)
			}
			if len(*pushes) != 0 {
				t.Errorf("shipped %+v a %s run, want no push", *pushes, status)
			}
		})
	}
}

// seedPushedCascadeRun is seedCascadeEntryRun for a pushed run in a
// project that ships by merge, with its MoE-PR recorded when withPR. The
// merge setting is the point: the walk must still take the PR route.
func seedPushedCascadeRun(t *testing.T, withPR bool) (string, *run.Metadata) {
	t.Helper()
	root, stale := seedCascadeEntryRun(t, run.StatusPushed)
	dir := filepath.Join(root, "projects", "tele")
	body := `{"id":"tele","remote":"https://github.com/owner/repo.git","default_branch":"main","ship":"merge"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "project.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed pushed run")
	if withPR {
		gittest.Run(t, root, "commit", "--allow-empty", "-m", "push: tele/fix-it\n\n"+
			trailers.Block{Run: "fix-it", Project: "tele", Workflow: "sdlc", PR: repairURL}.String())
	}
	return root, stale
}

// TestDispatchCascadeOnPushedRunShipsToItsPR: a bang at a pushed run's
// chain prompt walks like any other, and its ship is pinned to the run's
// recorded PR at the head GitHub reports — --pr even though the project
// ships by merge. Without a recorded PR, or on a run not yet pushed, the
// ship carries no pin (the negative controls).
func TestDispatchCascadeOnPushedRunShipsToItsPR(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   string
		withPR   bool
		wantArgs []string
		wantPR   string
	}{
		{"pushed with PR", run.StatusPushed, true, []string{"--pr", "tele/fix-it"}, repairURL},
		{"pushed without PR", run.StatusPushed, false, []string{"tele/fix-it"}, ""},
		{"in progress", run.StatusInProgress, false, []string{"tele/fix-it"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var root string
			var stale *run.Metadata
			if tc.status == run.StatusPushed {
				root, stale = seedPushedCascadeRun(t, tc.withPR)
			} else {
				root, stale = seedCascadeEntryRun(t, tc.status)
			}
			pr := ownedPRChecks{Run: "tele/fix-it", PR: repairURL, State: "OPEN", Head: "pr-head"}
			stubPRChecks(t, &pr)
			stages := stubOpenSdlcStage(t, nil)
			pushes := stubPushFromCascade(t, 0, nil)

			var stdout, stderr bytes.Buffer
			if code := dispatchCascade("!!", "review", root, stale, &stdout, &stderr); code != 0 {
				t.Fatalf("exit=%d, want 0; stderr=%q", code, stderr.String())
			}
			if len(*stages) != 1 || (*stages)[0].stage != "review" {
				t.Fatalf("dispatched %+v, want review only", *stages)
			}
			if len(*pushes) != 1 {
				t.Fatalf("pushes = %+v, want one", *pushes)
			}
			got := (*pushes)[0]
			if !slices.Equal(got.args, tc.wantArgs) || got.options.RepairPR != tc.wantPR {
				t.Fatalf("push args=%v RepairPR=%q, want %v %q", got.args, got.options.RepairPR, tc.wantArgs, tc.wantPR)
			}
			if wantHead := map[bool]string{true: "pr-head"}[tc.wantPR != ""]; got.options.RepairHead != wantHead {
				t.Fatalf("RepairHead=%q, want %q", got.options.RepairHead, wantHead)
			}
		})
	}
}

// TestDispatchCascadeOnPushedRunRefusesClosedPR: a pushed run whose PR is
// closed, merged or unreadable walks its stages but refuses the ship —
// the pin never lets push open a replacement.
func TestDispatchCascadeOnPushedRunRefusesClosedPR(t *testing.T) {
	for _, tc := range []struct{ state, err string }{{"CLOSED", ""}, {"MERGED", ""}, {"OPEN", "offline"}} {
		t.Run(tc.state+tc.err, func(t *testing.T) {
			root, stale := seedPushedCascadeRun(t, true)
			pr := ownedPRChecks{Run: "tele/fix-it", PR: repairURL, State: tc.state, Head: "pr-head", Error: tc.err}
			stubPRChecks(t, &pr)
			stubOpenSdlcStage(t, nil)
			pushes := stubPushFromCascade(t, 0, nil)

			var stdout, stderr bytes.Buffer
			if code := dispatchCascade("!!", "review", root, stale, &stdout, &stderr); code != 1 {
				t.Fatalf("exit=%d, want 1; stderr=%q", code, stderr.String())
			}
			if want := "push: PR " + repairURL + " is unavailable or not open; refusing ship"; !strings.Contains(stderr.String(), want) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), want)
			}
			if len(*pushes) != 0 {
				t.Fatalf("pushed %+v past a %s PR", *pushes, tc.state)
			}
		})
	}
}

// TestDispatchCascadeRefusesVanishedRun: the run directory going away
// between prompt and answer is the same stale-load class, and the same
// answer — refuse loudly rather than cascade against metadata that no
// longer describes anything on disk.
func TestDispatchCascadeRefusesVanishedRun(t *testing.T) {
	root, stale := seedCascadeEntryRun(t, run.StatusInProgress)
	if err := os.RemoveAll(filepath.Join(root, run.Dir("tele", "fix-it"))); err != nil {
		t.Fatal(err)
	}
	stages := stubOpenSdlcStage(t, nil)

	var stdout, stderr bytes.Buffer
	code := dispatchCascade("!!", "code", root, stale, &stdout, &stderr)

	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%q", code, stderr.String())
	}
	if got := stderr.String(); !strings.HasPrefix(got, "cascade: ") || !strings.Contains(got, "tele/fix-it") {
		t.Errorf("stderr = %q, want a cascade-prefixed refusal naming the run", got)
	}
	if len(*stages) != 0 {
		t.Errorf("dispatched %+v against a vanished run, want none", *stages)
	}
}

// The live-run half of the guard — that an in_progress run still
// cascades, on freshly loaded metadata — is pinned by the existing
// dispatchCascade tests (TestDispatchCascadeBlockedReviewParksToPrompt
// and the cascade-flag suite), which now seed run.json for the load
// this guard added.

// TestDispatchCascadeTailAfterRedeferSaysNothingMore: `!!` whose push
// defers to headless recovery twice stops without shipping, and
// dispatchCascade re-enters the chain anchored at "push" — sdlc's
// terminal stage. That tail used to hit a terminal-stage branch that
// announced "push sealed — run `moe sdlc close …`" (a `[Y/n/x]` close
// prompt with Y default at a real terminal), which is a lie: nothing
// shipped, and a reflex Enter would have closed an unshipped run. The
// cascade summary is now the last word.
func TestDispatchCascadeTailAfterRedeferSaysNothingMore(t *testing.T) {
	root, md := seedCascadeEntryRun(t, run.StatusInProgress)
	stubOpenSdlcStage(t, nil)
	deferred := &pushDeferredError{Recovery: "rebase-conflict", Project: "tele", Run: "fix-it"}
	stubPushFromCascadeSeq(t, []pushOutcome{
		{exit: 0, deferred: deferred},
		{exit: 0, deferred: deferred},
	})

	var stdout, stderr bytes.Buffer
	code := dispatchCascade("!!", "build", root, md, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit=%d, want 0 (both recoveries exited cleanly); stderr=%q", code, stderr.String())
	}
	got := stdout.String()
	wantSummary := "cascade tele/fix-it: build ok · review ok · push deferred to recovery (rebase conflict) · push deferred to recovery (rebase conflict) — stopped\n"
	if !strings.HasSuffix(got, wantSummary) {
		t.Fatalf("stdout = %q, want it to end with the cascade summary %q", got, wantSummary)
	}
	if strings.Contains(got, "sealed") || strings.Contains(got, "close") {
		t.Fatalf("stdout = %q, want no close nudge or prompt after a cascade that never shipped", got)
	}
}
