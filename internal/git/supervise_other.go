//go:build !linux

package git

import (
	"context"
	"io"
	"os/exec"
)

// runHeadless keeps the group kill procgroup.Detach installed. Waiting for
// the group's other members needs Linux's child subreaper.
func runHeadless(_ context.Context, cmd *exec.Cmd, _ bool) error {
	return cmd.Run()
}

// ValidateWorktreeIndex leaves index validation to Git on this platform.
func ValidateWorktreeIndex(context.Context, string) error {
	return nil
}

// StreamWithIsolatedIndex uses the platform's existing headless behavior.
// Linux provides the group-settlement proof needed to publish a private index.
func StreamWithIsolatedIndex(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	return StreamContext(ctx, dir, stdout, stderr, args...)
}
