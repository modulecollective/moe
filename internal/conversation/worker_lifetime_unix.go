//go:build unix

package conversation

import (
	"os"
	"syscall"
)

// ProcessWorker makes this bounded child its own process-group leader; native
// tools inherit the group. EOF proves the owner's pipe is gone, so retire the
// entire group, including a quiet native descendant, without a PID-age guess.
func retireWorkerGroup() {
	if syscall.Getpgrp() == os.Getpid() {
		_ = syscall.Kill(-os.Getpid(), syscall.SIGKILL)
	}
}
