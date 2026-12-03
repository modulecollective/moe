package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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
			output := drivePushPTY(t, mode, f.projectID+"/"+f.runID)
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

func drivePushPTY(t *testing.T, mode, key string) string {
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
	send := func(line string) {
		if _, err := fmt.Fprintln(master, line); err != nil {
			t.Fatal(err)
		}
	}
	for {
		select {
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
			if mode == "cascade" && !answerSent && strings.Contains(output.String(), "run now?") {
				send("!!")
				answerSent = true
			}
			if mode != "cascade" && !usernameSent && strings.Contains(output.String(), "Username for ") {
				// Hold the first answer past the test deadline. A shared
				// deadline or a background process group would block the push.
				time.Sleep(shortPushGitBudget + 100*time.Millisecond)
				send("probe-user")
				usernameSent = true
			}
			if mode != "cascade" && !passwordSent && strings.Contains(output.String(), "Password for ") {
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
	setPushGitBudget(t)
	key := os.Getenv("MOE_PUSH_TEST_PTY_KEY")
	var code int
	if mode != "cascade" {
		code = Run([]string{"sdlc", "push", "--merge", key}, os.Stdout, os.Stderr)
	} else {
		root := os.Getenv("MOE_HOME")
		projectID, runID, _ := strings.Cut(key, "/")
		md, err := run.Load(root, projectID, runID)
		if err != nil {
			t.Fatal(err)
		}
		code = promptPushNextStage(pushCommand("sdlc"), nil, nil, root, md, "sdlc push", os.Stdout, os.Stderr)
	}
	fmt.Printf("push exit: %d\n", code)
}
