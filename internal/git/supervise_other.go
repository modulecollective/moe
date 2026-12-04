//go:build !linux

package git

import (
	"context"
	"os/exec"
)

// runHeadless keeps the group kill procgroup.Detach installed. Waiting for
// the group's other members needs Linux's child subreaper.
func runHeadless(_ context.Context, cmd *exec.Cmd) error {
	return cmd.Run()
}
