package conversation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/procgroup"
)

type WorkerRequest struct {
	Version   int       `json:"version"`
	Root      string    `json:"root"`
	Execution Execution `json:"execution"`
}

type workerFrame struct {
	Version  int             `json:"version"`
	Sequence uint64          `json:"sequence"`
	Kind     string          `json:"kind,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
	Result   *WorkerResult   `json:"result,omitempty"`
	Error    string          `json:"error,omitempty"`
}

type workerAck struct {
	Version  int    `json:"version"`
	Sequence uint64 `json:"sequence"`
	Error    string `json:"error,omitempty"`
}

// ProcessWorker runs the registry-facing code in a separate process. Every
// structured event is acknowledged only after the coordinator records it; a
// native call cannot race ahead of its durable admission/action evidence.
func ProcessWorker(root, bin string, args ...string) Worker {
	return func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		cwd := filepath.Join(root, ".moe", "conversation", "agent")
		if err := os.MkdirAll(cwd, 0o700); err != nil {
			return WorkerResult{}, err
		}
		childCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		cmd := exec.CommandContext(childCtx, bin, args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true", "EDITOR=true", "VISUAL=true", "GIT_PAGER=cat", "PAGER=cat", "MOE_SERVE_AGENT=1")
		procgroup.Isolate(cmd)
		cmd.WaitDelay = 5 * time.Second
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return WorkerResult{}, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			stdin.Close()
			return WorkerResult{}, err
		}
		var stderr workerTail
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			stdin.Close()
			stdout.Close()
			return WorkerResult{}, err
		}
		done := make(chan struct{})
		watcherDone := make(chan struct{})
		go func() {
			defer close(watcherDone)
			select {
			case <-childCtx.Done():
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				select {
				case <-done:
				case <-timer.C:
					stdout.Close()
					stdin.Close()
				}
			case <-done:
			}
		}()
		encoder := json.NewEncoder(stdin)
		protocolErr := encoder.Encode(WorkerRequest{Version: Version, Root: root, Execution: x})
		reader := bufio.NewReader(stdout)
		var result *WorkerResult
		var workerErr string
		sequence := uint64(1)
		var resultTimer *time.Timer
		defer func() {
			if resultTimer != nil {
				resultTimer.Stop()
			}
		}()
		for protocolErr == nil {
			line, readErr := reader.ReadBytes('\n')
			if errors.Is(readErr, io.EOF) && len(line) == 0 {
				break
			}
			if readErr != nil {
				protocolErr = readErr
				break
			}
			var frame workerFrame
			if err := decode(line, &frame); err != nil {
				protocolErr = err
				break
			}
			if frame.Version != Version || frame.Sequence != sequence || result != nil {
				protocolErr = errors.New("conversation: invalid worker stream sequence")
				break
			}
			if frame.Result != nil {
				if frame.Kind != "" || len(frame.Payload) != 0 {
					protocolErr = errors.New("conversation: mixed worker result/event")
					break
				}
				result, workerErr = frame.Result, frame.Error
				// A final result is a promise to exit. Bound a leftover child retaining
				// this process's captured streams even when its leader already exited.
				resultTimer = time.AfterFunc(5*time.Second, cancel)
			} else {
				if frame.Kind == "" || !json.Valid(frame.Payload) || frame.Error != "" {
					protocolErr = errors.New("conversation: malformed worker event")
					break
				}
				if err := emit(frame.Kind, frame.Payload); err != nil {
					_ = encoder.Encode(workerAck{Version: Version, Sequence: sequence, Error: err.Error()})
					protocolErr = err
					break
				}
			}
			if err := encoder.Encode(workerAck{Version: Version, Sequence: sequence}); err != nil {
				protocolErr = err
				break
			}
			sequence++
		}
		if protocolErr != nil {
			cancel()
		}
		stdin.Close()
		// Drain before Wait. On protocol failure the child group is already killed;
		// closing the read side bounds an escaped descendant retaining the pipe.
		if protocolErr != nil {
			stdout.Close()
		}
		// The leader has not been reaped yet, so its process-group identity cannot
		// be reused. Retire inherited-group leftovers on success as well as stop.
		if cmd.Cancel != nil {
			_ = cmd.Cancel()
		}
		waitErr := cmd.Wait()
		// Internal post-result cleanup can cancel CommandContext after its leader
		// already exited zero. Trust the observed exit status in that one case;
		// a killed/nonzero leader or an operator deadline still fails the turn.
		if protocolErr == nil && result != nil && ctx.Err() == nil && errors.Is(waitErr, context.Canceled) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
			waitErr = nil
		}
		close(done)
		<-watcherDone
		if ctx.Err() != nil {
			return WorkerResult{}, ctx.Err()
		}
		if err := errors.Join(protocolErr, waitErr); err != nil {
			return WorkerResult{}, fmt.Errorf("conversation worker: %w%s", err, stderr.suffix())
		}
		if result == nil {
			return WorkerResult{}, fmt.Errorf("conversation worker exited without a result%s", stderr.suffix())
		}
		if workerErr != "" {
			return *result, errors.New(workerErr)
		}
		return *result, nil
	}
}

// ServeWorker is the child side of the bounded protocol. The callback is the
// conversation-specific agent entry point, independent of ordinary stage resume.
func ServeWorker(ctx context.Context, in io.Reader, out io.Writer, run func(context.Context, WorkerRequest, func(string, any) error) (WorkerResult, error)) error {
	reader := bufio.NewReader(in)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return err
	}
	var request WorkerRequest
	if err := decode(line, &request); err != nil {
		return err
	}
	if request.Version != Version || request.Root == "" || !idPattern.MatchString(request.Execution.Generation) {
		return errors.New("conversation: invalid worker request")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Read acknowledgments independently of model output. A quiet native call
	// must not outlive a dead coordinator merely because it emits no next frame.
	acks := make(chan workerAck)
	go func() {
		for {
			line, err := reader.ReadBytes('\n')
			var ack workerAck
			if err == nil {
				err = decode(line, &ack)
			}
			if err != nil {
				retireWorkerGroup()
				cancel()
				return
			}
			select {
			case acks <- ack:
			case <-ctx.Done():
				return
			}
		}
	}()
	encoder := json.NewEncoder(out)
	var mu sync.Mutex
	sequence := uint64(0)
	send := func(frame workerFrame) error {
		mu.Lock()
		defer mu.Unlock()
		sequence++
		frame.Version, frame.Sequence = Version, sequence
		if err := encoder.Encode(frame); err != nil {
			return err
		}

		var ack workerAck
		select {
		case ack = <-acks:
		case <-ctx.Done():
			return ctx.Err()
		}

		if ack.Version != Version || ack.Sequence != sequence {
			return errors.New("conversation: invalid worker acknowledgment")
		}
		if ack.Error != "" {
			return errors.New(ack.Error)
		}
		return nil
	}
	result, runErr := run(ctx, request, func(kind string, payload any) error {
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return send(workerFrame{Kind: kind, Payload: body})
	})
	frame := workerFrame{Result: &result}
	if runErr != nil {
		frame.Error = runErr.Error()
	}
	return send(frame)
}

type workerTail struct {
	mu    sync.Mutex
	bytes []byte
}

func (t *workerTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	const maximum = 4096
	if len(p) > maximum {
		p = p[len(p)-maximum:]
	}
	t.bytes = append(t.bytes, p...)
	if len(t.bytes) > maximum {
		t.bytes = bytes.Clone(t.bytes[len(t.bytes)-maximum:])
	}
	return n, nil
}
func (t *workerTail) suffix() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if text := strings.TrimSpace(string(t.bytes)); text != "" {
		return " (stderr: " + text + ")"
	}
	return ""
}
