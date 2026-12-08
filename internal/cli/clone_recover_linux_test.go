//go:build linux

package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

func changedTeardownFixture(t *testing.T, status string) (string, closeResources) {
	t.Helper()
	root, _ := gcFixture(t, run.StatusInProgress, time.Now().UTC())
	installCloseResourceHooks(t, root, "tele")
	resources := allocateCloseResources(t, root, "tele", "finish")
	script := filepath.Join(root, "projects", "tele", "hooks", devEnvTeardownDirRel, "10-resources.sh")
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, script, string(body)+`printf 'replacement ran\n' > "$TEST_CLOSE_PARENT/replacement"
`)
	gittest.Run(t, root, "add", script)
	gittest.Commit(t, root, "replace recorded teardown hook")
	commitGCState(t, root, status, time.Now().UTC())
	return root, resources
}

func driveCloneRecoveryTTY(t *testing.T, root, digestResponse string, beforeDigestResponse func(), wantExit int, wantOutput string) string {
	t.Helper()
	_, master, screen, done := startCloneTTY(t, root, "clone", "recover", "tele/finish")
	reply := func(prompt, answer string, beforeReply func()) {
		waitCloneCondition(t, prompt, func() bool {
			output := screen.String()
			return strings.Contains(output, prompt) || strings.Contains(output, "clone recover:")
		})
		if output := screen.String(); !strings.Contains(output, prompt) {
			t.Fatalf("missing %s in recovery output:\n%s", prompt, output)
		}
		if beforeReply != nil {
			beforeReply()
		}
		if _, err := io.WriteString(master, answer+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	reply(`Type "tele/finish stopped"`, "tele/finish stopped", nil)
	if digestResponse != "" {
		reply(`Type "tele/finish approve teardown"`, digestResponse, beforeDigestResponse)
	}
	select {
	case err := <-done:
		exit := 0
		if err != nil {
			var status *exec.ExitError
			if !errors.As(err, &status) {
				t.Fatal(err)
			}
			exit = status.ExitCode()
		}
		if exit != wantExit {
			t.Fatalf("recovery exit %d, want %d:\n%s", exit, wantExit, screen.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("recovery did not exit:", screen.String())
	}
	waitCloneCondition(t, wantOutput, func() bool { return strings.Contains(screen.String(), wantOutput) })
	t.Logf("moe clone recover tele/finish: exit %d, %q", wantExit, wantOutput)
	return screen.String()
}

func assertChangedTeardownHold(t *testing.T) cloneResult {
	t.Helper()
	report, code := gcReport(t, "--apply", "tele/finish")
	result := report.Candidates[0]
	if code != 0 || result.Outcome != "held" || result.Reason != "cleanup_recovery_required" {
		t.Fatalf("changed hook GC: exit %d %+v", code, result)
	}
	t.Logf("moe clone gc --json --apply tele/finish: exit %d, %s (%s)", code, result.Outcome, result.Reason)
	return result
}

func TestCloneRecoveryApprovesLargeTerminalTeardown(t *testing.T) {
	for _, status := range []string{run.StatusClosed, run.StatusMerged, run.StatusPromoted} {
		t.Run(status, func(t *testing.T) {
			root, resources := changedTeardownFixture(t, status)
			deps := seedIgnoredDependencies(t, resources.clone)
			cachePath := filepath.Join(resources.clone, devEnvCacheRel)
			originalCache, err := os.ReadFile(cachePath)
			if err != nil {
				t.Fatal(err)
			}
			assertChangedTeardownHold(t)

			fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fd)
			if _, err := syscall.InotifyAddWatch(fd, deps, syscall.IN_OPEN|syscall.IN_ACCESS); err != nil {
				t.Fatal(err)
			}
			if status == run.StatusClosed {
				driveCloneRecoveryTTY(t, root, "no", nil, 1, "confirmation declined")
				resources.assertRetained(t)
				assertChangedTeardownHold(t)
			}
			out := driveCloneRecoveryTTY(t, root, "tele/finish approve teardown", nil, 0, "recovered tele/finish; clone retained")
			if !strings.Contains(out, "Teardown digest change against retained ORIGINAL resource addresses:") ||
				!strings.Contains(out, "10-resources.sh: ") || !strings.Contains(out, " -> ") {
				t.Fatalf("missing recorded digest diff:\n%s", out)
			}
			resources.assertRetained(t)
			if after, err := os.ReadFile(cachePath); err != nil || !bytes.Equal(originalCache, after) {
				t.Fatalf("recovery changed the original cache: %v", err)
			}
			if n, err := syscall.Read(fd, make([]byte, 4096)); err != syscall.EAGAIN {
				t.Fatalf("recovery opened ignored dependencies: %d bytes, %v", n, err)
			}
			t.Log("ignored dependencies unopened; clone, cache bytes and original resource retained")

			report, code := gcReport(t, "--apply", "tele/finish")
			if result := report.Candidates[0]; code != 0 || result.Outcome != "removed" || result.Reason != status+"_disposable" {
				t.Fatalf("GC after approval: exit %d %+v", code, result)
			}
			resources.assertReleased(t)
			if body, err := os.ReadFile(filepath.Join(filepath.Dir(resources.receipt), "replacement")); err != nil || string(body) != "replacement ran\n" {
				t.Fatalf("replacement hook marker: %q, %v", body, err)
			}
			t.Logf("moe clone gc --json --apply tele/finish: exit %d, removed (%s_disposable); replacement ran once at the original address; outside sentinel survived", code, status)
		})
	}
}

func TestCloneRecoveryKeepsInventoryWithoutTerminalProof(t *testing.T) {
	for _, observation := range []string{run.StatusInProgress, run.StatusPushed, "uncommitted-closed"} {
		t.Run(observation, func(t *testing.T) {
			status := observation
			if observation == "uncommitted-closed" {
				status = run.StatusInProgress
			}
			root, resources := changedTeardownFixture(t, status)
			if observation == "uncommitted-closed" {
				md := loadRun(t, root, "tele", "finish")
				md.Status = run.StatusClosed
				if err := run.Save(root, md); err != nil {
					t.Fatal(err)
				}
				driveCloneRecoveryTTY(t, root, "tele/finish approve teardown", nil, 0, "recovered tele/finish; clone retained")
				resources.assertRetained(t)
				report, code := gcReport(t, "--apply", "tele/finish")
				if result := report.Candidates[0]; code != 0 || result.Reason != "terminal_history_unproven" {
					t.Fatalf("GC without terminal proof: exit %d %+v", code, result)
				}
				t.Log("moe clone gc --json --apply tele/finish: held (terminal_history_unproven)")
			}
			seedIgnoredDependencies(t, resources.clone)
			out := driveCloneRecoveryTTY(t, root, "", nil, 1, "clone inventory limit exceeded")
			if strings.Contains(out, "approve teardown") {
				t.Fatalf("over-limit recovery reached digest approval:\n%s", out)
			}
			resources.assertRetained(t)
		})
	}
}

func TestCloneRecoveryRejectsNewTerminalTransitionDuringApproval(t *testing.T) {
	root, resources := changedTeardownFixture(t, run.StatusClosed)
	original := assertChangedTeardownHold(t)
	driveCloneRecoveryTTY(t, root, "tele/finish approve teardown", func() {
		commitGCState(t, root, run.StatusInProgress, time.Now().UTC())
		commitGCState(t, root, run.StatusClosed, time.Now().UTC())
	}, 1, "terminal transition changed during script approval")
	fresh := assertChangedTeardownHold(t)
	if original.Terminal == nil || fresh.Terminal == nil || original.Terminal.Commit == fresh.Terminal.Commit {
		t.Fatalf("fixture did not replace terminal transition: %v -> %v", original.Terminal, fresh.Terminal)
	}
	resources.assertRetained(t)
	driveCloneRecoveryTTY(t, root, "tele/finish approve teardown", nil, 0, "recovered tele/finish; clone retained")
}

func TestCloneRecoveryRejectsChangedIdentityDuringApproval(t *testing.T) {
	root, resources := changedTeardownFixture(t, run.StatusClosed)
	parked := resources.clone + "-original"
	driveCloneRecoveryTTY(t, root, "tele/finish approve teardown", func() {
		if err := os.Rename(resources.clone, parked); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(resources.clone, 0o700); err != nil {
			t.Fatal(err)
		}
		gittest.InitAt(t, resources.clone)
		marker := filepath.Join(".moe", "clone-identity.json")
		body, err := os.ReadFile(filepath.Join(parked, marker))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(resources.clone, ".moe"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(resources.clone, marker), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}, 1, "clone identity or mount namespace changed")
	replacement := resources.clone + "-replacement"
	if err := os.Rename(resources.clone, replacement); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(parked, resources.clone); err != nil {
		t.Fatal(err)
	}
	assertChangedTeardownHold(t)
	resources.assertRetained(t)
}
