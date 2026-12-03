package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
)

func TestPushGitUnderPTY(t *testing.T) {
	for _, mode := range []string{"foreground", "redirected", "cascade"} {
		t.Run(mode, func(t *testing.T) {
			f := newPushFixture(t)
			seed := f.originHead()
			shimMode := "no-tty"
			if mode != "cascade" {
				shimMode = "tty"
				if mode == "redirected" {
					shimMode = mode
				}
				// Exercise Git's own /dev/tty credential path without an
				// external server. Only the first push needs credential input.
				hook := `#!/bin/sh
[ ! -f .git/credential-verified ] || exit 0
reply=$(printf 'protocol=https\nhost=probe.invalid\n\n' | git -c credential.helper= credential fill) || exit "$?"
printf '%s\n' "$reply" | grep -qx 'username=probe-user' || exit 2
printf '%s\n' "$reply" | grep -qx 'password=probe-password' || exit 3
touch .git/credential-verified
echo 'Git verified the synthetic credentials' >&2
`
				if err := os.WriteFile(filepath.Join(f.clonePath, ".git", "hooks", "pre-push"), []byte(hook), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			logPath := installPushGitShim(t, f, shimMode)
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("NO_COLOR", "1")
			t.Setenv("GIT_TERMINAL_PROMPT", "1")
			t.Setenv("GIT_ASKPASS", "")
			t.Setenv("SSH_ASKPASS", "")
			output := drivePushPTY(t, mode, f.projectID+"/"+f.runID, "", false)
			wantCalls := pushTransferArgs(f)
			wantStatus, wantMain := run.StatusMerged, f.tipSHA
			want := []string{"push inherited terminal stdin", "Git verified the synthetic credentials", "push exit: 0"}
			if mode == "redirected" {
				want[0] = "push inherited redirected stdin"
			}
			if mode == "cascade" {
				wantCalls = wantCalls[:3]
				wantStatus, wantMain = run.StatusInProgress, seed
				want = []string{"headless push stdin is disconnected", "timed out after", "push exit: 1"}
			}
			// Avoid echoing terminal input in test failure logs.
			output = strings.ReplaceAll(output, "probe-password", "[synthetic password]")
			for _, needle := range want {
				if !strings.Contains(output, needle) {
					t.Errorf("missing %q in PTY transcript:\n%s", needle, output)
				}
			}
			if f.originHead() != wantMain || f.reloadRun().Status != wantStatus {
				t.Errorf("origin main = %s, status = %s; want %s and %s", f.originHead(), f.reloadRun().Status, wantMain, wantStatus)
			}
			requirePushGitCalls(t, f, logPath, wantCalls)
			t.Log(strings.TrimSpace(output))
		})
	}
}

func TestHeadlessPushInterruptUnderPTY(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("needs flock to observe when Git's helper exits")
	}
	for _, tc := range []struct {
		name, mode, transfer, diagnostic       string
		calls                                  int
		publishedBranch, publishedMain, merged bool
	}{
		{"prompt branch", "prompt-interrupt", "branch", "origin ref refs/heads/moe/fix-it may have updated", 3, false, false, false},
		{"PR branch lost reply", "prompt-interrupt", "pr-branch", "inspect it before retrying the PR route", 3, true, false, false},
		{"PR creation", "direct-interrupt", "pr-create", "the PR may have been opened anyway", 3, true, false, false},
		{"direct cascade branch", "direct-interrupt", "branch", "origin ref refs/heads/moe/fix-it may have updated", 3, false, false, false},
		{"typed headless SIGTERM", "typed-interrupt", "branch", "origin ref refs/heads/moe/fix-it may have updated", 3, false, false, false},
		{"initial fetch", "direct-interrupt", "fetch", "fetch origin/main: context canceled", 1, false, false, false},
		{"advertisement", "direct-interrupt", "advertise", "advertise branch moe/fix-it", 2, false, false, false},
		{"advance probe", "direct-interrupt", "advance", "could not determine whether origin/main advanced", 5, true, false, false},
		{"fast-forward lost reply", "direct-interrupt", "fast-forward", "origin ref refs/heads/main may have updated", 4, true, true, false},
		{"delete after confirmed merge", "direct-interrupt", "delete", "warning: push: delete remote branch moe/fix-it", 5, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *pushFixture
			if strings.HasPrefix(tc.transfer, "pr-") {
				f = routeFixture(t, "pr")
				// The PTY subprocess's TestMain resets GIT_CONFIG_GLOBAL.
				gittest.Run(t, f.clonePath, "config", "url."+f.origin+".insteadOf", "https://github.com/owner/repo.git")
			} else {
				f = newPushFixture(t)
			}
			seed := f.originHead()
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("NO_COLOR", "1")
			dir := t.TempDir()
			gate, ready, lock := filepath.Join(dir, "gate"), filepath.Join(dir, "ready"), filepath.Join(dir, "lock")
			t.Setenv("PUSH_TEST_INTERRUPT_GATE", gate)
			t.Setenv("PUSH_TEST_INTERRUPT_LOCK", lock)
			t.Setenv("PUSH_TEST_INTERRUPT_READY", ready)
			if tc.transfer == "pr-create" {
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				writeExecutable(t, filepath.Join(dir, "gh"), `#!/bin/sh
case "$1:$2" in
  pr:list) echo '[]' ;;
  pr:create) exec "$PUSH_TEST_INTERRUPT_GATE" ;;
  *) exit 2 ;;
esac
`)
				t.Setenv("MOE_PUSH_TEST_SYNTHESIZE", "1")
			}
			// The lock is inherited by the waiting child. Checking it after
			// MoE returns distinguishes a group kill from a leader-only kill.
			writeExecutable(t, gate, `#!/bin/sh
exec 9>"$PUSH_TEST_INTERRUPT_LOCK"
flock -xn 9 || exit 1
touch "$PUSH_TEST_INTERRUPT_READY"
exec sleep 30
`)
			switch tc.transfer {
			case "branch", "delete":
				writeExecutable(t, filepath.Join(f.clonePath, ".git", "hooks", "pre-push"), `#!/bin/sh
read -r local_ref local_oid remote_ref remote_oid || exit 0
case "$PUSH_TEST_MODE:$local_ref:$remote_ref" in
  "interrupt-branch:refs/heads/$PUSH_TEST_BRANCH:refs/heads/$PUSH_TEST_BRANCH"|"interrupt-delete:(delete):refs/heads/$PUSH_TEST_BRANCH")
    exec "$PUSH_TEST_INTERRUPT_GATE"
    ;;
esac
`)
			case "advance":
				writeExecutable(t, filepath.Join(f.origin, "hooks", "update"), "#!/bin/sh\n[ \"$1\" != refs/heads/main ]\n")
			case "pr-branch":
				writeExecutable(t, filepath.Join(f.origin, "hooks", "post-receive"), `#!/bin/sh
read -r old_oid new_oid ref
[ "$ref" != "refs/heads/$PUSH_TEST_BRANCH" ] || exec "$PUSH_TEST_INTERRUPT_GATE"
`)
			case "fast-forward":
				writeExecutable(t, filepath.Join(f.origin, "hooks", "post-receive"), `#!/bin/sh
read -r old_oid new_oid ref
[ "$ref" != refs/heads/main ] || exec "$PUSH_TEST_INTERRUPT_GATE"
`)
			}
			log := installPushGitShim(t, f, "interrupt-"+tc.transfer)
			output := drivePushPTY(t, tc.mode, f.projectID+"/"+f.runID, ready, tc.mode == "typed-interrupt")
			fd, err := os.Open(lock)
			if err != nil {
				t.Fatalf("open Git helper lock: %v\n%s", err, output)
			}
			defer fd.Close()
			if err := syscall.Flock(int(fd.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatalf("Git helper still holds its lock after the owner returned: %v\n%s", err, output)
			}
			wantExit, wantStatus := "push exit: 130", run.StatusInProgress
			if tc.merged {
				wantExit, wantStatus = "push exit: 0", run.StatusMerged
			}
			for _, want := range []string{wantExit, tc.diagnostic, "context canceled"} {
				if !strings.Contains(output, want) {
					t.Errorf("missing %q in PTY transcript:\n%s", want, output)
				}
			}
			wantCalls := pushTransferArgs(f)
			if tc.transfer == "advance" {
				wantCalls = append(wantCalls[:4], wantCalls[0])
			}
			requirePushGitCalls(t, f, log, wantCalls[:tc.calls])
			wantMain := seed
			if tc.publishedMain {
				wantMain = f.tipSHA
			}
			if main := f.originHead(); main != wantMain {
				t.Errorf("origin/main = %s, want %s", main, wantMain)
			}
			if exists := f.originHasRef("refs/heads/" + f.branch); exists != tc.publishedBranch {
				t.Errorf("published branch exists = %t, want %t", exists, tc.publishedBranch)
			}
			wantRecord := ""
			if tc.merged {
				wantRecord = f.tipSHA
			}
			if status, merged := f.reloadRun().Status, push.MergedSHA(f.root, f.projectID, f.runID); status != wantStatus || merged != wantRecord {
				t.Errorf("status = %s, merge record = %q; want %s and %q", status, merged, wantStatus, wantRecord)
			}
			for _, name := range []string{mergeRecordPendingName, prRecordPendingName} {
				if _, err := os.Stat(filepath.Join(f.root, run.Dir(f.projectID, f.runID), name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("pending record %s after interrupt: %v", name, err)
				}
			}
			if _, err := os.Stat(f.clonePath); (tc.merged && !errors.Is(err, os.ErrNotExist)) || (!tc.merged && err != nil) {
				t.Errorf("clone after ship: %v", err)
			}
			t.Log(strings.TrimSpace(output))
		})
	}
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
}

func drivePushPTY(t *testing.T, mode, key, interruptReady string, terminate bool) string {
	t.Helper()
	master, slave := cooldownPTY(t)
	if err := syscall.SetNonblock(int(slave.Fd()), false); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestPushGitPTYHelper$")
	cmd.Env = append(os.Environ(), "MOE_PUSH_TEST_PTY_MODE="+mode, "MOE_PUSH_TEST_PTY_KEY="+key)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if mode == "redirected" {
		cmd.Stdin = nil
		cmd.ExtraFiles = []*os.File{slave}
		cmd.SysProcAttr.Ctty = 3
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = slave.Close()
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	chunks := make(chan string)
	stopRead := make(chan struct{})
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer close(chunks)
		var buf [4096]byte
		for {
			n, err := master.Read(buf[:])
			if n != 0 {
				select {
				case chunks <- string(buf[:n]):
				case <-stopRead:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() {
		close(stopRead)
		_ = master.Close()
		_ = cmd.Process.Kill()
		<-readDone
		<-done
	}()

	var output strings.Builder
	usernameSent, passwordSent, answerSent := false, false, false
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	var checkReady <-chan time.Time
	if interruptReady != "" {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		checkReady = ticker.C
	}
	answeredByPrompt := mode == "cascade" || mode == "prompt-interrupt"
	send := func(line string) {
		if _, err := fmt.Fprintln(master, line); err != nil {
			t.Fatal(err)
		}
	}
	for {
		select {
		case <-checkReady:
			if _, err := os.Stat(interruptReady); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				t.Fatal(err)
			}
			checkReady = nil
			if terminate {
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			} else if _, err := master.Write([]byte{3}); err != nil {
				t.Fatal(err)
			}
		case chunk, ok := <-chunks:
			if !ok {
				select {
				case <-done:
					if waitErr != nil {
						t.Fatalf("PTY child: %v\n%s", waitErr, output.String())
					}
					return output.String()
				case <-timer.C:
					t.Fatal("PTY child closed terminal without exiting")
				}
			}
			output.WriteString(chunk)
			if answeredByPrompt && !answerSent && strings.Contains(output.String(), "run now?") {
				send("!!")
				answerSent = true
			}
			if interruptReady == "" && !answeredByPrompt && !usernameSent && strings.Contains(output.String(), "Username for ") {
				// Hold the first answer past the test deadline. A shared
				// deadline or a background process group would block the push.
				time.Sleep(shortPushGitBudget + 100*time.Millisecond)
				send("probe-user")
				usernameSent = true
			}
			if interruptReady == "" && !answeredByPrompt && !passwordSent && strings.Contains(output.String(), "Password for ") {
				send("probe-password")
				passwordSent = true
			}
		case <-timer.C:
			t.Fatalf("PTY drive timed out\n%s", output.String())
		}
	}
}

func TestPushGitPTYHelper(t *testing.T) {
	mode := os.Getenv("MOE_PUSH_TEST_PTY_MODE")
	if mode == "" {
		return
	}
	if strings.HasSuffix(mode, "-interrupt") {
		headlessPushGitTimeout = 25 * time.Second
	} else {
		setPushGitBudget(t)
	}
	key := os.Getenv("MOE_PUSH_TEST_PTY_KEY")
	var code int
	switch mode {
	case "foreground", "redirected":
		code = Run([]string{"sdlc", "push", "--merge", key}, os.Stdout, os.Stderr)
	case "typed-interrupt":
		code, _ = runPushTypedWithOptions("sdlc", []string{key}, pushRunOptions{Headless: true}, os.Stdout, os.Stderr)
	default:
		root := os.Getenv("MOE_HOME")
		projectID, runID, _ := strings.Cut(key, "/")
		md, err := run.Load(root, projectID, runID)
		if err != nil {
			t.Fatal(err)
		}
		if os.Getenv("MOE_PUSH_TEST_SYNTHESIZE") == "1" {
			stubSynthesisWritesCanvas(t, root, projectID, runID, "## PR body\n\nTest PR.\n")
		}
		if mode == "direct-interrupt" {
			_, _, code = cascadeShipStep("sdlc", md, os.Stdout, os.Stderr)
		} else {
			code = promptPushNextStage(pushCommand("sdlc"), nil, nil, root, md, "sdlc push", os.Stdout, os.Stderr)
		}
	}
	fmt.Printf("push exit: %d\n", code)
}
