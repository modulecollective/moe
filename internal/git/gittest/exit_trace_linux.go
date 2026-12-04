//go:build linux

package gittest

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ExitTracer holds one process at its ptrace exit event, after a fatal
// signal has been delivered but before the kernel closes its files or
// reports it to its parent. A Git helper held there still owns its flocks,
// which forces the "leader reaped, helper still exiting" ordering.
type ExitTracer struct {
	pid      int
	stopped  chan exitStop
	release  chan struct{}
	done     chan error
	once     sync.Once
	released error
}

type exitStop struct {
	status syscall.WaitStatus
	err    error
}

const (
	ptraceSeize      = 0x4206
	ptraceOTraceExit = 0x40
	ptraceEventExit  = 6
	ptraceEventStop  = 128
)

// TraceExit seizes pid, which must be a descendant of the test process or
// otherwise traceable. The tracee keeps running until it exits; Release
// lets it finish exiting and runs at cleanup if the test did not call it.
func TraceExit(t *testing.T, pid int) *ExitTracer {
	t.Helper()
	x := &ExitTracer{pid: pid, stopped: make(chan exitStop, 1), release: make(chan struct{}), done: make(chan error, 1)}
	seized := make(chan error, 1)
	go x.trace(seized)
	if err := <-seized; err != nil {
		t.Fatalf("ptrace seize %d: %v", pid, err)
	}
	t.Cleanup(func() {
		if err := x.Release(); err != nil {
			t.Errorf("release traced helper %d: %v", pid, err)
		}
	})
	return x
}

// The tracer thread is never unlocked: if this goroutine ends early, the
// thread exits and the kernel detaches any tracee still held.
func (x *ExitTracer) trace(seized chan<- error) {
	runtime.LockOSThread()
	if _, _, errno := syscall.Syscall6(syscall.SYS_PTRACE, ptraceSeize, uintptr(x.pid), 0, ptraceOTraceExit, 0, 0); errno != 0 {
		seized <- errno
		return
	}
	seized <- nil
	deadline := time.Now().Add(60 * time.Second)
	for {
		select {
		case <-x.release:
			// Released before the exit event: detaching needs a stop, and the
			// thread's exit detaches a running tracee anyway.
			x.stopped <- exitStop{err: errors.New("released before the exit event")}
			x.done <- nil
			return
		default:
		}
		var ws syscall.WaitStatus
		wpid, err := syscall.Wait4(x.pid, &ws, syscall.WALL|syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			x.stopped <- exitStop{err: fmt.Errorf("wait for tracee: %w", err)}
			<-x.release
			x.done <- nil
			return
		}
		if wpid == 0 {
			if time.Now().After(deadline) {
				x.stopped <- exitStop{err: errors.New("tracee did not reach its exit event")}
				<-x.release
				x.done <- nil
				return
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if ws.Exited() || ws.Signaled() {
			x.stopped <- exitStop{err: fmt.Errorf("tracee exited without an exit event: %v", ws)}
			<-x.release
			x.done <- nil
			return
		}
		if !ws.Stopped() {
			continue
		}
		switch ws.TrapCause() {
		case ptraceEventExit:
			msg, err := syscall.PtraceGetEventMsg(x.pid)
			x.stopped <- exitStop{status: syscall.WaitStatus(msg), err: err}
			<-x.release
			x.done <- syscall.PtraceDetach(x.pid)
			return
		case ptraceEventStop:
			_ = syscall.PtraceCont(x.pid, 0)
		default:
			// Signal-delivery stop: deliver the signal unchanged.
			_ = syscall.PtraceCont(x.pid, int(ws.StopSignal()))
		}
	}
}

// WaitStopped returns the tracee's exit status once it is held at its exit
// event, or an error if it is not there within timeout.
func (x *ExitTracer) WaitStopped(timeout time.Duration) (syscall.WaitStatus, error) {
	select {
	case s := <-x.stopped:
		x.stopped <- s
		return s.status, s.err
	case <-time.After(timeout):
		return 0, fmt.Errorf("tracee %d not at its exit event after %s", x.pid, timeout)
	}
}

// Release lets a held tracee finish exiting. It is idempotent.
func (x *ExitTracer) Release() error {
	x.once.Do(func() {
		close(x.release)
		select {
		case x.released = <-x.done:
		case <-time.After(10 * time.Second):
			x.released = errors.New("tracer did not detach")
		}
	})
	return x.released
}

// ProcessGroup reads pid's process group from /proc.
func ProcessGroup(pid int) (int, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	// The command name may contain spaces; fields resume after its ')'.
	end := strings.LastIndexByte(string(raw), ')')
	fields := strings.Fields(string(raw)[end+1:])
	if end < 0 || len(fields) < 3 {
		return 0, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	return strconv.Atoi(fields[2])
}

// WaitGone waits until pid no longer exists, zombie included: its parent
// has reaped it.
func WaitGone(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("process %d still exists after %s", pid, timeout)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
