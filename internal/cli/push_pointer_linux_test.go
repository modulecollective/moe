//go:build linux

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/serve/pty"
	"github.com/modulecollective/moe/internal/sync"
)

const pointerTestBudget = 3 * time.Second

// The SSH executable gates Git's actual transport and then runs upload-pack
// against the fixture's bare origin. At a clone gate Git has already created
// the worktree's .git file and the new gitdir. The transport holds a flock
// and captured output open, so a leader-only kill cannot pass.
func pointerTransport(t *testing.T, f *pushFixture, stallClone, stallFetch bool) string {
	t.Helper()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock executable unavailable")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "transport")
	body := `#!/bin/sh
case "$*" in
  *"/nested"*) origin="$MOE_POINTER_NESTED"; phase=clone ;;
  *)
    origin="$MOE_POINTER_ORIGIN"
    phase=clone
    if [ "$PWD" = "$MOE_POINTER_CANONICAL" ]; then phase=fetch; fi
    ;;
esac
dir="$MOE_POINTER_TRANSPORT"
if [ -f "$dir/$phase.stall" ] && [ ! -f "$dir/$phase.release" ]; then
  exec 9>"$dir/$phase.lease"
  flock -n 9 || exit 99
  printf '%s\n%s\n%s\n' "$PWD" "$*" "$GIT_TERMINAL_PROMPT" >"$dir/$phase.tmp"
  mv "$dir/$phase.tmp" "$dir/$phase.started"
  until [ -f "$dir/$phase.release" ]; do sleep 0.02; done
  touch "$dir/$phase.released"
fi
exec git-upload-pack "$origin"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", strconv.Quote(script))
	t.Setenv("GIT_SSH_VARIANT", "simple")
	t.Setenv("MOE_POINTER_TRANSPORT", dir)
	t.Setenv("MOE_POINTER_ORIGIN", f.origin)
	t.Setenv("MOE_POINTER_CANONICAL", filepath.Join(f.root, project.SubmoduleDir(f.projectID)))
	if stallClone {
		gittest.WriteFile(t, filepath.Join(dir, "clone.stall"), "")
	}
	if stallFetch {
		gittest.WriteFile(t, filepath.Join(dir, "fetch.stall"), "")
	}
	return dir
}

func waitPointerTransport(t *testing.T, dir, phase string) string {
	t.Helper()
	file := filepath.Join(dir, phase+".started")
	until := time.Now().Add(12 * time.Second)
	for time.Now().Before(until) {
		body, err := os.ReadFile(file)
		if err == nil {
			return string(body)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "ship.log"))
	t.Fatalf("real Git transport did not reach %s (%s)\n%s", phase, file, log)
	return ""
}

func tryPointerLease(dir, phase string) error {
	f, err := os.Open(filepath.Join(dir, phase+".lease"))
	if err != nil {
		return err
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func checkPointerLease(t *testing.T, dir, phase string, held bool) {
	t.Helper()
	err := tryPointerLease(dir, phase)
	if held && !errors.Is(err, syscall.EWOULDBLOCK) || !held && err != nil {
		t.Fatalf("%s lease held=%v: %v", phase, held, err)
	}
}

func pointerBumpProcess(t *testing.T, role string, f *pushFixture, mode string, budget time.Duration) *exec.Cmd {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestMergePointerBumpProcess$")
	cmd.Env = append(os.Environ(),
		"GORACE=atexit_sleep_ms=0",
		"MOE_HOME="+f.root,
		"MOE_POINTER_CHILD="+role,
		"MOE_POINTER_RUN="+f.projectID+"/"+f.runID,
		"MOE_POINTER_MODE="+mode,
		"MOE_POINTER_BUDGET="+budget.String(),
	)
	return cmd
}

func TestMergePointerBumpProcess(t *testing.T) {
	root := os.Getenv("MOE_HOME")
	switch os.Getenv("MOE_POINTER_CHILD") {
	case "writer":
		phase := os.Getenv("MOE_POINTER_WRITER_PHASE")
		budget := 120 * time.Millisecond
		if phase != "" {
			budget = 8 * time.Second
		}
		err := repolock.With(root, repolock.Options{Purpose: "other-writer", Budget: budget}, func() error {
			if phase != "" {
				if err := tryPointerLease(os.Getenv("MOE_POINTER_TRANSPORT"), phase); err != nil {
					return fmt.Errorf("transport still holds its lease at repolock handoff: %w", err)
				}
				if path := os.Getenv("MOE_POINTER_CANCELLED_LOCK"); path != "" {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						return fmt.Errorf("Git lock remains at repolock handoff: %s (%v)", path, err)
					}
				}
			}
			fmt.Println("writer acquired repolock")
			return nil
		})
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		os.Exit(0)
	case "ship":
		budget, err := time.ParseDuration(os.Getenv("MOE_POINTER_BUDGET"))
		if err != nil {
			t.Fatal(err)
		}
		mergePointerBudget = budget
		out, err := os.Create(os.Getenv("MOE_POINTER_LOG"))
		if err != nil {
			t.Fatal(err)
		}
		mode := os.Getenv("MOE_POINTER_MODE")
		if mode == "headless" {
			defer withRideMode(rideDynamic)()
		}
		opts := pushRunOptions{Headless: mode == "headless"}
		if canceled := os.Getenv("MOE_POINTER_CANCEL_OBSERVED"); canceled != "" {
			ctx, stop := watchHeadlessShip()
			defer stop()
			opts.shipContext = ctx
			stopObserving := context.AfterFunc(ctx, func() {
				if err := os.WriteFile(canceled, nil, 0o600); err != nil {
					fmt.Fprintln(out, err)
				}
			})
			defer stopObserving()
		}
		code, err := runPushTypedWithOptions("sdlc", []string{os.Getenv("MOE_POINTER_RUN")}, opts, out, out)
		if err != nil {
			t.Error(err)
		}
		if err := out.Close(); err != nil {
			t.Error(err)
		}
		if code != 0 {
			t.Fatalf("ship exit %d", code)
		}
	}
}

type pointerShip struct {
	log     string
	done    chan struct{}
	err     error
	pty     *pty.Pty
	process *os.Process
}

func startPointerShip(t *testing.T, f *pushFixture, dir, mode string, budget time.Duration, terminal bool) *pointerShip {
	t.Helper()
	ship := &pointerShip{log: filepath.Join(dir, "ship.log"), done: make(chan struct{})}
	cmd := pointerBumpProcess(t, "ship", f, mode, budget)
	cmd.Env = append(cmd.Env, "MOE_POINTER_LOG="+ship.log)
	var output bytes.Buffer
	if terminal {
		p, err := pty.Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		ship.pty = p
	} else {
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
	}
	ship.process = cmd.Process
	go func() {
		ship.err = cmd.Wait()
		if ship.err != nil && !terminal {
			ship.err = fmt.Errorf("%w: %s", ship.err, output.String())
		}
		close(ship.done)
	}()
	t.Cleanup(func() {
		for _, phase := range []string{"clone", "fetch", "write", "record"} {
			_ = os.WriteFile(filepath.Join(dir, phase+".release"), nil, 0o600)
		}
		if ship.pty != nil {
			_ = ship.pty.File().Close()
		}
		<-ship.done
	})
	return ship
}

func (ship *pointerShip) finish(t *testing.T) string {
	t.Helper()
	<-ship.done
	body, err := os.ReadFile(ship.log)
	if err != nil {
		t.Fatal(err)
	}
	if ship.err != nil {
		t.Fatalf("ship failed: %v\n%s", ship.err, body)
	}
	return string(body)
}

func verifyPointerWriter(t *testing.T, f *pushFixture, phase string) {
	t.Helper()
	cmd := pointerBumpProcess(t, "writer", f, "", 0)
	cmd.Env = append(cmd.Env, "MOE_POINTER_WRITER_PHASE="+phase)
	out, err := cmd.CombinedOutput()
	if phase != "" {
		if err != nil || !bytes.Contains(out, []byte("writer acquired repolock")) {
			t.Fatalf("other writer failed after bump: %v, %s", err, out)
		}
	} else if err == nil || !bytes.Contains(out, []byte("timed out waiting")) || !bytes.Contains(out, []byte("push-merge")) {
		t.Fatalf("other writer was not excluded by push-merge: %v, %s", err, out)
	}
}

func verifyPointerGitlink(t *testing.T, f *pushFixture, want string) {
	t.Helper()
	path := project.SubmoduleDir(f.projectID)
	for _, args := range [][]string{{"ls-tree", "HEAD", path}, {"ls-files", "--stage", path}} {
		if got := gittest.Output(t, f.root, args...); !strings.Contains(got, want) {
			t.Fatalf("%v: want %s, got %q", args, want, got)
		}
	}
}

func verifyPointerMergeRecord(t *testing.T, f *pushFixture, consent string) {
	t.Helper()
	if f.originHead() != f.tipSHA {
		t.Fatal("origin main did not reach the shipped SHA")
	}
	body := gittest.Output(t, f.root, "log", "--format=%B", "--fixed-strings", "--grep=MoE-Merged: "+f.tipSHA)
	if strings.Count(body, "MoE-Merged: ") != 1 || !strings.Contains(body, "MoE-Consent: "+consent) {
		t.Fatalf("expected one committed merge record with original consent, got %q", body)
	}
}

func verifyPointerRecovery(t *testing.T, f *pushFixture, log, failedOperation string) {
	t.Helper()
	for _, want := range []string{"warning: auto-bump project pointer:", project.SubmoduleDir(f.projectID),
		failedOperation, "moe sync", "merged " + f.projectID + "/" + f.runID} {
		if !strings.Contains(log, want) {
			t.Fatalf("missing %q in ship output:\n%s", want, log)
		}
	}
	if f.reloadRun().Status != run.StatusMerged || pendingRecordExists(f) || sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("merge tail did not settle status, marker, and clone:\n%s", log)
	}
	t.Log(log)
}

func seedPointerSyncOrigin(t *testing.T, f *pushFixture) {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "bureaucracy.git")
	gittest.Run(t, "", "init", "--bare", "-b", "main", remote)
	gittest.Run(t, f.root, "remote", "add", "origin", remote)
	gittest.Run(t, f.root, "push", "-u", "origin", "HEAD:refs/heads/main")
}

func verifyPointerSync(t *testing.T, f *pushFixture) {
	t.Helper()
	before := gittest.HeadSHA(t, f.root)
	stdout, stderr, code := f.runInRoot("sync")
	if code != 0 || !strings.Contains(stdout, "bumped 1 project pointer(s)") {
		t.Fatalf("ordinary moe sync: exit %d\n%s\n%s", code, stdout, stderr)
	}
	verifyPointerGitlink(t, f, f.tipSHA)
	if got := gittest.Output(t, f.root, "log", "--format=%s", before+"..HEAD"); got != "Bump project pointers" {
		t.Fatalf("expected one pointer commit from ordinary sync, got %q", got)
	}
	t.Logf("ordinary moe sync: %s", stdout)
}

func coldPointerMount(t *testing.T, f *pushFixture, keepStore bool) string {
	t.Helper()
	path := project.SubmoduleDir(f.projectID)
	mount := filepath.Join(f.root, path)
	if keepStore {
		gittest.Run(t, f.root, "submodule", "deinit", "--force", "--", path)
		return filepath.Join(f.root, ".git", "modules", path)
	}
	// Use a registration name distinct from the mount path. The old
	// store deliberately stays alongside the new, initially absent one.
	gittest.Run(t, f.root, "submodule", "deinit", "--force", "--", path)
	gittest.Run(t, f.root, "config", "-f", ".gitmodules", "--rename-section", "submodule."+path, "submodule.named/outer")
	gittest.Run(t, f.root, "config", "-f", ".gitmodules", "submodule.named/outer.url", "ssh://pointer-test/outer")
	gittest.Run(t, f.root, "add", ".gitmodules")
	gittest.Run(t, f.root, "commit", "-m", "Configure pointer transport")
	if entries, err := os.ReadDir(mount); err != nil || len(entries) != 0 {
		t.Fatalf("cold mount is not empty: %v, %v", entries, err)
	}
	return filepath.Join(f.root, ".git", "modules", "named", "outer")
}

func seedNestedPointerProject(t *testing.T, f *pushFixture) string {
	t.Helper()
	nested := filepath.Join(t.TempDir(), "inner.git")
	gittest.Run(t, "", "init", "--bare", "-b", "main", nested)
	seed := gittest.InitSeeded(t)
	gittest.Run(t, seed, "push", nested, "HEAD:refs/heads/main")
	parent := filepath.Join(t.TempDir(), "parent")
	gittest.Run(t, "", "clone", f.origin, parent)
	gittest.Run(t, parent, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "named/leaf", nested, "dependency")
	gittest.Run(t, parent, "config", "-f", ".gitmodules", "submodule.named/leaf.url", "ssh://pointer-test/nested")
	gittest.Run(t, parent, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "named/ready", nested, "cached")
	gittest.Run(t, parent, "add", ".gitmodules")
	gittest.Run(t, parent, "commit", "-m", "Register nested module")
	gittest.Run(t, parent, "push", "origin", "main")

	path := project.SubmoduleDir(f.projectID)
	mount := filepath.Join(f.root, path)
	gittest.Run(t, mount, "fetch", "origin")
	gittest.Run(t, mount, "merge", "--ff-only", "origin/main")
	gittest.Run(t, mount, "branch", "keep-local-ref", "HEAD")
	gittest.Run(t, mount, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "cached")
	gittest.Run(t, filepath.Join(mount, "cached"), "branch", "keep-nested-ref", "HEAD")
	gittest.Run(t, f.root, "add", path)
	gittest.Run(t, f.root, "commit", "-m", "Record nested baseline")
	gittest.Run(t, f.clonePath, "fetch", "origin")
	gittest.Run(t, f.clonePath, "rebase", "origin/main")
	f.tipSHA = gittest.HeadSHA(t, f.clonePath)
	t.Setenv("MOE_POINTER_NESTED", nested)
	return gittest.Output(t, nested, "rev-parse", "main")
}

func strandPointerMergeRecord(t *testing.T, f *pushFixture) string {
	t.Helper()
	lift := failMergeRecordCommits(t, f.root)
	defer lift()
	defer withRideMode(rideNone)()
	_, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code == 0 || !strings.Contains(stderr, "commit merge record") {
		t.Fatalf("expected stranded merge record, exit=%d stderr=%s", code, stderr)
	}
	if pending := readPendingRecord(t, f); !strings.Contains(pending.Msg, "MoE-Consent: none") {
		t.Fatalf("pending record has unexpected consent: %q", pending.Msg)
	}
	return "none"
}

func TestHeadlessMergePointerTimeoutAndSync(t *testing.T) {
	for _, tc := range []struct {
		name, phase    string
		resume, nested bool
	}{
		{name: "fresh-warm", phase: "fetch"},
		{name: "resume-warm", phase: "fetch", resume: true},
		{name: "fresh-cold", phase: "clone"},
		{name: "resume-cold", phase: "clone", resume: true},
		{name: "resume-cached-nested", phase: "clone", resume: true, nested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			path := project.SubmoduleDir(f.projectID)
			mount := filepath.Join(f.root, path)
			var nestedTip string
			if tc.nested {
				nestedTip = seedNestedPointerProject(t, f)
			}
			old := gittest.HeadSHA(t, mount)
			dir := pointerTransport(t, f, tc.phase == "clone", tc.phase == "fetch")
			var store string
			if tc.phase == "clone" {
				store = coldPointerMount(t, f, tc.nested)
				if tc.nested {
					store = filepath.Join(store, "modules", "named", "leaf")
				}
			} else {
				gittest.Run(t, mount, "remote", "set-url", "origin", "ssh://pointer-test/outer")
			}
			seedPointerSyncOrigin(t, f)
			consent := "dynamic"
			if tc.resume {
				consent = strandPointerMergeRecord(t, f)
			}

			ship := startPointerShip(t, f, dir, "headless", pointerTestBudget, false)
			started := waitPointerTransport(t, dir, tc.phase)
			wantRepo := mount
			if tc.phase == "clone" {
				wantRepo = f.root
				checkout := mount
				if tc.nested {
					checkout = filepath.Join(mount, "dependency")
					wantRepo = mount
				}
				if _, err := os.Stat(filepath.Join(checkout, ".git")); err != nil {
					t.Fatalf("Git did not leave its real .git clone residue at %s: %v", checkout, err)
				}
				if _, err := os.Stat(filepath.Join(store, "HEAD")); err != nil {
					t.Fatalf("Git did not create %s: %v", store, err)
				}
			}
			if !strings.HasPrefix(started, wantRepo+"\n") || !strings.HasSuffix(started, "\n0\n") {
				t.Fatalf("transport did not run unattended in %s: %q", wantRepo, started)
			}
			checkPointerLease(t, dir, tc.phase, true)
			verifyPointerMergeRecord(t, f, consent)
			verifyPointerWriter(t, f, "")

			verifyPointerWriter(t, f, tc.phase)
			log := ship.finish(t)
			checkPointerLease(t, dir, tc.phase, false)
			operation := "fetch " + path
			if tc.phase == "clone" {
				operation = "submodule update --init --recursive " + path
				if entries, err := os.ReadDir(mount); err != nil || len(entries) != 0 {
					t.Fatalf("interrupted checkout not restored to empty: %v, %v", entries, err)
				}
				if _, err := os.Lstat(store); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("attempt-owned store remains at %s: %v", store, err)
				}
			}
			verifyPointerRecovery(t, f, log, operation)
			if !strings.Contains(log, "timed out after") {
				t.Fatalf("missing deadline diagnosis:\n%s", log)
			}
			verifyPointerGitlink(t, f, old)
			gittest.WriteFile(t, filepath.Join(dir, tc.phase+".release"), "")
			verifyPointerSync(t, f)
			if tc.nested {
				if got := gittest.HeadSHA(t, filepath.Join(mount, "dependency")); got != nestedTip {
					t.Fatalf("nested checkout: got %s, want %s", got, nestedTip)
				}
				if got := gittest.Output(t, mount, "rev-parse", "keep-local-ref"); got != old {
					t.Fatalf("cached outer ref: got %s, want %s", got, old)
				}
				if got := gittest.Output(t, filepath.Join(mount, "cached"), "rev-parse", "keep-nested-ref"); got != nestedTip {
					t.Fatalf("cached nested ref: got %s, want %s", got, nestedTip)
				}
			}
		})
	}
}

func TestHeadlessMergePointerRetainsUncertainModuleStore(t *testing.T) {
	f := newPushFixture(t)
	path := project.SubmoduleDir(f.projectID)
	old := gittest.HeadSHA(t, filepath.Join(f.root, path))
	dir := pointerTransport(t, f, false, false)
	store := coldPointerMount(t, f, false)
	retained := t.TempDir()
	sentinel := filepath.Join(retained, "existing-bytes")
	gittest.WriteFile(t, sentinel, "keep\n")
	if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(retained, store); err != nil {
		t.Fatal(err)
	}

	ship := startPointerShip(t, f, dir, "headless", pointerTestBudget, false)
	log := ship.finish(t)
	verifyPointerRecovery(t, f, log, "directory "+store+" resolves to "+retained)
	verifyPointerMergeRecord(t, f, "dynamic")
	verifyPointerGitlink(t, f, old)
	if destination, err := os.Readlink(store); err != nil || destination != retained {
		t.Fatalf("uncertain store changed: %s, %v", destination, err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep\n" {
		t.Fatalf("uncertain store data changed: %q, %v", data, err)
	}
}

func TestHeadlessMergePointerHangupSettlesBeforeUnlock(t *testing.T) {
	f := newPushFixture(t)
	mount := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	old := gittest.HeadSHA(t, mount)
	dir := pointerTransport(t, f, false, true)
	gittest.Run(t, mount, "remote", "set-url", "origin", "ssh://pointer-test/outer")
	ship := startPointerShip(t, f, dir, "headless", 20*time.Second, true)
	waitPointerTransport(t, dir, "fetch")
	checkPointerLease(t, dir, "fetch", true)
	verifyPointerWriter(t, f, "")
	if err := ship.pty.File().Close(); err != nil {
		t.Fatal(err)
	}
	verifyPointerWriter(t, f, "fetch")
	log := ship.finish(t)
	verifyPointerRecovery(t, f, log, "context canceled")
	checkPointerLease(t, dir, "fetch", false)
	gittest.WriteFile(t, filepath.Join(dir, "fetch.release"), "")
	if _, err := os.Stat(filepath.Join(dir, "fetch.released")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled transport continued after hangup: %v", err)
	}
	verifyPointerGitlink(t, f, old)
	if got := gittest.HeadSHA(t, mount); got != old {
		t.Fatalf("hangup changed checkout to %s", got)
	}
}

func TestMergePointerSharedBudgetAndForeground(t *testing.T) {
	t.Run("remaining-budget", func(t *testing.T) {
		f := newPushFixture(t)
		dir := pointerTransport(t, f, true, true)
		coldPointerMount(t, f, false)
		ship := startPointerShip(t, f, dir, "headless", pointerTestBudget, false)
		waitPointerTransport(t, dir, "clone")
		time.Sleep(1700 * time.Millisecond)
		gittest.WriteFile(t, filepath.Join(dir, "clone.release"), "")
		waitPointerTransport(t, dir, "fetch")
		log := ship.finish(t)
		verifyPointerRecovery(t, f, log, "fetch "+project.SubmoduleDir(f.projectID))
		match := regexp.MustCompile("timed out after ([^ :()\\n]+)").FindStringSubmatch(log)
		if len(match) != 2 {
			t.Fatalf("fetch timeout missing from %s", log)
		}
		remaining, err := time.ParseDuration(match[1])
		if err != nil || remaining >= 2*time.Second {
			t.Fatalf("fetch got a fresh budget after clone: %q", match[1])
		}
		checkPointerLease(t, dir, "fetch", false)
	})
	t.Run("foreground", func(t *testing.T) {
		f := newPushFixture(t)
		dir := pointerTransport(t, f, false, true)
		mount := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
		gittest.Run(t, mount, "remote", "set-url", "origin", "ssh://pointer-test/outer")
		t.Setenv("GIT_TERMINAL_PROMPT", "1")
		ship := startPointerShip(t, f, dir, "foreground", 50*time.Millisecond, false)
		if got := waitPointerTransport(t, dir, "fetch"); !strings.HasSuffix(got, "\n1\n") {
			t.Fatalf("foreground credential settings overridden: %q", got)
		}
		time.Sleep(200 * time.Millisecond)
		checkPointerLease(t, dir, "fetch", true)
		gittest.WriteFile(t, filepath.Join(dir, "fetch.release"), "")
		log := ship.finish(t)
		if strings.Contains(log, "warning: auto-bump") || !strings.Contains(log, "bumped 1 project pointer(s)") {
			t.Fatalf("foreground bump did not finish:\n%s", log)
		}
		verifyPointerGitlink(t, f, f.tipSHA)
		t.Log(log)
	})
	t.Run("successful-cold", func(t *testing.T) {
		f := newPushFixture(t)
		dir := pointerTransport(t, f, false, false)
		coldPointerMount(t, f, false)
		ship := startPointerShip(t, f, dir, "headless", pointerTestBudget, false)
		log := ship.finish(t)
		if strings.Contains(log, "warning: auto-bump") || !strings.Contains(log, "bumped 1 project pointer(s)") {
			t.Fatalf("cold headless bump failed:\n%s", log)
		}
		verifyPointerGitlink(t, f, f.tipSHA)
		verifyPointerMergeRecord(t, f, "dynamic")
		path := project.SubmoduleDir(f.projectID)
		if got := gittest.Output(t, f.root, "show", "--format=", "--name-only", "HEAD"); got != path {
			t.Fatalf("bump commit touched paths other than %s: %q", path, got)
		}
		if got := gittest.Output(t, f.root, "log", "-1", "--format=%B"); !strings.Contains(got, "MoE-Consent: dynamic") {
			t.Fatalf("bump missing current consent: %q", got)
		}
		if got := gittest.Output(t, filepath.Join(f.root, path), "branch", "--show-current"); got != "main" {
			t.Fatalf("bump left checkout on %q", got)
		}
		t.Log(log)
	})
}

func TestMergePointerTransportErrorsUnwrapDeadline(t *testing.T) {
	for _, phase := range []string{"clone", "fetch"} {
		t.Run(phase, func(t *testing.T) {
			f := newPushFixture(t)
			path := project.SubmoduleDir(f.projectID)
			dir := pointerTransport(t, f, phase == "clone", phase == "fetch")
			if phase == "clone" {
				coldPointerMount(t, f, false)
			} else {
				gittest.Run(t, filepath.Join(f.root, path), "remote", "set-url", "origin", "ssh://pointer-test/outer")
			}
			var cleanup project.MaterializeCleanup
			err := repolock.With(f.root, repolock.Options{Purpose: "test-pointer-error"}, func() error {
				ctx, cancel := context.WithTimeout(t.Context(), 800*time.Millisecond)
				defer cancel()
				return sync.BumpOne(ctx, f.root, f.projectID, "", io.Discard, &cleanup)
			})
			if cleanupErr := cleanup.Remove(); cleanupErr != nil {
				t.Fatal(cleanupErr)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline identity lost: %v", err)
			}
			if _, ok := errors.AsType[*project.SubmoduleInitError](err); ok != (phase == "clone") {
				t.Fatalf("unexpected init error wrapping: %v", err)
			}
			waitPointerTransport(t, dir, phase)
			// Git's pipes can close before the dying transport releases
			// its lease. The ship tests check the repolock handoff separately.
			deadline := time.Now().Add(time.Second)
			for err := tryPointerLease(dir, phase); err != nil; err = tryPointerLease(dir, phase) {
				if !errors.Is(err, syscall.EWOULDBLOCK) || !time.Now().Before(deadline) {
					t.Fatalf("%s transport did not release its lease: %v", phase, err)
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Log(err)
		})
	}
}

// A smudge filter pauses checkout with index.lock held. A prepared
// reference-transaction hook pauses fetch after Git has locked its ref.
func gatePointerWrite(t *testing.T, dir, checkout string, cold bool) {
	t.Helper()
	path := filepath.Join(dir, "reference-transaction")
	script := `#!/bin/sh
set -e
dir="$MOE_POINTER_TRANSPORT"
if [ "$#" -gt 0 ] && [ "$1" != prepared ]; then exit 0; fi
# The ship's review pins land in refs/moe/ before the pointer transfer;
# only the transfer's own writes are gated.
if [ "$#" -gt 0 ]; then
  refs=$(cat)
  if [ -n "$refs" ] && ! printf '%s\n' "$refs" | grep -qv ' refs/moe/'; then exit 0; fi
fi
if [ -n "$MOE_POINTER_WAIT_PACKED_REFS" ] && [ ! -s "$MOE_POINTER_WAIT_PACKED_REFS" ]; then exit 0; fi
if [ ! -f "$dir/write.release" ]; then
  exec 9>"$dir/write.lease"
  flock -n 9
  printf '%s\n' "$PWD" >"$dir/write.tmp"
  mv "$dir/write.tmp" "$dir/write.started"
  until [ -f "$dir/write.release" ]; do sleep 0.02; done
fi
if [ "$#" -eq 0 ]; then exec cat; fi
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if cold {
		gittest.Run(t, checkout, "config", "filter.pointer-lock.smudge", strconv.Quote(path))
	} else {
		gittest.Run(t, checkout, "config", "core.hooksPath", dir)
	}
}

func seedPointerCheckoutFilter(t *testing.T, f *pushFixture, mount, checkout string) {
	t.Helper()
	gittest.WriteFile(t, filepath.Join(checkout, ".gitattributes"), "zz-lock-probe filter=pointer-lock\n")
	gittest.WriteFile(t, filepath.Join(checkout, "aa-first"), "already checked out\n")
	gittest.WriteFile(t, filepath.Join(checkout, "zz-lock-probe"), "filtered contents\n")
	gittest.Commit(t, checkout, "Register probe filter")
	if checkout != mount {
		gittest.Run(t, checkout, "push", "origin", "HEAD:main")
		gittest.Commit(t, mount, "Record cached dependency probe")
	}
	gittest.Run(t, mount, "push", "origin", "HEAD:main")
	gittest.Commit(t, f.root, "Record filter baseline")
	gittest.Run(t, f.clonePath, "fetch", "origin")
	gittest.Run(t, f.clonePath, "rebase", "origin/main")
	f.tipSHA = gittest.HeadSHA(t, f.clonePath)
}

func seedRecursivePointerFetch(t *testing.T, f *pushFixture, mount, nested string) string {
	t.Helper()
	origin := gittest.Output(t, nested, "remote", "get-url", "origin")
	writer := t.TempDir()
	gittest.Run(t, "", "clone", origin, writer)
	tip := gittest.WriteAndCommit(t, writer, "new-nested-file", "nested commit\n", "Advance nested origin")
	gittest.Run(t, writer, "push", "origin", "HEAD:main")
	gittest.Run(t, f.clonePath, "update-index", "--cacheinfo", "160000", tip, "cached")
	gittest.Run(t, f.clonePath, "commit", "-m", "Advance nested gitlink")
	f.tipSHA = gittest.HeadSHA(t, f.clonePath)
	gittest.Run(t, mount, "config", "fetch.recurseSubmodules", "true")
	return tip
}

func TestHeadlessMergePointerLocalWriteAndSync(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		cold, nested, embedded, resume, hangup bool
	}{
		{name: "fresh-warm"},
		{name: "resume-warm-nested", nested: true, resume: true},
		{name: "fresh-warm-embedded", nested: true, embedded: true},
		{name: "fresh-cached", cold: true, hangup: true},
		{name: "resume-cached-nested", cold: true, nested: true, resume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			path := project.SubmoduleDir(f.projectID)
			mount := filepath.Join(f.root, path)
			checkout := mount
			if tc.nested {
				seedNestedPointerProject(t, f)
				checkout = filepath.Join(mount, "cached")
				if tc.embedded {
					store := gittest.Output(t, checkout, "rev-parse", "--absolute-git-dir")
					gittest.Run(t, checkout, "config", "--unset", "core.worktree")
					embedded := filepath.Join(checkout, ".git")
					if err := os.Remove(embedded); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(store, embedded); err != nil {
						t.Fatal(err)
					}
				}
			}
			dir := pointerTransport(t, f, false, false)
			var nestedTip string
			if tc.cold {
				seedPointerCheckoutFilter(t, f, mount, checkout)
			} else if tc.nested {
				nestedTip = seedRecursivePointerFetch(t, f, mount, checkout)
			}
			store := gittest.Output(t, checkout, "rev-parse", "--absolute-git-dir")
			old := gittest.HeadSHA(t, mount)
			local := gittest.HeadSHA(t, checkout)
			gittest.Run(t, checkout, "branch", "preserved-local", local)
			// This lock was not made by the transfer and does not obstruct its
			// ref updates. Leave its bytes in place through the sync retry.
			foreignLock := filepath.Join(store, "refs", "heads", "unknown-owner.lock")
			gittest.WriteFile(t, foreignLock, "preserve existing lock\n")
			gatePointerWrite(t, dir, checkout, tc.cold)
			liveLock := filepath.Join(store, "refs", "remotes", "origin", "main.lock")
			if tc.cold {
				liveLock = filepath.Join(store, "index.lock")
				coldPointerMount(t, f, true)
			}
			seedPointerSyncOrigin(t, f)
			consent := "dynamic"
			if tc.resume {
				consent = strandPointerMergeRecord(t, f)
			}
			budget := pointerTestBudget
			if tc.hangup {
				budget = 20 * time.Second
			}
			ship := startPointerShip(t, f, dir, "headless", budget, tc.hangup)
			waitPointerTransport(t, dir, "write")
			if info, err := os.Stat(liveLock); err != nil || !info.Mode().IsRegular() {
				t.Fatalf("Git did not hold its expected lock %s: %v", liveLock, err)
			}
			if tc.cold {
				if _, err := os.Stat(filepath.Join(checkout, "aa-first")); err != nil {
					t.Fatalf("Git had not started writing ordinary checkout files: %v", err)
				}
			}
			// These appear after inventory. The symlink has uncertain
			// provenance, and the bureaucracy's refs are outside the
			// submodule transfer's write scope.
			uncertainLock := filepath.Join(store, "refs", "heads", "uncertain.lock")
			if err := os.Symlink(foreignLock, uncertainLock); err != nil {
				t.Fatal(err)
			}
			journalLock := filepath.Join(f.root, ".git", "refs", "heads", "other-writer.lock")
			gittest.WriteFile(t, journalLock, "another writer\n")
			checkPointerLease(t, dir, "write", true)
			verifyPointerMergeRecord(t, f, consent)
			verifyPointerWriter(t, f, "")
			failure := "timed out after"
			if tc.hangup {
				if err := ship.pty.File().Close(); err != nil {
					t.Fatal(err)
				}
				failure = "context canceled"
			}
			t.Setenv("MOE_POINTER_CANCELLED_LOCK", liveLock)
			verifyPointerWriter(t, f, "write")
			log := ship.finish(t)
			verifyPointerRecovery(t, f, log, failure)
			if !strings.Contains(log, "retain Git lock "+uncertainLock) {
				t.Fatalf("ship did not name lock of uncertain type:\n%s", log)
			}
			if _, err := os.Lstat(liveLock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("interrupted Git lock remains at %s: %v", liveLock, err)
			}
			if tc.cold {
				if entries, err := os.ReadDir(mount); err != nil || len(entries) != 0 {
					t.Fatalf("cached mount was not restored: %v, %v", entries, err)
				}
			}
			verifyPointerGitlink(t, f, old)
			gittest.WriteFile(t, filepath.Join(dir, "write.release"), "")
			verifyPointerSync(t, f)
			if nestedTip != "" {
				if got := gittest.Output(t, checkout, "rev-parse", "refs/remotes/origin/main"); got != nestedTip {
					t.Fatalf("nested fetch did not retry: origin/main is %s, want %s", got, nestedTip)
				}
			}
			if got, err := os.Readlink(uncertainLock); err != nil || got != foreignLock {
				t.Fatalf("uncertain lock changed: %q, %v", got, err)
			}
			if body, err := os.ReadFile(journalLock); err != nil || string(body) != "another writer\n" {
				t.Fatalf("unrelated journal lock changed: %q, %v", body, err)
			}
			if got := gittest.Output(t, checkout, "rev-parse", "refs/heads/preserved-local"); got != local {
				t.Fatalf("cached local ref is %s, want %s", got, local)
			}
			if body, err := os.ReadFile(foreignLock); err != nil || string(body) != "preserve existing lock\n" {
				t.Fatalf("pre-existing lock changed: %q, %v", body, err)
			}
		})
	}
}

func TestHeadlessMergePointerPackedPruneAndSync(t *testing.T) {
	for _, name := range []string{"fresh", "resume", "pre-existing"} {
		t.Run(name, func(t *testing.T) {
			f := newPushFixture(t)
			mount := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
			old := gittest.HeadSHA(t, mount)
			gittest.Run(t, f.clonePath, "push", f.origin, f.branch)
			staleRef := "refs/remotes/origin/" + f.branch
			gittest.Run(t, mount, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
			gittest.Run(t, mount, "fetch", "origin", "refs/heads/"+f.branch+":"+staleRef)
			gittest.Run(t, mount, "branch", "preserved-local", old)
			gittest.Run(t, mount, "pack-refs", "--all")
			gittest.Run(t, mount, "config", "fetch.prune", "true")
			store := gittest.Output(t, mount, "rev-parse", "--absolute-git-dir")
			packed := filepath.Join(store, "packed-refs")
			before, err := os.ReadFile(packed)
			if err != nil || !bytes.Contains(before, []byte(staleRef+"\n")) {
				t.Fatalf("packing did not preserve the tracking ref for the branch the merge will delete: %q, %v", before, err)
			}
			temp := packed + ".new"
			consent := "dynamic"
			seedPointerSyncOrigin(t, f)
			if name == "resume" {
				consent = strandPointerMergeRecord(t, f)
			}
			dir := pointerTransport(t, f, false, false)
			pruneFailure := "timed out after"
			if name == "pre-existing" {
				gittest.WriteFile(t, temp, "pre-existing temporary file\n")
				pruneFailure = "File exists"
			} else {
				t.Setenv("MOE_POINTER_WAIT_PACKED_REFS", temp)
				gatePointerWrite(t, dir, mount, false)
			}
			journalTemp := filepath.Join(f.root, ".git", "packed-refs.new")
			ship := startPointerShip(t, f, dir, "headless", pointerTestBudget, false)
			if name != "pre-existing" {
				waitPointerTransport(t, dir, "write")
				if body, err := os.ReadFile(temp); err != nil || len(body) == 0 {
					t.Fatalf("Git did not stage a packed-refs replacement: %q, %v", body, err)
				}
				gittest.WriteFile(t, journalTemp, "outside the project store\n")
				checkPointerLease(t, dir, "write", true)
				verifyPointerMergeRecord(t, f, consent)
				verifyPointerWriter(t, f, "")
				t.Setenv("MOE_POINTER_CANCELLED_LOCK", temp)
				verifyPointerWriter(t, f, "write")
			}
			log := ship.finish(t)
			verifyPointerRecovery(t, f, log, pruneFailure)
			verifyPointerMergeRecord(t, f, consent)
			verifyPointerGitlink(t, f, old)
			if body, err := os.ReadFile(packed); err != nil || !bytes.Equal(body, before) {
				t.Fatalf("the live packed-refs changed during the failed prune: %q, %v", body, err)
			}
			if name == "pre-existing" {
				for _, want := range []string{temp, "Confirm Git is idle", "set the file aside if confirmed stale", "retry moe sync"} {
					if !strings.Contains(log, want) {
						t.Fatalf("missing manual recovery detail %q in:\n%s", want, log)
					}
				}
				if body, err := os.ReadFile(temp); err != nil || string(body) != "pre-existing temporary file\n" {
					t.Fatalf("the pre-existing file changed: %q, %v", body, err)
				}
				if err := os.Rename(temp, temp+".saved"); err != nil {
					t.Fatal(err)
				}
			} else {
				if body, err := os.ReadFile(journalTemp); err != nil || string(body) != "outside the project store\n" {
					t.Fatalf("the superproject's file changed: %q, %v", body, err)
				}
				gittest.WriteFile(t, filepath.Join(dir, "write.release"), "")
			}
			verifyPointerSync(t, f)
			if git.HasRef(mount, staleRef) {
				t.Fatalf("the retry did not prune %s", staleRef)
			}
			if got := gittest.Output(t, mount, "rev-parse", "refs/heads/preserved-local"); got != old {
				t.Fatalf("retry changed the preserved ref: got %s, want %s", got, old)
			}
		})
	}
}

func TestHeadlessMergePointerCanceledBeforeBump(t *testing.T) {
	for _, name := range []string{"fresh", "resume"} {
		t.Run(name, func(t *testing.T) {
			f := newPushFixture(t)
			mount := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
			old := gittest.HeadSHA(t, mount)
			dir := pointerTransport(t, f, false, true)
			gittest.Run(t, mount, "remote", "set-url", "origin", "ssh://pointer-test/outer")
			seedPointerSyncOrigin(t, f)
			consent := "dynamic"
			if name == "resume" {
				consent = strandPointerMergeRecord(t, f)
			}
			writeExecutable(t, filepath.Join(f.root, ".git", "hooks", "pre-commit"), `#!/bin/sh
set -e
dir="$MOE_POINTER_TRANSPORT"
exec 9>"$dir/record.lease"
flock -n 9
touch "$dir/record.started"
until [ -f "$dir/record.release" ]; do sleep 0.02; done
`)
			t.Setenv("MOE_POINTER_CANCEL_OBSERVED", filepath.Join(dir, "interrupt.started"))
			ship := startPointerShip(t, f, dir, "headless", 20*time.Second, false)
			waitPointerTransport(t, dir, "record")
			verifyPointerWriter(t, f, "")
			if err := ship.process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			waitPointerTransport(t, dir, "interrupt")
			gittest.WriteFile(t, filepath.Join(dir, "record.release"), "")
			verifyPointerWriter(t, f, "record")
			log := ship.finish(t)
			verifyPointerRecovery(t, f, log, "context canceled")
			verifyPointerMergeRecord(t, f, consent)
			verifyPointerGitlink(t, f, old)
			if _, err := os.Lstat(filepath.Join(dir, "fetch.started")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("canonical fetch started after ship cancellation: %v", err)
			}
			gittest.WriteFile(t, filepath.Join(dir, "fetch.release"), "")
			verifyPointerSync(t, f)
		})
	}
}
