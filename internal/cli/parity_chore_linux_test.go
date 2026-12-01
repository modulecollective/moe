package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
)

func TestCLIChoreFlagEditSubprocess(t *testing.T) {
	if os.Getenv("MOE_TEST_CHORE_CHILD") == "1" {
		os.Exit(Run([]string{"chore", "edit", "tele/check", "--cadence", "2d"}, os.Stdout, os.Stderr))
	}
}

func TestCLIChoreFlagsRefuseAConcurrentRegisteredEdit(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	before := chore.Spec{Cadence: "1d", Prompt: "# Original prompt\n"}
	if err := chore.Create(root, "tele", "check", before); err != nil {
		t.Fatal(err)
	}
	client, generation, message := openRegisteredToolTurn(t, root, "Revise the prompt for chore tele/check.")
	revised := before
	revised.Prompt = "# Revised in chat\n"
	a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
		Kind: "chore_edit", ID: "edit", MessageID: message, Target: "tele/check",
		Arguments: contextRequest(t, choreSpecRequest{Project: "tele", Chore: "check", Revision: chore.SpecRevision(before), Spec: revised.Text()}),
	}}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	entered, release := filepath.Join(scratch, "entered"), filepath.Join(scratch, "release")
	t.Setenv("MOE_TEST_CHORE_GIT", gitBin)
	t.Setenv("MOE_TEST_CHORE_ENTERED", entered)
	t.Setenv("MOE_TEST_CHORE_RELEASE", release)
	const shim = `#!/bin/sh
set -eu
if [ "$1" = ls-files ] && [ "${MOE_TEST_CHORE_CHILD:-}" != 1 ]; then
    case "$*" in
        */chores/check/chore.json*)
            : > "$MOE_TEST_CHORE_ENTERED"
            while [ ! -e "$MOE_TEST_CHORE_RELEASE" ]; do sleep 0.01; done
            ;;
    esac
fi
exec "$MOE_TEST_CHORE_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(scratch, "git"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", scratch+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer os.WriteFile(release, nil, 0600)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var registered conversation.ActionResult
	finished := make(chan error, 1)
	go func() { finished <- client.Call(ctx, "action", a, &registered) }()
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case err := <-finished:
			t.Fatalf("registered edit never held the writer lock: %+v %v", registered, err)
		case <-ctx.Done():
			t.Fatal("registered edit did not reach its preflight")
		case <-time.After(5 * time.Millisecond):
		}
	}

	// The registered write is inside the lock and has yet to publish. Watch
	// the manifest so we can release it after the CLI read the old definition.
	dir := chore.Dir("tele", "check")
	manifest := dir + "/chore.json"
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if _, err := syscall.InotifyAddWatch(fd, filepath.Join(root, manifest), syscall.IN_CLOSE_NOWRITE); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCLIChoreFlagEditSubprocess$")
	cmd.Env = append(os.Environ(), "MOE_TEST_CHORE_CHILD=1")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	var event [1024]byte
	for {
		if n, err := syscall.Read(fd, event[:]); n > 0 {
			break
		} else if err != syscall.EAGAIN && err != syscall.EINTR {
			t.Fatalf("watch manifest: %d %v", n, err)
		}
		if ctx.Err() != nil {
			t.Fatal("the CLI did not read the old definition")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil || registered.State != "edited" {
		t.Fatalf("registered prompt edit: %+v %v", registered, err)
	}
	waitErr := cmd.Wait()
	if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(output.String(), chore.ErrChanged.Error()) {
		t.Errorf("stale CLI edit: %v\n%s", waitErr, &output)
	}
	assertGitFile(t, root, "HEAD:"+dir+"/prompt.md", revised.Prompt)
	if spec, err := chore.LoadSpec(root, "tele", "check"); err != nil || spec != revised {
		t.Errorf("checkout after stale edit: %+v %v, want %+v", spec, err, revised)
	}

	var out, stderr bytes.Buffer
	if code := Run([]string{"chore", "edit", "tele/check", "--cadence", "2d"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "edited chore") {
		t.Fatalf("fresh CLI edit: %d %s %s", code, &out, &stderr)
	}
	assertCommitPaths(t, root, "HEAD", manifest)
	assertGitFile(t, root, "HEAD:"+manifest, "{\n  \"cadence\": \"2d\"\n}\n")
	assertGitFile(t, root, "HEAD:"+dir+"/prompt.md", revised.Prompt)
}
