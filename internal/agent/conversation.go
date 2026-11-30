package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/transcript"
)

// ConversationRunner is optional: ordinary stage adapters and their continuation
// rules remain unchanged. Calls belong in the serve-owned bounded worker process,
// never alongside another registry call in serve itself.
type ConversationRunner interface {
	ExecuteConversation(context.Context, ConversationRequest, func(ConversationEvent) error) (ConversationResult, error)
}

type MCPServer struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
	Tools   []string          `json:"-"`
}

type ConversationRequest struct {
	Cwd          string
	Model        string
	Instructions string
	Prompt       string
	SessionID    string // nonempty means exact resume, never --last
	MCP          MCPServer
	ExtraEnv     []string
}

// ConversationEvent reuses transcript normalization for human text, while
// retaining raw structured arguments/results that its display summaries elide.
// A stream's partial messages append text; its final message carries the whole
// original text and supersedes partials only for display, never in the archive.
type ConversationEvent struct {
	Kind      string // session, message, call, result, compaction
	ID        string
	StreamID  string
	Partial   bool
	SessionID string
	Model     string
	Event     transcript.Event
	Arguments json.RawMessage
	Content   json.RawMessage
}

type ConversationResult struct {
	SessionID string
	Model     string
}

// RunConversationCommand drains native JSON before waiting and preserves a
// nonzero exit even after a claimed successful result. It deliberately inherits
// the bounded worker's process group: isolating another group would let native
// tools outlive a killed worker. The parent retires that group on every exit.
func RunConversationCommand(ctx context.Context, bin string, args, env []string, cwd, prompt string, consume func([]byte) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env = cwd, env
	cmd.Stdin = strings.NewReader(prompt)
	cmd.WaitDelay = 5 * time.Second
	var stderr quotaStderr
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		pipe.Close()
		return err
	}
	done, watcherDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-done:
		case <-ctx.Done():
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				pipe.Close()
			}
		}
	}()
	reader := bufio.NewReader(pipe)
	var streamErr error
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			if !json.Valid(line) || !utf8.Valid(line) {
				streamErr = errors.New("malformed native conversation JSON")
			} else {
				streamErr = consume(line)
			}
		}
		if streamErr != nil {
			cancel()
			pipe.Close()
			break
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				streamErr = readErr
			}
			break
		}
	}
	waitErr := cmd.Wait()
	close(done)
	<-watcherDone
	if err := errors.Join(streamErr, waitErr, ctx.Err()); err != nil {
		return fmt.Errorf("native conversation: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
