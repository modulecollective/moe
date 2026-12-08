//go:build unix

package agenttest

import (
	"syscall"
	"time"
)

// ProcessGoneWithin polls kill(pid, 0) until it reports ESRCH (no such
// process) or the deadline passes.
func ProcessGoneWithin(pid int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
