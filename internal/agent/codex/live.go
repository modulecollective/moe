package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/procgroup"
)

// liveSession is an interactive stage served by `codex app-server` on a
// private unix socket, with the TUI attached through --remote and MoE's
// delivery client beside it.
type liveSession struct {
	dir    string
	socket string
	server *exec.Cmd
	log    *os.File
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// appServerReady bounds how long a launch waits for the socket.
var appServerReady = 15 * time.Second

// deliverRetry is the pause before a failed hand-over is tried again.
var deliverRetry = 2 * time.Second

// serverArgs is the app-server's share of the stage configuration: every
// `-c` override the TUI carries (instructions, permissions profile,
// approval posture), so the server-side thread runs under the same
// profile and the same write boundary as an embedded session.
func serverArgs(tuiArgs []string, socket string) []string {
	args := []string{"app-server", "--listen", "unix://" + socket}
	for i := 0; i+1 < len(tuiArgs); i++ {
		if tuiArgs[i] == "-c" {
			args = append(args, "-c", tuiArgs[i+1])
			i++
		}
	}
	return append(args, "-c", `approval_policy="never"`)
}

// remoteArgs attaches the TUI to the socket. --no-daemon chooses between
// the shared daemon and an embedded server, and a remote TUI uses
// neither, so it is dropped; the -c overrides stay, since the TUI refuses
// the operator's config without them and sends them with thread/start.
func remoteArgs(tuiArgs []string, socket string) []string {
	out := []string{"--remote", "unix://" + socket}
	for _, a := range tuiArgs {
		if a != "--no-daemon" {
			out = append(out, a)
		}
	}
	return out
}

func startAppServer(bin string, r agent.Request) (*liveSession, error) {
	// A short private directory: unix socket paths are capped near 108 bytes.
	dir, err := os.MkdirTemp("", "moe-codex-")
	if err != nil {
		return nil, err
	}
	l := &liveSession{dir: dir, socket: filepath.Join(dir, "app.sock"), done: make(chan struct{})}
	l.log, err = os.Create(filepath.Join(dir, "app-server.log"))
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	// Its own session, off the terminal: the operator's Ctrl-C belongs to
	// the TUI, and cancelling the context kills the server's whole group.
	cmd := exec.CommandContext(l.ctx, bin, serverArgs(interactiveArgs(r, true), l.socket)...)
	cmd.Dir = r.Root
	cmd.Env = filteredEnv(r.ExtraEnv)
	cmd.Stdout, cmd.Stderr = l.log, l.log
	procgroup.Detach(cmd)
	if err := cmd.Start(); err != nil {
		l.cancel()
		l.log.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	l.server = cmd
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.Now().Add(appServerReady)
	for {
		if _, err := os.Stat(l.socket); err == nil {
			c, err := dialAppServer(l.ctx, l.socket, "moe")
			if err == nil {
				c.Close()
				go func() { <-exited; close(l.done) }()
				return l, nil
			}
		}
		select {
		case err := <-exited:
			l.cancel()
			l.log.Close()
			tail := l.tail()
			os.RemoveAll(dir)
			return nil, fmt.Errorf("app-server exited before listening: %v%s", err, tail)
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			l.stop()
			return nil, errors.New("app-server did not start listening")
		}
	}
}

// tail is the end of the server's log, for an error message.
func (l *liveSession) tail() string {
	body, _ := os.ReadFile(filepath.Join(l.dir, "app-server.log"))
	s := strings.TrimSpace(string(body))
	if len(s) > 600 {
		s = s[len(s)-600:]
	}
	if s == "" {
		return ""
	}
	return ": " + s
}

// deliver is the delivery loop: wait for pending input, hand it over,
// stamp it on the server's acknowledgment. It writes nothing to the
// terminal, which belongs to the TUI; a failure goes to the server log
// and is retried, and input that never lands stays pending for the
// stage-end check.
func (l *liveSession) deliver(w agent.Waiter, cwd string) {
	logf := func(format string, args ...any) { fmt.Fprintf(l.log, "moe delivery: "+format+"\n", args...) }
	var c *rpcClient
	defer func() {
		if c != nil {
			c.Close()
		}
	}()
	for {
		text, ids, err := w.Next(l.ctx)
		if err != nil {
			if l.ctx.Err() == nil {
				logf("wait: %v", err)
			}
			return
		}
		for {
			if c == nil {
				if c, err = dialAppServer(l.ctx, l.socket, "moe-delivery"); err != nil {
					c = nil
				}
			}
			if c != nil {
				ctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
				err = c.handOver(ctx, cwd, text)
				cancel()
				if err == nil {
					if err := w.Handed(ids); err != nil {
						logf("mark delivered %v: %v", ids, err)
					}
					break
				}
				if !errors.Is(err, errNoThread) {
					c.Close()
					c = nil
				}
			}
			logf("hand over %v: %v", ids, err)
			select {
			case <-l.ctx.Done():
				return
			case <-time.After(deliverRetry):
			}
		}
	}
}

// stop ends the delivery client and the server with the session.
func (l *liveSession) stop() {
	l.cancel()
	if l.server != nil {
		select {
		case <-l.done:
		case <-time.After(5 * time.Second):
		}
	}
	l.log.Close()
	os.RemoveAll(l.dir)
}
