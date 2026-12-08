package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/session"
)

// A worker killed after its stage lands, before the repair driver settles
// the claim, must leave the repair held for a fresh process.
func TestRepairWorkerDeathHoldsClaim(t *testing.T) {
	for _, tc := range []struct {
		name, buildGate, reviewGate, recoveryGate string
		commit, hook, quota                       bool
		// The worker dies right after the nth Git call containing killAt,
		// or, with quota, during review's post-claim quota admission.
		killAt  string
		nth     int
		landed  string
		pending bool
	}{
		{name: "build-blocked", buildGate: "blocked", killAt: "branch -D session/moe/fix-ci/build", nth: 1, landed: "Update build for moe/fix-ci"},
		{name: "build-close", buildGate: "close", killAt: "branch -D session/moe/fix-ci/build", nth: 1, landed: "Update build for moe/fix-ci"},
		{name: "build-ready-no-change", buildGate: "ready", killAt: "branch -D session/moe/fix-ci/build", nth: 1, landed: "Update build for moe/fix-ci"},
		{name: "review-blocked", buildGate: "ready", commit: true, reviewGate: `{"status":"blocked"}`, killAt: "branch -D session/moe/fix-ci/review", nth: 1, landed: "Update review for moe/fix-ci"},
		{name: "review-escalated", buildGate: "ready", commit: true, reviewGate: `{"status":"blocked","escalate":true,"reason":"A runner owner must confirm."}`, killAt: "branch -D session/moe/fix-ci/review", nth: 1, landed: "Update review for moe/fix-ci"},
		{name: "review-quota", buildGate: "ready", commit: true, quota: true, landed: "Update build for moe/fix-ci"},
		{name: "push-hook-recovery", buildGate: "ready", commit: true, reviewGate: `{"status":"ready"}`, hook: true, recoveryGate: "blocked", killAt: "branch -D session/moe/fix-ci/build", nth: 2, landed: "Update build for moe/fix-ci"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepairStageFixture(t)
			const key = "moe/fix-ci"
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("MOE_FORCE_AGENT", "claude")
			f.gh.verdicts = []string{"FAILURE"}
			if tc.hook {
				rel := "projects/moe/hooks/pre-push.d/10-fail"
				gittest.WriteFile(t, filepath.Join(f.root, rel), "#!/bin/sh\necho 'repair hook intentionally failed' >&2\nexit 1\n")
				if err := os.Chmod(filepath.Join(f.root, rel), 0o755); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, f.root, "add", rel)
				gittest.Run(t, f.root, "commit", "-m", "install failing hook")
			}
			t.Setenv("MOE_TEST_REPAIR_CLONE", f.clone)
			t.Setenv("MOE_TEST_BUILD_GATE", tc.buildGate)
			t.Setenv("MOE_TEST_RECOVERY_GATE", tc.recoveryGate)
			t.Setenv("MOE_TEST_REVIEW_GATE", tc.reviewGate)
			t.Setenv("MOE_TEST_BUILD_COMMIT", strconv.FormatBool(tc.commit))
			t.Setenv("MOE_TEST_BUILD_STARTED", filepath.Join(t.TempDir(), "build-started"))
			agenttest.FakeOnPath(t, "claude", workerDeathAgentScript())

			claimed := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
			now := claimed
			setRepairClock(t, &now)
			stampRepairCommit(t, now)
			origin := gittest.Output(t, f.clone, "remote", "get-url", "origin")
			var out bytes.Buffer
			cmd := exec.Command(os.Args[0], "-test.run=^TestRepairWorkerDeathChild$", "-test.v")
			cmd.Env = append(os.Environ(),
				"MOE_TEST_DEATH_ROOT="+f.root,
				"MOE_TEST_DEATH_HEAD="+f.head,
				"MOE_TEST_DEATH_ORIGIN="+origin,
				"MOE_TEST_DEATH_AT="+tc.killAt,
				"MOE_TEST_DEATH_NTH="+strconv.Itoa(tc.nth),
				"MOE_TEST_DEATH_QUOTA="+strconv.FormatBool(tc.quota),
				"MOE_TEST_REPAIR_NOW="+now.Format(time.RFC3339))
			cmd.Stdout, cmd.Stderr = &out, &out
			err := cmd.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("worker was not killed at %q: %v\n%s", tc.killAt, err, &out)
			}
			if tc.quota {
				t.Log("worker killed during review quota admission")
			} else {
				t.Logf("worker killed after %q (occurrence %d)", tc.killAt, tc.nth)
			}

			// The stage's verdict landed on main after the claim.
			subjects := gittest.Output(t, f.root, "log", "--format=%s")
			claimAt := strings.Index(subjects, "Claim CI repair for "+key)
			if landed := strings.Index(subjects, tc.landed); claimAt < 0 || landed < 0 || landed > claimAt {
				t.Fatalf("want %q landed after the claim:\n%s", tc.landed, subjects)
			}
			if strings.Contains(subjects, "Park CI repair for "+key) || strings.Contains(subjects, "Settle CI repair for "+key) {
				t.Fatalf("killed worker settled its claim:\n%s", subjects)
			}
			claims := mustBoardScan(t, f.root).idx.CIRepairAttempts[key]
			if len(claims) != 1 || claims[0].Settled {
				t.Fatalf("want one unsettled claim, got %+v", claims)
			}

			now = claimed.Add(time.Hour)
			stampRepairCommit(t, now)
			if tc.quota {
				// Death during admission leaves the review reservation, which
				// holds first. The operator collects it once its owner is
				// provably dead; the claim must still hold afterwards.
				out.Reset()
				if code := Run([]string{"docket", "list"}, &out, &out); code != 0 || !strings.Contains(out.String(), "open session at review") {
					t.Fatalf("docket list with the dead reservation: exit %d\n%s", code, &out)
				}
				t.Log(strings.TrimSpace(out.String()))
				ageSessionClaim(t, session.ClaimPath(f.root, "moe", "fix-ci", "review"))
				evidence, err := readSessionEvidence(t.Context(), f.root, sessionListRequest{key})
				if err != nil || len(evidence) != 1 || evidence[0].Ownership != "stopped" {
					t.Fatalf("dead reservation evidence: %+v, %v", evidence, err)
				}
				out.Reset()
				if code := Run([]string{"session", "abandon", evidence[0].Branch, "--revision", evidence[0].Revision}, &out, &out); code != 0 {
					t.Fatalf("session abandon: exit %d\n%s", code, &out)
				}
				t.Log(strings.TrimSpace(out.String()))
			}
			const hold = ciRepairUnsettled + "; give it fresh input to retry"
			out.Reset()
			if code := Run([]string{"docket", "list"}, &out, &out); code != 0 || !strings.Contains(out.String(), hold) {
				t.Fatalf("docket list after the deadline: exit %d, want %q\n%s", code, hold, &out)
			}
			t.Log(strings.TrimSpace(out.String()))
			out.Reset()
			if code := Run([]string{"docket", "ride"}, &out, &out); code != 0 || !strings.Contains(out.String(), hold) {
				t.Fatalf("held rewalk: exit %d\n%s", code, &out)
			}
			if got := mustBoardScan(t, f.root).idx.CIRepairAttempts[key]; len(got) != 1 {
				t.Fatalf("rewalk spent another claim: %+v", got)
			}

			// A fresh operator note is the recovery path.
			noteForRepair(t, f.root, "Retry after the interrupted repair")
			out.Reset()
			if code := Run([]string{"docket", "list"}, &out, &out); code != 0 || !strings.Contains(out.String(), "next: "+key+" (CI repair)") {
				t.Fatalf("fresh note did not license a claim: exit %d\n%s", code, &out)
			}
		})
	}
}

func ageSessionClaim(t *testing.T, path string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c session.Claim
	if err := json.Unmarshal(body, &c); err != nil {
		t.Fatal(err)
	}
	c.HeartbeatAt = time.Now().Add(-2 * session.StaleAfter).UTC()
	if body, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRepairWorkerDeathChild(t *testing.T) {
	root := os.Getenv("MOE_TEST_DEATH_ROOT")
	if root == "" {
		return
	}
	now, err := time.Parse(time.RFC3339, os.Getenv("MOE_TEST_REPAIR_NOW"))
	if err != nil {
		t.Fatal(err)
	}
	setRepairClock(t, &now)
	t.Chdir(root)
	suppressNextStagePrompt(t)
	// TestMain gave this process its own Git config.
	addInsteadOfRewrite(t, "https://github.com/owner/repo.git", os.Getenv("MOE_TEST_DEATH_ORIGIN"))
	gh := &fakeGitHub{state: "OPEN", head: os.Getenv("MOE_TEST_DEATH_HEAD"), mergeable: "MERGEABLE", verdicts: []string{"FAILURE"}}
	gh.install(t)
	if os.Getenv("MOE_TEST_DEATH_QUOTA") == "true" {
		prev := readStageQuota
		t.Cleanup(func() { readStageQuota = prev })
		calls := 0
		readStageQuota = func(ctx context.Context, name, model string, env []string) (agent.Quota, error) {
			if calls++; calls == 2 {
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				select {}
			}
			return prev(ctx, name, model, env)
		}
	}
	killAt := os.Getenv("MOE_TEST_DEATH_AT")
	nth, _ := strconv.Atoi(os.Getenv("MOE_TEST_DEATH_NTH"))
	seen := 0
	prior := git.Hook
	t.Cleanup(func() { git.Hook = prior })
	git.Hook = func(dir string, args []string, _ time.Duration, err error) {
		if err != nil || killAt == "" || !strings.Contains(strings.Join(args, " "), killAt) {
			return
		}
		if seen++; seen == nth {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	var out bytes.Buffer
	code := Run([]string{"docket", "ride"}, &out, &out)
	t.Fatalf("worker survived to exit %d:\n%s", code, &out)
}

func workerDeathAgentScript() string {
	return `#!/bin/sh
set -eu
next=0
prompt=
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$canvas" ]; then
  printf '# Review\n\n## Gate\n\n%sjson\n%s\n%s\n\n## Findings\n\nFresh review.\n' '` + "\x60\x60\x60" + `' "$MOE_TEST_REVIEW_GATE" '` + "\x60\x60\x60" + `' > "$canvas"
  exit 0
fi
` + fakeBuildCanvasesSnippet("fresh build") + `
verdict=$MOE_TEST_BUILD_GATE
if [ -f "$MOE_TEST_BUILD_STARTED" ]; then
  verdict=$MOE_TEST_RECOVERY_GATE
elif [ "$MOE_TEST_BUILD_COMMIT" = true ]; then
  printf 'repair\n' > "$MOE_TEST_REPAIR_CLONE/fix.txt"
  git -C "$MOE_TEST_REPAIR_CLONE" add fix.txt
  git -C "$MOE_TEST_REPAIR_CLONE" commit -m 'repair CI'
fi
: > "$MOE_TEST_BUILD_STARTED"
for bf in $build_files; do
  sed "s/\"ready\"/\"$verdict\"/" "$bf" > "$bf.tmp"
  mv "$bf.tmp" "$bf"
  printf '\nGate %s.\n' "$verdict" >> "$bf"
done
`
}
