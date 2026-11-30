package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/procgroup"
)

// JSONLines is a short-lived child spoken to in newline-delimited JSON
// over stdio — the shape both backends' non-inference control
// interfaces use (claude's stream-json control requests, codex's
// app-server). By default the child owns an isolated process group so a
// cancelled ctx kills its tools too. StartWorkerJSONLines instead inherits
// the bounded conversation worker's group and bounds its admission read.
type JSONLines struct {
	ctx      context.Context
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	lines    *bufio.Scanner
	stderr   quotaStderr
	stdout   io.ReadCloser
	stopRead func() bool
}

type quotaStderr struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *quotaStderr) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	const tailBytes = 4096
	if len(p) > tailBytes {
		p = p[len(p)-tailBytes:]
	}
	if overflow := b.buf.Len() + len(p) - tailBytes; overflow > 0 {
		b.buf.Next(overflow)
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *quotaStderr) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// StartJSONLines starts bin with args under ctx. env replaces the
// child's environment; dir is its working directory.
func StartJSONLines(ctx context.Context, bin string, args, env []string, dir string) (*JSONLines, error) {
	return startJSONLines(ctx, bin, args, env, dir, false)
}

// StartWorkerJSONLines inherits the bounded conversation worker's process group.
// An admission deadline closes the read side even if a native child retained it;
// the owning worker group is retired by serve when the worker finishes.
func StartWorkerJSONLines(ctx context.Context, bin string, args, env []string, dir string) (*JSONLines, error) {
	return startJSONLines(ctx, bin, args, env, dir, true)
}

func startJSONLines(ctx context.Context, bin string, args, env []string, dir string, workerGroup bool) (*JSONLines, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	cmd.Dir = dir
	if !workerGroup {
		procgroup.Isolate(cmd)
	} else {
		cmd.WaitDelay = 5 * time.Second
	}
	p := &JSONLines{ctx: ctx, cmd: cmd}
	cmd.Stderr = &p.stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	p.stdin = in
	p.stdout = out
	if workerGroup {
		p.stopRead = context.AfterFunc(ctx, func() { out.Close() })
	}
	p.lines = bufio.NewScanner(out)
	// Usage replies are small, but claude's init event lists every
	// command and model; leave generous headroom.
	p.lines.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	return p, nil
}

// Send writes v as one JSON line.
func (p *JSONLines) Send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = p.stdin.Write(append(b, '\n'))
	return err
}

// Next returns the child's next non-blank stdout line. Once the child
// exits or ctx ends it returns an error carrying the cause and the tail
// of the child's stderr.
func (p *JSONLines) Next() ([]byte, error) {
	for p.lines.Scan() {
		if line := bytes.TrimSpace(p.lines.Bytes()); len(line) > 0 {
			return line, nil
		}
	}
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	cause := p.lines.Err()
	if cause == nil {
		cause = io.ErrUnexpectedEOF
	}
	if tail := strings.TrimSpace(p.stderr.String()); tail != "" {
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		return nil, fmt.Errorf("%w (stderr: %s)", cause, tail)
	}
	return nil, cause
}

// Close ends the child: stdin closes, the group is killed, and the
// child is reaped. The reading has already been taken by then, so the
// exit status is noise and is dropped.
func (p *JSONLines) Close() {
	if p.stopRead != nil {
		p.stopRead()
	}
	_ = p.stdin.Close()
	if p.cmd.Cancel != nil {
		_ = p.cmd.Cancel()
	} else if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	_ = p.stdout.Close()
	_ = p.cmd.Wait()
}
