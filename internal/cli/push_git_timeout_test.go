package cli

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
)

const shortPushGitBudget = 800 * time.Millisecond

func setPushGitBudget(t *testing.T) {
	t.Helper()
	previous := headlessPushGitTimeout
	headlessPushGitTimeout = shortPushGitBudget
	t.Cleanup(func() { headlessPushGitTimeout = previous })
}

// Only named transfers in the run clone are intercepted. The canonical
// submodule fetch and setup/verification Git calls all use stock Git.
func installPushGitShim(t *testing.T, f *pushFixture, mode string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Git shim requires a Unix shell")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	t.Setenv("PUSH_TEST_REAL_GIT", realGit)
	t.Setenv("PUSH_TEST_CLONE", f.clonePath)
	t.Setenv("PUSH_TEST_BRANCH", f.branch)
	t.Setenv("PUSH_TEST_REGISTERED_FETCH", registeredDefaultFetchArgs(f))
	t.Setenv("PUSH_TEST_CALLS", logPath)
	t.Setenv("PUSH_TEST_MODE", mode)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
if [ "$PWD" = "$PUSH_TEST_CLONE" ]; then
  case "$*" in
    "fetch origin main"|"$PUSH_TEST_REGISTERED_FETCH"|"ls-remote --heads origin $PUSH_TEST_BRANCH"|"push -u origin $PUSH_TEST_BRANCH"|"push -u --force-with-lease origin $PUSH_TEST_BRANCH"|"push origin $PUSH_TEST_BRANCH:main"|"push origin --delete $PUSH_TEST_BRANCH"|rebase*)
      printf '%s\t%s\n' "$PWD" "$*" >>"$PUSH_TEST_CALLS"
      ;;
  esac
  case "$PUSH_TEST_MODE:$*" in
    'interrupt-fetch:fetch origin main'|"interrupt-registered-fetch:$PUSH_TEST_REGISTERED_FETCH"|"interrupt-advertise:ls-remote --heads origin $PUSH_TEST_BRANCH")
      exec "$PUSH_TEST_INTERRUPT_GATE"
      ;;
    'interrupt-advance:fetch origin main')
      if [ -f "$PUSH_TEST_CALLS.first-fetch" ]; then
        exec "$PUSH_TEST_INTERRUPT_GATE"
      fi
      touch "$PUSH_TEST_CALLS.first-fetch"
      ;;
    'prefetch:fetch origin main'|"advertise:ls-remote --heads origin $PUSH_TEST_BRANCH"|"branch:push -u origin $PUSH_TEST_BRANCH"|"delete:push origin --delete $PUSH_TEST_BRANCH")
      echo 'transport waiting for reply' >&2
      exec sleep 5
      ;;
    "no-ship-timeout:$PUSH_TEST_REGISTERED_FETCH")
      [ "$GIT_TERMINAL_PROMPT" = 0 ] && [ "${GIT_ASKPASS-unset}" = "" ] || exit 4
      echo 'registered default fetch waiting for reply with prompts disabled' >&2
      exec sleep 5
      ;;
    "ff:push origin $PUSH_TEST_BRANCH:main")
      "$PUSH_TEST_REAL_GIT" "$@" || exit "$?"
      echo 'default ref updated, reply withheld' >&2
      exec sleep 5
      ;;
    "leased:push -u --force-with-lease origin $PUSH_TEST_BRANCH")
      "$PUSH_TEST_REAL_GIT" "$@" || exit "$?"
      echo 'PR branch updated, reply withheld' >&2
      exec sleep 5
      ;;
    'probe:fetch origin main')
      if [ -f "$PUSH_TEST_CALLS.first-fetch" ]; then
        echo 'advance probe waiting for reply' >&2
        exec sleep 5
      fi
      touch "$PUSH_TEST_CALLS.first-fetch"
      ;;
    "stderr:ls-remote --heads origin $PUSH_TEST_BRANCH")
      printf 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\trefs/heads/%s\n' "$PUSH_TEST_BRANCH" >&2
      ;;
    "lookup-error:ls-remote --heads origin $PUSH_TEST_BRANCH")
      echo 'ordinary advertisement failure' >&2
      exit 3
      ;;
    "slow-success:push -u origin $PUSH_TEST_BRANCH"|"slow-success:push origin $PUSH_TEST_BRANCH:main")
      sleep 0.45
      ;;
    "tty:push -u origin $PUSH_TEST_BRANCH")
      if [ ! -t 0 ]; then echo 'push stdin is not a tty' >&2; exit 4; fi
      echo 'push inherited terminal stdin'
      ;;
    "redirected:push -u origin $PUSH_TEST_BRANCH")
      if [ -t 0 ]; then echo 'push expected redirected stdin' >&2; exit 4; fi
      echo 'push inherited redirected stdin'
      ;;
    "no-tty:push -u origin $PUSH_TEST_BRANCH")
      if [ -t 0 ]; then echo 'headless push inherited a tty' >&2; exit 4; fi
      echo 'headless push stdin is disconnected'
      exec sleep 5
      ;;
  esac
fi
exec "$PUSH_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return logPath
}

func requirePushGitCalls(t *testing.T, f *pushFixture, logPath string, want []string) {
	t.Helper()
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(content)), "\n") {
		dir, argv, _ := strings.Cut(line, "\t")
		if dir != f.clonePath {
			t.Fatalf("logged Git in %q, want %q", dir, f.clonePath)
		}
		got = append(got, argv)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Git transfers in run clone = %q, want %q", got, want)
	}
	t.Logf("run-clone Git argv = %q", got)
}

func pushTransferArgs(f *pushFixture) []string {
	return []string{
		"fetch origin main",
		"ls-remote --heads origin " + f.branch,
		"push -u origin " + f.branch,
		"push origin " + f.branch + ":main",
		"push origin --delete " + f.branch,
	}
}

func registeredDefaultFetchArgs(f *pushFixture) string {
	return "fetch --no-tags --no-prune --no-prune-tags --no-recurse-submodules --refmap= -- " + f.origin + " refs/heads/main"
}

func TestHeadlessPushNoShipFetchDeadlineAndRetry(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	setPushGitBudget(t)
	logPath := installPushGitShim(t, f, "no-ship-timeout")
	t.Setenv("MOE_HOME", f.root)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("GIT_ASKPASS", "/unused-test-askpass")
	key := f.projectID + "/" + f.runID
	var stdout, stderr bytes.Buffer
	code, err := runPushTypedWithOptions("sdlc", []string{key}, pushRunOptions{Headless: true}, &stdout, &stderr)
	t.Logf("headless push exit %d\n%s%s", code, &stdout, &stderr)
	if code != 1 || err != nil || !strings.Contains(stderr.String(), "fetch registered default refs/heads/main: timed out after") ||
		!strings.Contains(stderr.String(), "registered default fetch waiting for reply with prompts disabled") ||
		f.reloadRun().Status != run.StatusInProgress || !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatal("expected the bounded fetch to expire and leave the run open")
	}
	requirePushGitCalls(t, f, logPath, []string{registeredDefaultFetchArgs(f)})
	t.Setenv("PUSH_TEST_MODE", "passthrough")
	out, errs, code := f.runInRoot("sdlc", "push", key)
	t.Logf("retry moe sdlc push %s exit %d\n%s%s", key, code, out, errs)
	if code != 0 || f.reloadRun().Status != run.StatusClosed {
		t.Fatal("expected the same run to close after a successful fresh fetch")
	}
	requirePushGitCalls(t, f, logPath, []string{registeredDefaultFetchArgs(f), registeredDefaultFetchArgs(f)})
}

func TestHeadlessPushGitDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name, mode, diagnostic string
		transfers              int
		defaultUpdated         bool
	}{
		{"pre-push fetch", "prefetch", "push: fetch origin/main: timed out after", 1, false},
		{"branch advertisement", "advertise", "push: advertise branch moe/fix-it: git ls-remote --heads origin moe/fix-it: timed out after", 2, false},
		{"PR branch publication", "branch", "origin ref refs/heads/moe/fix-it may have updated; inspect it before retrying the PR route", 3, false},
		{"fast-forward lost reply", "ff", "origin ref refs/heads/main may have updated to ", 4, true},
		{"advance probe", "probe", "could not determine whether origin/main advanced: push: fetch origin/main: timed out after", 4, false},
		{"branch deletion", "delete", "warning: push: delete remote branch moe/fix-it: git push origin --delete moe/fix-it: timed out after", 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			seed := f.originHead()
			setPushGitBudget(t)
			key := f.projectID + "/" + f.runID
			args := []string{key}
			if tc.mode == "branch" {
				args = append(args, "--pr")
			}
			if tc.mode == "probe" {
				hook := "#!/bin/sh\n[ \"$1\" != refs/heads/main ] || exit 1\n"
				if err := os.WriteFile(filepath.Join(f.origin, "hooks", "update"), []byte(hook), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			projectHook := filepath.Join(t.TempDir(), "project-hook-ran")
			t.Setenv("PUSH_TEST_PROJECT_HOOK", projectHook)
			writeHookScript(t, f.root, f.projectID, "pre-push", "probe.sh", "#!/bin/sh\ntouch \"$PUSH_TEST_PROJECT_HOOK\"\n")
			recovery := false
			previousRecovery, previousHook := openCodeSessionForRebaseConflict, openCodeSessionForHookFailure
			openCodeSessionForRebaseConflict = func(*run.Metadata, *push.RebaseConflictError, bool, io.Writer, io.Writer) (int, error) {
				recovery = true
				return 1, nil
			}
			openCodeSessionForHookFailure = func(*run.Metadata, *hookFailure, bool, io.Writer, io.Writer) (int, error) {
				recovery = true
				return 1, nil
			}
			t.Cleanup(func() {
				openCodeSessionForRebaseConflict, openCodeSessionForHookFailure = previousRecovery, previousHook
			})

			logPath := installPushGitShim(t, f, tc.mode)
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("NO_COLOR", "1")
			var stdout, stderr bytes.Buffer
			code, err := runPushTypedWithOptions("sdlc", args, pushRunOptions{Headless: true}, &stdout, &stderr)
			merged := tc.mode == "delete"
			wantCode := 1
			if merged {
				wantCode = 0
			}
			out := stderr.String()
			if code != wantCode || err != nil || recovery || !strings.Contains(out, tc.diagnostic) || !strings.Contains(out, "timed out after") {
				t.Fatalf("push = (%d, %v), recovery = %t, stdout=%s\nstderr=%s", code, err, recovery, &stdout, out)
			}
			for mode, want := range map[string]string{
				"prefetch":  "transport waiting for reply",
				"advertise": "transport waiting for reply",
				"branch":    "git push -u origin " + f.branch + ": timed out after",
				"ff":        tc.diagnostic + f.tipSHA,
				"probe":     "[remote rejected]",
			} {
				if tc.mode == mode && !strings.Contains(out, want) {
					t.Errorf("stderr = %q, want %q", out, want)
				}
			}
			t.Logf("exit %d, stderr:\n%s", code, strings.TrimSpace(out))
			wantCalls := pushTransferArgs(f)[:tc.transfers]
			if tc.mode == "probe" {
				wantCalls = append(wantCalls, wantCalls[0])
			}
			requirePushGitCalls(t, f, logPath, wantCalls)
			if _, err := os.Stat(projectHook); (tc.mode == "prefetch" && !os.IsNotExist(err)) || (tc.mode != "prefetch" && err != nil) {
				t.Fatalf("project hook marker: mode=%s, stat error=%v", tc.mode, err)
			}
			wantMain := seed
			if tc.defaultUpdated {
				wantMain = f.tipSHA
			}
			if got := f.originHead(); got != wantMain {
				t.Errorf("origin main = %s, want %s", got, wantMain)
			}
			if hasBranch := f.originHasRef("refs/heads/" + f.branch); hasBranch != (tc.transfers >= 4) {
				t.Errorf("origin has run branch = %t after argv %q", hasBranch, wantCalls)
			}
			if hasClone := sandbox.Exists(f.root, f.projectID, f.runID); hasClone == merged {
				t.Errorf("clone exists = %t after merge = %t", hasClone, merged)
			}
			wantStatus := run.StatusInProgress
			if merged {
				wantStatus = run.StatusMerged
			}
			if got := f.reloadRun().Status; got != wantStatus {
				t.Errorf("run status = %s, want %s", got, wantStatus)
			}
			journal := gittest.Output(t, f.root, "log", "--format=%B")
			if recorded := strings.Contains(journal, "MoE-Document: push"); recorded != merged {
				t.Errorf("shipment record exists = %t after merge = %t", recorded, merged)
			}
			if merged && !strings.Contains(journal, "MoE-Merged: "+f.tipSHA) {
				t.Errorf("merge record missing confirmed tip %s", f.tipSHA)
			}
			if pendingRecordExists(f) || prPendingExists(f) {
				t.Error("unexpected pending shipment record")
			}
			if !merged {
				if _, err := os.Stat(filepath.Join(f.root, run.ContentPath(f.projectID, f.runID, "push"))); !os.IsNotExist(err) {
					t.Errorf("unexpected push canvas or stat error: %v", err)
				}
			}
			if tc.mode == "ff" {
				t.Setenv("PUSH_TEST_MODE", "passthrough")
				stdout, stderr, code := f.runInRoot("sdlc", "push", "--merge", key)
				if code != 0 || f.reloadRun().Status != run.StatusMerged ||
					f.originHead() != f.tipSHA || f.originHasRef("refs/heads/"+f.branch) ||
					sandbox.Exists(f.root, f.projectID, f.runID) ||
					!strings.Contains(gittest.Output(t, f.root, "log", "--format=%B"), "MoE-Merged: "+f.tipSHA) {
					t.Fatalf("foreground recovery exit %d\nstdout=%s\nstderr=%s", code, stdout, stderr)
				}
				t.Logf("foreground recovery exit %d, recorded the inspected tip %s", code, f.tipSHA)
			}
		})
	}
}

func TestHeadlessPushBranchAdvertisement(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		existing string
		leased   bool
	}{
		{mode: "slow-success"},
		{mode: "stderr"},
		{mode: "lookup-error"},
		{mode: "suffix-match", existing: "other/moe/fix-it"},
		{mode: "advertised", existing: "moe/fix-it", leased: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newPushFixture(t)
			if tc.existing != "" {
				gittest.Run(t, f.clonePath, "remote", "set-url", "origin", f.origin)
				gittest.Run(t, f.clonePath, "push", "origin", "HEAD:refs/heads/"+tc.existing)
				advertisement := gittest.Output(t, f.clonePath, "ls-remote", "--heads", "origin", f.branch)
				if !strings.Contains(advertisement, "refs/heads/"+tc.existing) {
					t.Fatalf("expected the seeded ref in Git's advertisement, got %q", advertisement)
				}
			}
			setPushGitBudget(t)
			logPath := installPushGitShim(t, f, tc.mode)
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("NO_COLOR", "1")
			var stdout, stderr bytes.Buffer
			code, err := runPushTypedWithOptions("sdlc", []string{f.projectID + "/" + f.runID}, pushRunOptions{Headless: true}, &stdout, &stderr)
			if code != 0 || err != nil || f.originHead() != f.tipSHA || f.reloadRun().Status != run.StatusMerged {
				t.Fatalf("push = (%d, %v), remote main = %s, stdout=%s\nstderr=%s", code, err, f.originHead(), &stdout, &stderr)
			}
			wantCalls := pushTransferArgs(f)
			if tc.leased {
				wantCalls[2] = "push -u --force-with-lease origin " + f.branch
			}
			requirePushGitCalls(t, f, logPath, wantCalls)
			t.Logf("exit %d, confirmed merged tip %s", code, f.tipSHA)
		})
	}
}
