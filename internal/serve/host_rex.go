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
// A heartbeat binds to the instance its own preflight reads; a conversation
// handoff binds to the instance and session its committed dispatch records,
// read back here. Every Rex call below is checked against that instance.
//
// Retention ends here: close the previous child's block and every done
// block for this id on the same instance, including screens retained
// across serve restarts. Screens from another instance, or from before
// instances were recorded, are never touched. Uncertain listing or cleanup
// holds this launch for the next tick.
//
// Preflight failures never reach the launch. Once it is called, an error
// may be a lost reply: read back the original label on the same instance
// and session to adopt it.
//
// children.spawn holds spawnMu across heartbeat and conversation launches.
func (h *rexHost) spawn(id, moeBin string, args []string, root string, logger io.Writer) (*child, error) {
	cs := h.children
	if err := h.ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
	}
	var job rexJob
	if conversationJob(id) != "" {
		var err error
		if job, err = h.dispatchBinding(id); err != nil {
			return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
		}
	} else {
		instance, session, err := h.prepare()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
		}
		job = rexJob{instance: instance, session: session, id: id, label: heartbeatLabel(id, instance)}
	}

	cs.mu.RLock()
	prev, had := cs.all[id]
	previous, hadJob := h.jobs[prev]
	cs.mu.RUnlock()

	bs, absent, err := h.list(job.instance, job.session)
	if err != nil {
		if errors.Is(err, errRexIdentity) {
			return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
		}
		return nil, fmt.Errorf("%w: list kept rex blocks: %w", errChildNotSpawned, err)
	}
	if absent && conversationJob(id) != "" {
		return nil, fmt.Errorf("%w: recorded rex session %s is gone on instance %s", errChildNotSpawned, job.session, job.instance)
	}
	if err := validateOwnedBlocks(bs); err != nil {
		return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
	}
	if err := validateConversationBlocks(h.root, bs); err != nil {
		return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
	}
	var retained []rexJob
	for _, b := range bs {
		owned, _, _ := parseOwnedLabel(b.Label)
		if owned.id != id {
			continue
		}
		switch {
		case !owned.done && b.Label == job.label:
			job.block = b.ID
			return h.register(job, false, logger), nil
		case !owned.done:
			// An active label from another instance, or from before
			// instances were recorded: its job may still be running.
			return nil, fmt.Errorf("%w: rex block %s carries %q from another server instance; confirm that job stopped, then remove its label", errChildNotSpawned, b.ID, b.Label)
		case b.Label == job.doneLabel() && (!hadJob || previous.block != b.ID):
			retained = append(retained, rexJob{instance: job.instance, session: job.session, block: b.ID, id: id, label: job.label})
		}
	}
	if had && hadJob {
		var code *int
		if exited, exitErr := prev.snapshot(); exited {
			if c, ok := observedCode(exitErr); ok {
				code = &c
			}
		}
		if err := h.closeRetained(previous, code); err != nil {
			return nil, err
		}
		cs.mu.Lock()
		delete(h.jobs, prev)
		cs.mu.Unlock()
	}
	for _, kept := range retained {
		if err := h.closeRetained(kept, nil); err != nil {
			return nil, err
		}
	}

	// The same two variables serve adds for a local child.
	argv, err := rexJobArgv(moeBin, append([]string{"MOE_HOME=" + root, "MOE_SERVE_AGENT=1"}, launchOriginEnv("rex", id)...), args)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
	}
	if absent {
		// A recurring heartbeat recovers a session its instance proves gone.
		h.logf("rex: session %s is gone — creating a replacement", job.session)
		if h.sessionID() == job.session {
			if err := h.establish(job.instance); err != nil {
				return nil, fmt.Errorf("%w: %w", errChildNotSpawned, err)
			}
		}
		job.session = h.sessionID()
	}
	if cs.beforeLaunch != nil {
		cs.beforeLaunch(id)
	}
	block, err := h.launch(job.instance, job.session, job.label, argv)
	if errors.Is(err, errChildNotSpawned) {
		return nil, err
	}
	if err != nil {
		found, ferr := h.findLabel(job.instance, job.session, job.label)
		if ferr != nil || found == "" {
			return nil, fmt.Errorf("rex launch unresolved: %w", err)
		}
		h.logf("rex: launch of %s reported %v, but block %s carries its label — taking it", id, err, found)
		block = found
	}
	job.block = block
	return h.register(job, false, logger), nil
}

// closeRetained closes a reported screen of this job id on the instance
// that created it. A screen from another instance stays for the operator.
func (h *rexHost) closeRetained(kept rexJob, code *int) error {
	_, _, err := h.mutate(context.Background(), "close", kept, kept.doneLabel(), code)
	if errors.Is(err, errRexIdentity) {
		h.logf("rex: leaving retained block %s: %v", kept.block, err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: close kept rex block %s: %w", errChildNotSpawned, kept.block, err)
	}
	return nil
}

// observedCode is the exit code a reported child's error carries, as the
// guarded program compares it: rexNoExitCode for an exit without a code.
func observedCode(exitErr error) (int, bool) {
	if exitErr == nil {
		return 0, true
	}
	if errors.Is(exitErr, errRexBlockGone) {
		return 0, false
	}
	if errors.As(exitErr, new(rexNoCode)) {
		return rexNoExitCode, true
	}
	var exited interface{ ExitCode() int }
	if errors.As(exitErr, &exited) {
		return exited.ExitCode(), true
	}
	return 0, false
}

// dispatchBinding reads the committed Rex dispatch of a conversation child.
// A dispatch without an instance and session confers no authority.
func (h *rexHost) dispatchBinding(id string) (rexJob, error) {
	l, err := (&conversation.Store{Root: h.root}).ReadLaunch(conversationJob(id))
	if err != nil {
		return rexJob{}, err
	}
	dispatch, ok := launchEvidence(l, conversation.LaunchDispatching)
	if !ok || dispatch.Host != "rex" {
		return rexJob{}, errors.New("launch has no Rex dispatch")
	}
	if dispatch.Instance == "" {
		return rexJob{}, &rexIdentityError{}
	}
	return rexJob{instance: dispatch.Instance, session: dispatch.Session, id: id, label: id}, nil
}

// register records a Rex-hosted child and starts its watcher. how is
// the activity ring's word for it: "started" or "adopted".
func (h *rexHost) register(job rexJob, adopted bool, logger io.Writer) *child {
	cs := h.children
	how := "started"
	if adopted {
		how = "adopted"
	}
	c := &child{id: job.id, host: "rex", job: job.block, started: time.Now(), done: make(chan struct{}), settled: make(chan struct{})}
	cs.mu.Lock()
	delete(h.jobs, cs.all[job.id])
	h.jobs[c] = job
	cs.mu.Unlock()
	cs.register(c, how+" in rex block "+job.block+" on instance "+job.instance)
	h.workers.Go(func() { h.watch(c, job, logger) })
	return c
}

// hold registers a heartbeat child for a block serve cannot bind: it keeps
// the automatic slot, visibly, and never reports an exit.
func (h *rexHost) hold(id, block, reason string) *child {
	cs := h.children
	c := &child{id: id, host: "rex", job: block, started: time.Now(), done: make(chan struct{}), settled: make(chan struct{})}
	c.setHold(reason)
	cs.mu.Lock()
	delete(h.jobs, cs.all[id])
	cs.mu.Unlock()
	cs.register(c, "held: "+reason)
	h.logf("heartbeat: holding %s — %s", id, reason)
	return c
}

// watch is the Rex host's reader: wait for the exit, keep the same
// bounded tail the local host keeps, then the shared exit path. Mark
// the reported result before closing a clean block or retaining a failed
// screen until the next launch of the same id.
//
// A shutdown returns without finishing: the job is Rex's, and a
// restarted serve adopts it. So does a change of server instance, which
// leaves the child unsettled: a conversation launch records why its exit
// is unknown, and a heartbeat holds the automatic slot.
func (h *rexHost) watch(c *child, job rexJob, logger io.Writer) {
	out, err := h.waitExit(job)
	code := out.code
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, errRexIdentity) {
		h.obsolete(c, job, err)
		return
	}
	exitErr := out.err()
	if err != nil {
		exitErr = err
	}
	if err == nil {
		// A failed capture costs the tail, never the exit.
		if screen, cerr := h.capture(job, code); cerr != nil {
			h.logf("rex: capture block %s: %v", job.block, cerr)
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
	present, ackErr := h.acknowledge(job, code)
	if ackErr != nil {
		if errors.Is(ackErr, errRexIdentity) {
			h.logf("rex: block %s left as it is: %v", job.block, ackErr)
		}
		return
	}
	if exitErr != nil && !quotaDeferred(exitErr) {
		return
	}
	if conversationJob(c.id) != "" {
		if present && !h.retire(job, job.doneLabel(), &code) {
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
		if _, _, err := h.mutate(context.Background(), "close", job, job.doneLabel(), &code); err != nil {
			h.logf("rex: close block %s: %v", job.block, err)
		}
	}
}

// obsolete stops an observer whose job's server instance is gone without
// publishing success or failure.
func (h *rexHost) obsolete(c *child, job rexJob, err error) {
	reason := fmt.Sprintf("rex block %s cannot be bound to its job: %v", job.block, err)
	if conversationJob(c.id) != "" {
		h.logf("rex: %s — its outcome is unknown", reason)
		if h.children.onUncertain != nil {
			h.children.onUncertain(c, err)
		}
		return
	}
	c.setHold(reason + "; confirm that job stopped, remove its label in Rex and restart serve")
	h.logf("heartbeat: holding %s — %s", c.id, c.holdReason())
}

// selectHost is the only composition point. Identity is inspected before fallback.
func (s *server) selectHost() {
	body, readErr := os.ReadFile(rexSessionPath(s.opts.Root))
	recorded := !os.IsNotExist(readErr)
	if s.opts.ConversationWorker != nil && !recorded {
		pending, err := recordedConversationRex(s.opts.Root)
		recorded = pending || err != nil
	}
	h, err := discoverRex(s.opts.Root, s.opts.Logger)
	if h == nil && err == nil && !recorded {
		s.activity.setHost("local pty", "")
		s.logf("host: local pty — rides stop when serve stops")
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
		instance, err := h.rexStatus(h.ctx)
		if err != nil {
			return err
		}
		if err := h.establish(instance); err != nil {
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

// adopt picks up the jobs a previous serve launched on the server instance
// answering now. Active heartbeat blocks labelled for this instance are
// registered and watched: a live one holds its project's single-flight
// until it exits, and an exited one is consumed at once. Either way the
// exit runs the ordinary hooks — emit file, activity, log line, webhook —
// and the backoff ledger, but not the gate's RideEnded, because this serve
// never saw the dispatch. An active heartbeat block from another instance,
// or from before instances were recorded, holds the slot visibly instead.
//
// A conversation block is registered only when its committed dispatch
// names this instance and session and its launch is unsettled; otherwise
// the launch monitor records why its outcome is unknown. A settled launch
// whose block still carries its active label only finishes cleanup, from a
// matching receipt and an exit the instance confirms. Done labels never
// report another exit. The emit file is left for an active job's exit to
// read, since that job may still write it.
//
// An unreadable listing holds dispatch until a retry reconciles the jobs
// or a valid session listing proves absence. Even then the old identity
// remains installed until launch successfully creates its replacement.
func (h *rexHost) adopt() error {
	session := h.sessionID()
	if session == "" {
		return nil
	}
	instance, err := h.rexStatus(h.ctx)
	if err != nil {
		return err
	}
	bs, absent, err := h.list(instance, session)
	if err != nil {
		return fmt.Errorf("rex session %s unreadable: %w", session, err)
	}
	if absent {
		return nil
	}
	if err := validateOwnedBlocks(bs); err != nil {
		return err
	}
	if err := validateConversationBlocks(h.root, bs); err != nil {
		return err
	}
	store := &conversation.Store{Root: h.root}
	type cleanup struct {
		job      rexJob
		label    string
		code     int
		finished bool // rename first, then close only on success
	}
	var cleanups []cleanup
	for _, b := range bs {
		owned, ok, _ := parseOwnedLabel(b.Label)
		if !ok {
			continue
		}
		if launchID := conversationJob(owned.id); launchID != "" {
			l, err := store.ReadLaunch(launchID)
			if err != nil {
				return err
			}
			dispatch, _ := launchEvidence(l, conversation.LaunchDispatching)
			job := rexJob{instance: dispatch.Instance, session: dispatch.Session, block: b.ID, id: owned.id, label: owned.id}
			bound := dispatch.Instance == instance && dispatch.Session == session
			receipt, receipted := launchEvidence(l, conversation.LaunchHostReceipt)
			exit, exited := launchEvidence(l, conversation.LaunchExited)
			_, noCode := launchEvidence(l, conversation.LaunchExitedWithoutCode)
			switch {
			case !bound:
				h.logf("rex: block %s (%s) is not bound to instance %s; leaving it alone", b.ID, b.Label, instance)
			case owned.done:
				if receipted && receipt.Job == b.ID && exited && (*exit.ExitCode == 0 || quotaDeferred(rexExit(*exit.ExitCode))) {
					cleanups = append(cleanups, cleanup{job: job, label: b.Label, code: *exit.ExitCode})
				}
			case l.Settled():
				switch {
				case !receipted || receipt.Job != b.ID:
				case exited:
					cleanups = append(cleanups, cleanup{job: job, label: b.Label, code: *exit.ExitCode, finished: true})
				case noCode:
					// Only the outstanding rename, guarded by the same -1;
					// the failed screen stays for the operator.
					cleanups = append(cleanups, cleanup{job: job, label: b.Label, code: rexNoExitCode, finished: true})
				}
			default:
				if prior, ok := h.children.get(owned.id); ok && !prior.isSettled() {
					continue
				}
				h.register(job, true, h.logger)
			}
			continue
		}
		if owned.done {
			continue
		}
		switch owned.instance {
		case instance:
			h.register(rexJob{instance: instance, session: session, block: b.ID, id: owned.id, label: b.Label}, true, h.logger)
			h.logf("heartbeat: adopted %s from rex block %s", heartbeatProject(owned.id), b.ID)
		default:
			if prior, ok := h.children.get(owned.id); ok && !prior.isSettled() {
				continue
			}
			from := "before server instances were recorded"
			if owned.instance != "" {
				from = "by server instance " + owned.instance
			}
			h.hold(owned.id, b.ID, fmt.Sprintf("rex block %s was started %s, and server instance %s cannot vouch for it; confirm that job stopped, remove its label in Rex and restart serve", b.ID, from, instance))
		}
	}
	for _, c := range cleanups {
		h.workers.Go(func() {
			code := c.code
			if c.finished {
				if present, err := h.acknowledge(c.job, code); err != nil || !present || (code != 0 && !quotaDeferred(rexExit(code))) {
					return
				}
			}
			h.retire(c.job, c.job.doneLabel(), &code)
		})
	}
	return nil
}
