//go:build unix

package serve

import (
	"errors"
	"os/exec"
	"syscall"
)

func observedExitCode(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		if status, ok := e.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
	}
	if e, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err); ok && e.ExitCode() >= 0 && e.ExitCode() <= 255 {
		return e.ExitCode()
	}
	return 255
}
