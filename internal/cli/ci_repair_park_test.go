package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sync"
	"github.com/modulecollective/moe/internal/trailers"
)

func TestRepairLandedGateSurvivesFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed string
		park   string
	}{
		{"build-agent", "claude exited: exit status 3", "build gate is blocked"},
		{"build-cleanup", "session cleanup: additional tracked/staged edits", "build gate is blocked"},
		{"build-harvest", "harvest:", "build gate is blocked"},
		{"review-harvest", "harvest:", "review escalated: A runner owner must confirm."},
		{"review-boundary", "sandbox has uncommitted tracked-file changes", "review gate is blocked"},
		{"build-hygiene", "findings survived the fix turn", "build gate is blocked"},
		{"build-hygiene-restamp", "findings survived the fix turn", ""},
		{"hook", "push deferred to recovery (hook-failure)", "build gate is blocked"},
		{"hook-harvest", "harvest:", "build gate is blocked"},
		{"hook-ready", "push deferred to recovery (hook-failure)", ""},
		{"rebase", "push deferred to recovery (rebase-conflict)", "build nominated close"},
		{"ready-harvest", "harvest:", ""},
		{"stale-build", "are unchanged since dispatch", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepairStageFixture(t)
			const key = "moe/fix-ci"
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("MOE_FORCE_AGENT", "claude")
			suppressNextStagePrompt(t)
			t.Setenv("MOE_TEST_REPAIR_CASE", tc.name)
			t.Setenv("MOE_TEST_REPAIR_CLONE", f.clone)
			t.Setenv("MOE_TEST_REPAIR_BUILD_STARTED", filepath.Join(t.TempDir(), "build-started"))
			f.gh.verdicts = []string{"FAILURE"}

			origin := gittest.Output(t, f.clone, "remote", "get-url", "origin")
			switch {
			case strings.HasPrefix(tc.name, "hook"):
				rel := "projects/moe/hooks/pre-push.d/10-fail"
				path := filepath.Join(f.root, rel)
				writeFile(t, path, "#!/bin/sh\necho 'repair hook intentionally failed' >&2\nexit 1\n")
				if err := os.Chmod(path, 0o755); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, f.root, "add", rel)
				gittest.Run(t, f.root, "commit", "-m", "install failing hook")
			case tc.name == "rebase":
				donor := t.TempDir()
				gittest.Run(t, "", "clone", "-b", "main", origin, donor)
				gittest.WriteAndCommit(t, donor, "fix.txt", "default\n", "conflicting default change")
				gittest.Run(t, donor, "push", "origin", "main")
			case tc.name == "stale-build":
				md := mustLoad(t, f.root, "moe", "fix-ci")
				for _, name := range []string{"code.md", "test.md"} {
					writeBuildCanvas(t, f.root, md, name, strings.Replace(stampedBuildCanvas, `"ready"`, `"blocked"`, 1))
				}
				gittest.Commit(t, f.root, "seed an old blocked build")
			}

			var undoCleanupFault func()
			if tc.name == "build-cleanup" {
				// Introduce residue after Git fast-forwards main, so teardown
				// fails with a valid landed receipt and the same authored gate.
				priorHook := git.Hook
				t.Cleanup(func() { git.Hook = priorHook })
				git.Hook = func(dir string, args []string, _ time.Duration, err error) {
					if dir != f.root || err != nil || strings.Join(args, " ") != "merge --ff-only session/moe/fix-ci/build" {
						return
					}
					marker := os.Getenv("MOE_TEST_REPAIR_BUILD_STARTED")
					path, err := os.ReadFile(marker)
					if err != nil {
						t.Error(err)
						return
					}
					canvas := string(path)
					body, err := os.ReadFile(canvas)
					if err != nil {
						t.Error(err)
						return
					}
					writeFile(t, canvas, "# Teardown residue\n")
					undoCleanupFault = func() { writeFile(t, canvas, string(body)) }
				}
			}
			fakeClaudeOnPath(t, repairFailureAgentScript())
			now := time.Now().UTC().Truncate(time.Second)
			setRepairClock(t, &now)
			stampRepairCommit(t, now)
			var output bytes.Buffer
			code := Run([]string{"docket", "ride"}, &output, &output)
			if code != 1 || !strings.Contains(output.String(), tc.failed) {
				t.Fatalf("want exit 1 containing %q, got %d:\n%s", tc.failed, code, &output)
			}
			if strings.HasPrefix(tc.name, "hook") && !strings.Contains(output.String(), "repair hook intentionally failed") {
				t.Fatalf("pre-push hook did not fail:\n%s", &output)
			}
			claims := mustBoardScan(t, f.root).idx.CIRepairAttempts[key]
			if len(claims) != 1 || claims[0].Park != tc.park {
				t.Fatalf("want one claim with park %q, got %+v:\n%s", tc.park, claims, &output)
			}
			if head := gittest.Output(t, origin, "rev-parse", "refs/heads/"+branchPrefix+"fix-ci"); head != f.head {
				t.Fatalf("failed repair moved the PR branch from %s to %s", f.head, head)
			}
			t.Logf("ride exit %d, failure %q, claim park %q, PR head unchanged", code, tc.failed, claims[0].Park)

			if tc.name == "stale-build" {
				return // The refused turn can leave separate session recovery debt.
			}
			if tc.name == "build-cleanup" {
				if undoCleanupFault == nil {
					t.Fatal("did not reach teardown fault after landing")
				}
				undoCleanupFault()
				evidence, err := readSessionEvidence(t.Context(), f.root, sessionListRequest{key})
				if err != nil || len(evidence) != 1 || evidence[0].Revision == "" {
					t.Fatalf("read landed close evidence: %+v, %v", evidence, err)
				}
				output.Reset()
				if code := Run([]string{"session", "resolve", "session/" + key + "/build", "--revision", evidence[0].Revision}, &output, &output); code != 0 {
					t.Fatalf("resolve landed close: exit %d\n%s", code, &output)
				}
				t.Log(strings.TrimSpace(output.String()))
			}
			now = now.Add(6 * time.Minute)
			output.Reset()
			if code := Run([]string{"docket", "list"}, &output, &output); code != 0 {
				t.Fatalf("docket list: exit %d\n%s", code, &output)
			}
			if tc.park == "" {
				if !strings.Contains(output.String(), "next: "+key) {
					t.Fatalf("no new park should hold the next claim:\n%s", &output)
				}
				t.Log(strings.TrimSpace(output.String()))
				return
			}
			if !strings.Contains(output.String(), tc.park+"; add a fresh operator note to retry") {
				t.Fatalf("docket lost the parked gate after backoff:\n%s", &output)
			}
			t.Log(strings.TrimSpace(output.String()))
			output.Reset()
			if code := Run([]string{"docket", "ride"}, &output, &output); code != 0 || !strings.Contains(output.String(), tc.park) {
				t.Fatalf("held rewalk: exit %d\n%s", code, &output)
			}
			if got := mustBoardScan(t, f.root).idx.CIRepairAttempts[key]; len(got) != 1 {
				t.Fatalf("rewalk spent another claim: %+v", got)
			}
		})
	}
}

func repairFailureAgentScript() string {
	return `#!/bin/sh
set -eu
next=0
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
mode=$MOE_TEST_REPAIR_CASE
clone=$MOE_TEST_REPAIR_CLONE
bad_followup() {
  printf '%s\n' '- [ ] This is not a valid followup' > "$1/followups.md"
}
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$canvas" ]; then
  verdict='{"status":"ready"}'
  case "$mode" in
    review-harvest)
      verdict='{"status":"blocked","escalate":true,"reason":"A runner owner must confirm."}'
      bad_followup "${canvas%/documents/review/content.md}" ;;
    review-boundary)
      verdict='{"status":"blocked"}'
      printf 'review left dirt\n' >> "$clone/fix.txt" ;;
  esac
  printf '# Review\n\n## Gate\n\n%sjson\n%s\n%s\n\n## Findings\n\nFresh review.\n' '` + "\x60\x60\x60" + `' "$verdict" '` + "\x60\x60\x60" + `' > "$canvas"
  exit 0
fi
if [ "$mode" = stale-build ]; then
  exit 3
fi
` + fakeBuildCanvasesSnippet("fresh build") + `
run_dir=${build_canvas%/documents/build/content/*}
verdict=ready
turn=initial
if [ -f "$MOE_TEST_REPAIR_BUILD_STARTED" ]; then
  turn=recovery
fi
printf '%s' "$build_canvas" > "$MOE_TEST_REPAIR_BUILD_STARTED"
case "$mode/$turn" in
  build-harvest/initial|hook-harvest/recovery)
    verdict=blocked
    bad_followup "$run_dir" ;;
  ready-harvest/initial)
    bad_followup "$run_dir" ;;
  hook/recovery|build-agent/initial|build-cleanup/initial)
    verdict=blocked ;;
  rebase/recovery)
    verdict=close ;;
  build-hygiene*/initial)
    verdict=blocked
    mkdir -p "$run_dir/../../knowledge"
    printf '# Knowledge\n\n- [Missing](topics/missing.md)\n' > "$run_dir/../../knowledge/index.md" ;;
  build-hygiene/recovery)
    verdict=blocked ;;
  *)
    if [ "$turn" = initial ]; then
      printf 'repair\n' > "$clone/fix.txt"
      git -C "$clone" add fix.txt
      git -C "$clone" commit -m 'repair CI'
    fi ;;
esac
for bf in $build_files; do
  sed "s/\"ready\"/\"$verdict\"/" "$bf" > "$bf.tmp"
  mv "$bf.tmp" "$bf"
  printf '\nBuild turn was %s.\n' "$turn" >> "$bf"
done
if [ "$mode" = build-agent ]; then
  exit 3
fi
`
}

func TestRepairParkSurvivesJournalRebase(t *testing.T) {
	for _, route := range []string{"stage auto-pull", "moe sync"} {
		t.Run(route, func(t *testing.T) {
			f := newRepairStageFixture(t)
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			const key = "moe/fix-ci"
			const reason = "review escalated: A runner owner must confirm."
			f.gh.verdicts = []string{"FAILURE"}
			now := time.Now().UTC().Truncate(time.Second)
			setRepairClock(t, &now)
			stampRepairCommit(t, now)

			journalOrigin := filepath.Join(t.TempDir(), "journal.git")
			gittest.Run(t, "", "clone", "--bare", f.root, journalOrigin)
			gittest.Run(t, f.root, "remote", "add", "origin", journalOrigin)
			gittest.Run(t, f.root, "fetch", "origin")
			gittest.Run(t, f.root, "branch", "--set-upstream-to=origin/main")
			upstream := t.TempDir()
			gittest.Run(t, "", "clone", "-b", "main", journalOrigin, upstream)

			p := gatherPRChecks(key, repairURL)
			md := mustLoad(t, f.root, "moe", "fix-ci")
			claimedAt := now
			claim, err := claimCIRepair(f.root, p)
			if err != nil {
				t.Fatal(err)
			}
			original := gittest.HeadSHA(t, f.root)
			park := func() {
				t.Helper()
				if err := settleCIRepair(f.root, md, claim, reason); err != nil {
					t.Fatal(err)
				}
			}
			if route == "stage auto-pull" {
				park()
			}
			gittest.WriteAndCommit(t, upstream, "unrelated.txt", "upstream\n", "concurrent journal entry")
			gittest.Run(t, upstream, "push", "origin", "main")
			var output bytes.Buffer
			if route == "stage auto-pull" {
				if err := sync.AutoPull(f.root, true, &output, &output); err != nil {
					t.Fatal(err)
				}
			} else {
				if code := Run([]string{"sync"}, &output, &output); code != 0 {
					t.Fatalf("moe sync: exit %d\n%s", code, &output)
				}
				// This path also covers a rebase between claiming and parking.
				park()
			}
			t.Log(strings.TrimSpace(output.String()))

			claims := mustBoardScan(t, f.root).idx.CIRepairAttempts[key]
			if len(claims) != 1 || original == claims[0].Revision || claims[0].Park != reason || !claims[0].ClaimedAt.Equal(claimedAt) {
				t.Fatalf("rebased claim (original revision %s): %+v", original, claims)
			}
			t.Logf("claim revision changed from %.12s to %.12s, park %q retained", original, claims[0].Revision, claims[0].Park)
			now = claimedAt.Add(6 * time.Minute)
			assertList := func(want string) {
				t.Helper()
				output.Reset()
				if code := Run([]string{"docket", "list"}, &output, &output); code != 0 || !strings.Contains(output.String(), want) {
					t.Fatalf("docket list: exit %d, want %q\n%s", code, want, &output)
				}
				t.Log(strings.TrimSpace(output.String()))
			}
			assertList(reason + "; add a fresh operator note to retry")

			noteForRepair(t, f.root, "Try once with new evidence")
			stampRepairCommit(t, now)
			next, err := claimCIRepair(f.root, p)
			if err != nil {
				t.Fatal(err)
			}
			if next.id == claim.id {
				t.Fatal("two claims reused the same identity")
			}
			settleRepairClaim(t, f.root, next, "")
			park() // A receipt for an older claim cannot hold the current attempt.
			claims = mustBoardScan(t, f.root).idx.CIRepairAttempts[key]
			if len(claims) != 2 || claims[0].Park != "" || !claims[0].Settled || claims[1].Park != reason {
				t.Fatalf("old park attached to the wrong claim: %+v", claims)
			}
			now = now.Add(time.Hour)
			assertList("next: " + key)
		})
	}
}

// ID-less bounded claims from the previous writer still match SHA-based
// parks when the exact original commit is reachable.
func TestRepairProjectsLegacyPark(t *testing.T) {
	root, p := pushedRepairFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	setRepairClock(t, &now)
	rev := seedRepairClaim(t, root, p.Run, run.CIRepairAttempt{PR: p.PR, Head: p.Head, Bounded: true}, now)
	const reason = "legacy review stopped"
	block := trailers.Block{Project: "moe", Run: "fix-ci", Workflow: sdlcWorkflow,
		CIRepairPark: fmt.Sprintf(`{"claim":%q,"reason":%q}`, rev, reason)}
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "park with original receipt format\n\n"+block.String())
	now = now.Add(time.Hour)
	if d := ciRepairEligibility(mustBoardScan(t, root), p, ""); !strings.Contains(d.hold, reason) {
		t.Fatalf("legacy exact-revision park lost: %+v", d)
	}
}

// A journal rebase rewrites the claim's committer time. The retry deadline
// stays at the claim's own time through both pull routes.
func TestRepairDeadlineSurvivesJournalRebase(t *testing.T) {
	for _, route := range []string{"stage auto-pull", "moe sync"} {
		t.Run(route, func(t *testing.T) {
			f := newRepairStageFixture(t)
			const key = "moe/fix-ci"
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("MOE_FORCE_AGENT", "claude")
			suppressNextStagePrompt(t)
			f.gh.verdicts = []string{"FAILURE"}
			fakeClaudeOnPath(t, "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$next\" = 1 ]; then prompt=$a; next=0; fi\n  case \"$a\" in --append-system-prompt) next=1 ;; esac\ndone\n"+
				fakeBuildCanvasesSnippet("ready no-change build"))

			journalOrigin := filepath.Join(t.TempDir(), "journal.git")
			gittest.Run(t, "", "clone", "--bare", f.root, journalOrigin)
			gittest.Run(t, f.root, "remote", "add", "origin", journalOrigin)
			gittest.Run(t, f.root, "fetch", "origin")
			gittest.Run(t, f.root, "branch", "--set-upstream-to=origin/main")
			upstream := t.TempDir()
			gittest.Run(t, "", "clone", "-b", "main", journalOrigin, upstream)

			claimed := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
			now := claimed
			setRepairClock(t, &now)
			stampRepairCommit(t, now)
			var output bytes.Buffer
			if code := Run([]string{"docket", "ride"}, &output, &output); code != 0 || !strings.Contains(output.String(), "nothing to ship") {
				t.Fatalf("ready no-change ride: exit %d\n%s", code, &output)
			}
			claims := mustBoardScan(t, f.root).idx.CIRepairAttempts[key]
			if len(claims) != 1 || !claims[0].Settled || claims[0].Park != "" || !claims[0].ClaimedAt.Equal(claimed) {
				t.Fatalf("ready no-change claim: %+v", claims)
			}
			original := claims[0].Revision

			gittest.WriteAndCommit(t, upstream, "unrelated.txt", "upstream\n", "concurrent journal entry")
			gittest.Run(t, upstream, "push", "origin", "main")
			now = claimed.Add(4 * time.Minute)
			stampRepairCommit(t, now) // The rebase rewrites committer times to 12:04.
			output.Reset()
			if route == "stage auto-pull" {
				if err := sync.AutoPull(f.root, true, &output, &output); err != nil {
					t.Fatal(err)
				}
			} else if code := Run([]string{"sync"}, &output, &output); code != 0 {
				t.Fatalf("moe sync: exit %d\n%s", code, &output)
			}
			t.Log(strings.TrimSpace(output.String()))

			claims = mustBoardScan(t, f.root).idx.CIRepairAttempts[key]
			if len(claims) != 1 || claims[0].Revision == original || !claims[0].Settled {
				t.Fatalf("rebased claim (original revision %s): %+v", original, claims)
			}
			committed := gittest.Output(t, f.root, "log", "-1", "--format=%cI", claims[0].Revision)
			if when, err := time.Parse(time.RFC3339, committed); err != nil || !when.Equal(now) {
				t.Fatalf("rebase left committer time %q, want %s", committed, now)
			}
			if !claims[0].ClaimedAt.Equal(claimed) {
				t.Fatalf("claim time moved with the rebase: %s, want %s", claims[0].ClaimedAt, claimed)
			}
			t.Logf("claim %.12s → %.12s committed at %s, claimed at %s", original, claims[0].Revision, committed, claims[0].ClaimedAt.Format(time.RFC3339))

			due := claimed.Add(5 * time.Minute)
			now = due.Add(-time.Second)
			list := func(want string) {
				t.Helper()
				output.Reset()
				if code := Run([]string{"docket", "list"}, &output, &output); code != 0 || !strings.Contains(output.String(), want) {
					t.Fatalf("docket list at %s: exit %d, want %q\n%s", now.Format(time.RFC3339), code, want, &output)
				}
				t.Logf("%s: %s", now.Format("15:04:05"), strings.TrimSpace(output.String()))
			}
			list("CI repair retry due at " + due.Local().Format("2006-01-02 15:04:05 MST"))
			now = due
			list("next: " + key + " (CI repair)")
		})
	}
}
