//go:build !unix

package serve

import "errors"

func observedExitCode(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err); ok && e.ExitCode() >= 0 && e.ExitCode() <= 255 {
		return e.ExitCode()
	}
	return 255
}
