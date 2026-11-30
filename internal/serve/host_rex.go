package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
)

// spawn launches a job as a Rex block and registers it under id.
//
// Retention ends here: close the previous child's block and every done
// block for this id, including screens retained across serve restarts.
// Uncertain listing or cleanup holds this launch for the next tick.
//
// Preflight failures never reach Rex run. Once Rex run is called, an
// error may be a lost reply. Read back the original label to adopt it.
//
// children.spawn holds spawnMu across heartbeat and conversation launches.
func (h *rexHost) spawn(id, moeBin string, args []string, root string, logger io.Writer) (*child, error) {
	cs := h.children
	if err := h.ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
	}
	cs.mu.RLock()
	prev, had := cs.all[id]
	previousBlock := h.jobs[prev]
	cs.mu.RUnlock()

	var active string
	var blocks []string
	var sessionMissing bool
	seen := map[string]bool{}
	if had && previousBlock != "" {
		blocks = append(blocks, previousBlock)
		seen[previousBlock] = true
	}
	if session := h.sessionID(); session != "" {
		bs, err := h.blocks(session)
		if err != nil {
			if present, probeErr := h.sessionPresent(session); probeErr != nil || present {
				return nil, fmt.Errorf("%w: list kept rex blocks: %w (session present: %t, check: %v)", errChildNotSpawned, err, present, probeErr)
			}
			sessionMissing = true
		}
		if err := validateOwnedBlocks(bs); err != nil {
			return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
		}
		if err := validateConversationBlocks(h.root, bs); err != nil {
			return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
		}
		for _, b := range bs {
			if b.Label == id {
				active = b.ID
			}
			if b.Label == "done:"+id && !seen[b.ID] {
				blocks = append(blocks, b.ID)
				seen[b.ID] = true
			}
		}
	}
	if active != "" {
		return h.register(id, active, false, logger), nil
	}
	for _, block := range blocks {
		// A kept block the operator closed by hand, or that went with
		// its server, fails the close with nothing left to close. Only a
		// block still in the session holds the launch back.
		if err := h.closeBlock(block); err != nil {
			if found, ferr := h.findBlock(block); ferr != nil || found != "" {
				return nil, fmt.Errorf("%w: close kept rex block %s: %w", errChildNotSpawned, block, err)
			}
		}
	}
	if had {
		cs.mu.Lock()
		delete(h.jobs, prev)
		cs.mu.Unlock()
	}

	// The same two variables serve adds for a local child.
	argv, err := rexJobArgv(moeBin, append([]string{"MOE_HOME=" + root, "MOE_SERVE_AGENT=1"}, launchOriginEnv("rex", id)...), args)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
	}
	if sessionMissing && conversationJob(id) != "" {
		h.logf("rex: recorded session is gone before launch of %s — creating a replacement", id)
		if err := h.establish(); err != nil {
			return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
		}
	}
	if cs.beforeLaunch != nil {
		cs.beforeLaunch(id)
	}
	block, err := h.launch(id, argv)
	if errors.Is(err, errChildNotSpawned) {
		return nil, err
	}
	if err != nil {
		found, ferr := h.findLabel(id)
		if ferr != nil || found == "" {
			return nil, fmt.Errorf("rex launch unresolved: %w", err)
		}
		h.logf("rex: launch of %s reported %v, but block %s carries its label — taking it", id, err, found)
		block = found
	}
	return h.register(id, block, false, logger), nil
}

// register records a Rex-hosted child and starts its watcher. how is
// the activity ring's word for it: "started" or "adopted".
func (h *rexHost) register(id, block string, adopted bool, logger io.Writer) *child {
	cs := h.children
	how := "started"
	if adopted {
		how = "adopted"
	}
	c := &child{id: id, host: "rex", job: block, started: time.Now(), done: make(chan struct{}), settled: make(chan struct{}), dispatched: !adopted}
	cs.mu.Lock()
	delete(h.jobs, cs.all[id])
	h.jobs[c] = block
	cs.mu.Unlock()
	cs.register(c, how+" in rex block "+block)
	h.workers.Go(func() { h.watch(c, block, logger) })
	return c
}

// watch is the Rex host's reader: wait for the exit, keep the same
// bounded tail the local host keeps, then the shared exit path. Mark
// the reported result before closing a clean block or retaining a failed
// screen until the next launch of the same id.
//
// A shutdown returns without finishing: the job is Rex's, and a
// restarted serve adopts it.
func (h *rexHost) watch(c *child, block string, logger io.Writer) {
	code, err := h.waitExit(block)
	if errors.Is(err, context.Canceled) {
		return
	}
	var exitErr error
	switch {
	case err != nil:
		exitErr = err
	case code != 0:
		exitErr = rexExit(code)
	}
	if err == nil {
		// A failed capture costs the tail, never the exit.
		if screen, cerr := h.capture(block); cerr != nil {
			h.logf("rex: capture block %s: %v", block, cerr)
		} else {
			c.appendTail([]byte(screen))
		}
	}
	if !h.children.persistObservedExit(h.ctx, c, exitErr, h.logf) {
		return
	}
	c.finish(h.children, exitErr, logger)
	defer close(c.settled)
	if errors.Is(err, errRexBlockGone) {
		return
	}
	present, ackErr := h.acknowledge(block, c.id)
	if ackErr != nil || (exitErr != nil && !quotaDeferred(exitErr)) {
		return
	}
	if conversationJob(c.id) != "" {
		if present && !h.retireConversationBlock(block) {
			return
		}
		cs := h.children
		cs.mu.Lock()
		delete(h.jobs, c)
		if cs.all[c.id] == c {
			delete(cs.all, c.id)
		}
		cs.mu.Unlock()
	} else if present {
		if err := h.closeBlock(block); err != nil {
			h.logf("rex: close block %s: %v", block, err)
		}
	}
}

// Retry by block ID. A lost close reply is settled by confirmed absence.
func (h *rexHost) retireConversationBlock(block string) bool {
	for h.ctx.Err() == nil {
		if _, err := h.call(h.ctx, "block", "close", block); err != nil {
			h.logf("rex: close block %s: %v — checking for removal", block, err)
			if id, readErr := h.findBlock(block); readErr == nil && id == "" {
				return true
			}
		} else {
			return true
		}
		select {
		case <-h.ctx.Done():
			return false
		case <-time.After(rexRetryDelay):
		}
	}
	return false
}

// selectHost is the only composition point. Identity is inspected before fallback.
func (s *Server) selectHost() {
	body, readErr := os.ReadFile(rexSessionPath(s.opts.Root))
	recorded := !os.IsNotExist(readErr)
	if s.opts.ConversationWorker != nil && !recorded {
		pending, err := recordedConversationRex(s.opts.Root)
		recorded = pending || err != nil
	}
	h, err := discoverRex(s.opts.Root, s.opts.Logger)
	if h == nil && err == nil && !recorded {
		s.activity.setHost("local pty", "")
		s.logf("host: local pty — sweeps stop when serve stops")
		s.saveActivity()
		return
	}
	if h == nil {
		h = newRexHost("", s.opts.Root, s.opts.Logger)
		h.discoveryPending = true
	}
	h.permanentErr = err
	h.children = s.children
	if readErr == nil && strings.TrimSpace(string(body)) != "" {
		h.session = strings.TrimSpace(string(body))
	} else if recorded {
		h.identityPending = true
	}
	s.children.host = h
	s.activity.setHost("rex", "")
	s.reconcileHost()
}

func (h *rexHost) reconcile() error {
	if h.permanentErr != nil {
		return fmt.Errorf("rex host unusable: %w", h.permanentErr)
	}
	if h.candidate != "" {
		if err := h.establish(); err != nil {
			return err
		}
	}
	if h.ready {
		return nil
	}
	if h.identityPending {
		body, err := os.ReadFile(rexSessionPath(h.root))
		if err != nil {
			return fmt.Errorf("rex identity unreadable: %w", err)
		}
		session := strings.TrimSpace(string(body))
		if session == "" {
			return errors.New("rex identity is empty")
		}
		h.session = session
		h.identityPending = false
	}
	if h.discoveryPending {
		discovered, err := discoverRex(h.root, h.logger)
		if err != nil {
			h.permanentErr = err
			return fmt.Errorf("rex host unusable: %w", err)
		}
		if discovered == nil {
			return errors.New("rex discovery unavailable with recorded identity")
		}
		h.bin = discovered.bin
		discovered.cancel()
		h.discoveryPending = false
	}
	if err := h.adopt(); err != nil {
		return fmt.Errorf("rex adoption pending: %w", err)
	}
	h.ready = true
	return nil
}
func (h *rexHost) shutdown(context.Context, io.Writer) { h.cancel() }

// adopt picks up the jobs a previous serve launched. The session's
// blocks labelled "heartbeat:<project>" are registered under that id and
// watched: a live one holds its project's single-flight until it exits,
// and an exited one is consumed at once. Either way the exit runs the
// ordinary hooks — emit file, activity, log line, webhook — and the
// backoff ledger, but not the gate's Swept, because this serve never saw
// the dispatch. Done labels never report another exit. Successful
// conversation blocks may still need retirement. The emit file is left
// for an active job's exit to read, since
// that job may still write it.
//
// An unreadable listing holds dispatch until a retry reconciles the jobs
// or a valid session listing proves absence. Even then the old identity
// remains installed until launch successfully creates its replacement.
func (h *rexHost) adopt() error {
	session := h.sessionID()
	if session == "" {
		return nil
	}
	bs, err := h.blocks(session)
	if err != nil {
		present, probeErr := h.sessionPresent(session)
		if probeErr != nil {
			return fmt.Errorf("rex session %s unreadable: %w (check session: %v)", session, err, probeErr)
		}
		if present {
			return fmt.Errorf("rex session %s unreadable: %w", session, err)
		}
		return nil
	}
	if err := validateOwnedBlocks(bs); err != nil {
		return err
	}
	if err := validateConversationBlocks(h.root, bs); err != nil {
		return err
	}
	var retire []string
	store := &conversation.Store{Root: h.root}
	for _, b := range bs {
		label, done := strings.CutPrefix(b.Label, "done:")
		if id := conversationJob(label); done && id != "" {
			l, err := store.ReadLaunch(id)
			if err != nil {
				return err
			}
			receipt, known := launchEvidence(l, conversation.LaunchHostReceipt)
			exit, exited := launchEvidence(l, conversation.LaunchExited)
			if known && receipt.Job == b.ID && exited && (*exit.ExitCode == 0 || quotaDeferred(rexExit(*exit.ExitCode))) {
				retire = append(retire, receipt.Job)
			}
		}
	}
	for _, block := range retire {
		h.workers.Go(func() { h.retireConversationBlock(block) })
	}
	for _, b := range bs {
		if conversationJob(b.Label) != "" {
			if prior, ok := h.children.get(b.Label); ok && !prior.isSettled() {
				continue
			}
			h.register(b.Label, b.ID, true, h.logger)
			continue
		}
		project := heartbeatProject(b.Label)
		if project == "" {
			continue
		}
		h.register(b.Label, b.ID, true, h.logger)
		h.logf("heartbeat: adopted %s from rex block %s", project, b.ID)
	}

	return nil
}

// Validate the whole list before any observer or path access can start.
func validateOwnedBlocks(bs []rexBlock) error {
	seen := map[string]bool{}
	for _, b := range bs {
		label := b.Label
		label = strings.TrimPrefix(label, "done:")
		heartbeat := strings.HasPrefix(label, heartbeatChildPrefix)
		explicit := strings.HasPrefix(label, conversationChildPrefix)
		if !heartbeat && !explicit {
			continue
		}
		if (heartbeat && heartbeatProject(label) == "") || (explicit && conversationJob(label) == "") {
			return fmt.Errorf("rex malformed owned label %q", b.Label)
		}
		if b.Label != label {
			continue
		}
		if seen[label] {
			return fmt.Errorf("rex duplicate active label %q", label)
		}
		seen[label] = true
	}
	return nil
}
