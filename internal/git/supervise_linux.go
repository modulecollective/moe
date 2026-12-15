//go:build linux

package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// transferSupervisorArg re-enters this binary as the supervisor of one
// headless Git invocation. The supervisor runs no other work, so its
// wait loops cannot take a status that belongs to another CLI child.
const transferSupervisorArg = "__moe_git_transfer_supervisor_v1"

func init() {
	if len(os.Args) == 2 && os.Args[1] == transferSupervisorArg {
		os.Exit(superviseTransfer())
	}
}

// transferConfig is the Git invocation the owner prepared. Env is the
// complete child environment, so credential variables never reach argv.
type transferConfig struct {
	Path        string   `json:"path"`
	Args        []string `json:"args"`
	Dir         string   `json:"dir"`
	Env         []string `json:"env"`
	SettleGroup bool     `json:"settle_group,omitempty"`
}

// transferResult tells the owner whether the supervisor's exit status is
// Git's. Error carries a supervisor failure before or instead of Git.
type transferResult struct {
	Started bool   `json:"started"`
	Error   string `json:"error,omitempty"`
}

// headlessUnsettledError means the owner has no proof that the Git group
// stopped. A start failure before Git could run is an ordinary error.
type headlessUnsettledError struct{ error }

func (e *headlessUnsettledError) Unwrap() error { return e.error }

// runHeadless runs a prepared headless Git command under a private child
// subreaper. Completion includes exit of Git's whole process group once
// cancellation has signalled it: a helper still exiting from the group kill
// (a hook holding a flock, say) is reaped before this returns, so a caller
// that releases a lock after Git returns cannot hand the clone to a new
// owner while the helper still holds its locks. Only cmd's description is
// used: path, argv, directory, environment and stdio. Index isolation
// also settles the group on ordinary exit before publishing the index.
//
// The supervisor runs in its own session, so neither the caller's terminal
// nor Git's group kill reaches it. Escaped helpers (a daemon that left the
// group) are not awaited; WaitDelay still bounds a pipe one of them holds.
func runHeadless(ctx context.Context, cmd *exec.Cmd, settleGroup bool) error {
	if cmd.Err != nil {
		return cmd.Err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	configR, configW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer configR.Close()
	defer configW.Close()
	controlR, controlW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer controlR.Close()
	defer controlW.Close()
	resultR, resultW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer resultR.Close()
	defer resultW.Close()

	// /proc/self/exe still names this image if the binary was replaced
	// while a ship was running.
	sup := exec.Command("/proc/self/exe", transferSupervisorArg)
	sup.ExtraFiles = []*os.File{configR, controlR, resultW}
	sup.Stdin, sup.Stdout, sup.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
	sup.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	sup.WaitDelay = waitDelay
	if err := sup.Start(); err != nil {
		return fmt.Errorf("start git supervisor: %w", err)
	}
	configR.Close()
	controlR.Close()
	resultW.Close()

	config := transferConfig{Path: cmd.Path, Args: cmd.Args, Dir: cmd.Dir, Env: cmd.Environ(), SettleGroup: settleGroup}
	configErr := json.NewEncoder(configW).Encode(config)
	configW.Close()
	var cancelled sync.WaitGroup
	cancelled.Add(1)
	stop := context.AfterFunc(ctx, func() {
		defer cancelled.Done()
		_, _ = controlW.Write([]byte{'c'})
	})
	results := make(chan []byte, 1)
	go func() {
		raw, _ := io.ReadAll(io.LimitReader(resultR, 1<<16))
		results <- raw
	}()
	waitErr := sup.Wait()
	if !stop() {
		cancelled.Wait()
	}
	raw := <-results

	var result transferResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return &headlessUnsettledError{fmt.Errorf("git supervisor ended without a result: %w", errors.Join(err, configErr, waitErr))}
	}
	if result.Error != "" {
		err := errors.New(result.Error)
		if result.Started {
			return &headlessUnsettledError{err}
		}
		return err
	}
	if !result.Started {
		return &headlessUnsettledError{errors.New("git supervisor reported no command outcome")}
	}
	// The supervisor mirrors Git's wait status, so waitErr is Git's.
	return waitErr
}

// superviseTransfer is the supervisor process. fd 3 carries the config,
// fd 4 a single cancel byte, fd 5 the result. Stdio passes through to Git.
func superviseTransfer() int {
	config := os.NewFile(3, "git-config")
	control := os.NewFile(4, "git-control")
	result := os.NewFile(5, "git-result")
	for _, f := range []*os.File{config, control, result} {
		syscall.CloseOnExec(int(f.Fd()))
	}
	report := func(r transferResult) {
		_ = json.NewEncoder(result).Encode(r)
		result.Close()
	}
	var started bool
	fail := func(format string, args ...any) int {
		report(transferResult{Started: started, Error: fmt.Sprintf("git supervisor: "+format, args...)})
		return 1
	}
	var cfg transferConfig
	decoder := json.NewDecoder(io.LimitReader(config, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return fail("read config: %v", err)
	}
	config.Close()
	if cfg.Path == "" || len(cfg.Args) == 0 {
		return fail("empty command")
	}
	// PR_SET_CHILD_SUBREAPER: Git's descendants are adopted here when their
	// parent exits, so the group stays waitable after its leader is reaped.
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, 36, 1, 0, 0, 0, 0); errno != 0 {
		return fail("subreaper: %v", errno)
	}

	// mu orders cancellation against launch and against the leader's reap.
	// Before launch a cancel prevents Git from starting; after the leader is
	// reaped its PGID may be recycled, so a cancel no longer signals it.
	var mu sync.Mutex
	var cancelled, reaped bool
	pgid := 0
	go func() {
		var b [1]byte
		// EOF means the owner went away without cancelling. Git keeps the
		// outcome it would have had without a supervisor.
		if n, _ := control.Read(b[:]); n == 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		cancelled = true
		if started && !reaped {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	}()

	mu.Lock()
	if cancelled {
		mu.Unlock()
		return fail("cancelled before git started")
	}
	pid, err := syscall.ForkExec(cfg.Path, cfg.Args, &syscall.ProcAttr{
		Dir:   cfg.Dir,
		Env:   cfg.Env,
		Files: []uintptr{0, 1, 2},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		mu.Unlock()
		return fail("%v", &exec.Error{Name: cfg.Args[0], Err: err})
	}
	started, pgid = true, pid
	mu.Unlock()

	// Observe the leader's exit without reaping it, so the PGID stays
	// allocated while a concurrent cancel may still signal the group.
	if err := waitExited(pid); err != nil {
		return fail("wait for git: %v", err)
	}
	mu.Lock()
	reaped = true
	groupKilled := cancelled || cfg.SettleGroup
	var groupErr error
	if cfg.SettleGroup {
		groupErr = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	mu.Unlock()
	var status syscall.WaitStatus
	for {
		_, err := syscall.Wait4(pid, &status, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return fail("reap git: %v", err)
		}
		break
	}
	if groupErr != nil && !errors.Is(groupErr, syscall.ESRCH) {
		return fail("stop git process group: %v", groupErr)
	}
	if groupKilled {
		// The group kill reached every member. Each one still exiting was
		// adopted here when its parent died; wait until none remain.
		for {
			_, err := syscall.Wait4(-pgid, nil, 0, nil)
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.ECHILD) {
				break
			}
			if err != nil {
				return fail("reap git process group: %v", err)
			}
		}
	}
	report(transferResult{Started: true})
	return mirrorStatus(status)
}

// waitExited blocks until pid has exited, leaving it unreaped (WNOWAIT).
func waitExited(pid int) error {
	const (
		pPID    = 1
		wExited = 0x4
		wNoWait = 0x1000000
	)
	var info [128]byte
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), wExited|wNoWait, 0, 0)
		switch errno {
		case 0:
			return nil
		case syscall.EINTR:
			continue
		default:
			return errno
		}
	}
}

// mirrorStatus ends the supervisor with Git's wait status, so the owner's
// *exec.ExitError reads as Git's own. Signals the Go runtime terminates on
// are re-raised. Any other signal, or one this process inherited as
// ignored, maps to the shell's 128+n.
func mirrorStatus(status syscall.WaitStatus) int {
	if !status.Signaled() {
		return status.ExitStatus()
	}
	sig := status.Signal()
	switch sig {
	case syscall.SIGKILL, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP:
		_ = syscall.Kill(os.Getpid(), sig)
		time.Sleep(time.Second)
	}
	return 128 + int(sig)
}
