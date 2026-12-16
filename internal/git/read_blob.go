package git

import (
	"context"
	"fmt"
	"io"
	"time"
)

// ReadLocalBlob reads a blob through a pipe. A consumer that has what it
// needs can return early. A consumer reaching EOF must report it so a
// failed Git read is still distinguishable from an empty blob.
func ReadLocalBlob(ctx context.Context, dir, id string, read func(io.Reader) (eof bool, err error)) error {
	args := []string{"--no-replace-objects", "cat-file", "blob", id}
	cmd := gitCommand(ctx, dir, args, false)
	cmd.Env = inspectionEnv()
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return err
	}
	eof, readErr := read(pipe)
	pipe.Close()
	waitErr := cmd.Wait()
	if Hook != nil {
		Hook(dir, args, time.Since(start), waitErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	if eof && waitErr != nil {
		return fmt.Errorf("git cat-file blob %s: %w", id, waitErr)
	}
	return nil
}
