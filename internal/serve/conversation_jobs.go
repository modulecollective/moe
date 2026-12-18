package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/runsock"
)

const conversationChildPrefix = "conversation:"

var conversationLaunchPattern = regexp.MustCompile(`^launch-[0-9a-f]{64}$`)

func conversationJob(id string) string {
	launch, ok := strings.CutPrefix(id, conversationChildPrefix)
	if !ok || !conversationLaunchPattern.MatchString(launch) {
		return ""
	}
	return launch
}
func launchEvidence(l conversation.Launch, kind string) (conversation.LaunchEvent, bool) {
	for i := len(l.Events) - 1; i >= 0; i-- {
		if l.Events[i].Kind == kind {
			return l.Events[i], true
		}
	}
	return conversation.LaunchEvent{}, false
}

// Every host resource is tied to the recorded launch before observation starts.
// A label without that committed intent is never an adoption capability.
func validateConversationBlocks(root string, blocks []rexBlock) error {
	store := &conversation.Store{Root: root}
	for _, block := range blocks {
		label := strings.TrimPrefix(block.Label, "done:")
		if !strings.HasPrefix(label, conversationChildPrefix) {
			continue
		}
		id := conversationJob(label)
		if id == "" {
			return fmt.Errorf("rex malformed owned label %q", block.Label)
		}
		l, err := store.ReadLaunch(id)
		if err != nil {
			return fmt.Errorf("rex launch label has no valid journal intent: %s: %w", block.Label, err)
		}
		dispatch, ok := launchEvidence(l, conversation.LaunchDispatching)
		if !ok || dispatch.Host != "rex" {
			return fmt.Errorf("rex label does not match recorded host: %s", block.Label)
		}
		if receipt, ok := launchEvidence(l, conversation.LaunchHostReceipt); ok && receipt.Job != block.ID {
			return fmt.Errorf("rex label has different recorded block: %s", block.Label)
		}
	}
	return nil
}

// The stable reasons a Rex launch's outcome cannot be known. Each is
// recorded once per change of evidence.
const (
	rexUnboundDetail   = "recorded Rex dispatch names no server instance; no block can be bound to it and it will not be repeated"
	rexRestartedDetail = "the Rex server that ran this job has been replaced; its exit cannot be observed and it will not be repeated"
)

// lateJob finds the dispatched job the monitor checks: the registered
// child, else the receipted block or the one block carrying the label on
// the dispatch's own instance and session, registered once that instance
// lists it. Callers hold the spawn lock.
func (h *rexHost) lateJob(l conversation.Launch, dispatch conversation.LaunchEvent, label string, logger io.Writer) (*child, bool, error) {
	// Reconciliation can already have adopted the block.
	if c, ok := h.children.get(label); ok {
		if c.holdReason() != "" {
			return nil, false, &rexIdentityError{detail: c.holdReason()}
		}
		return c, true, nil
	}
	job := rexJob{instance: dispatch.Instance, session: dispatch.Session, id: label, label: label}
	block, err := h.findLabel(job.instance, job.session, label)
	if err != nil || block == "" {
		return nil, false, err
	}
	// A receipt, once present, fixes the block.
	if receipt, ok := launchEvidence(l, conversation.LaunchHostReceipt); ok && receipt.Job != block {
		return nil, false, fmt.Errorf("rex label %s is on block %s, not the receipted %s", label, block, receipt.Job)
	}
	job.block = block
	return h.register(job, true, logger), true, nil
}

// jobOf is the registered handle of a Rex child.
func (h *rexHost) jobOf(c *child) rexJob {
	h.children.mu.RLock()
	defer h.children.mu.RUnlock()
	if job, ok := h.jobs[c]; ok {
		return job
	}
	return rexJob{id: c.id, block: c.job}
}

// conversationHostUncertain records that a host can no longer bind a
// handoff to its job. The launch stays unresolved.
func (s *server) conversationHostUncertain(c *child, err error) {
	id := conversationJob(c.id)
	if id == "" {
		return
	}
	if werr := s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: rexRestartedDetail}); werr != nil {
		s.logf("conversation: record unknown outcome: %v", werr)
	}
}

func recordedConversationRex(root string) (bool, error) {
	store := &conversation.Store{Root: root}
	state, err := store.Snapshot()
	if err != nil {
		return false, err
	}
	for _, id := range state.Launches {
		l, err := store.ReadLaunch(id)
		if err != nil {
			return false, err
		}
		if e, ok := launchEvidence(l, conversation.LaunchDispatching); ok && e.Host == "rex" && !l.Settled() {
			return true, nil
		}
	}
	return false, nil
}

func (s *server) writeLaunch(id string, event conversation.LaunchEvent) error {
	_, err := s.appendLaunch(id, event)
	return err
}

// appendLaunch returns the launch as committed after the write, or as read
// when an observation arrived after settlement.
func (s *server) appendLaunch(id string, event conversation.LaunchEvent) (conversation.Launch, error) {
	event.At = time.Now().UTC()
	var result conversation.Launch
	err := s.journalWrite(func() error {
		store := &conversation.Store{Root: s.opts.Root}
		if event.Kind == conversation.LaunchUnknown || event.Kind == conversation.LaunchObserved {
			l, err := store.ReadLaunch(id)
			if err != nil {
				return err
			}
			if l.Settled() {
				result = l
				return nil
			}
		}
		var err error
		result, err = store.AppendLaunch(id, event)
		return err
	})
	if err != nil {
		if c := s.conversationService(); c != nil {
			c.Inhibit(err)
		}
	}
	return result, err
}

func (s *server) conversationHostReceipt(c *child) error {
	id := conversationJob(c.id)
	if id == "" {
		return nil
	}
	err := s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: c.host, Job: c.job})
	if err != nil {
		s.logf("conversation: host receipt: %v", err)
	}
	return err
}

// Called by the actual host after Wait/validated Rex exit, before publishing the
// exit or acknowledging/retiring its resource. An unknown block loss is evidence
// of uncertainty, never a made-up exit code.
func (s *server) conversationHostExit(c *child, exitErr error) error {
	id := conversationJob(c.id)
	if id == "" {
		return nil
	}
	// A replacement Rex host needs the block identity even after acknowledgment.
	if c.host == "rex" {
		if err := s.conversationHostReceipt(c); err != nil {
			return err
		}
	}
	event := hostExitEvent(exitErr)
	if errors.Is(exitErr, errRexBlockGone) {
		event = conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "recorded Rex block disappeared without an observed exit"}
	}
	if err := s.writeLaunch(id, event); err != nil {
		return err
	}
	if coordinator := s.conversationService(); coordinator != nil {
		if err := coordinator.RefreshActions(context.Background()); err != nil {
			s.logf("conversation: exit outcome reconciliation: %v", err)
		}
	}
	return nil
}

// hostExitEvent is the launch evidence of an exit a job host observed. The
// watcher's callback and the launch monitor both build it here, so the same
// observation proposes the same event and an exact retry is a no-op. A Rex
// exit without a code is its own failure, never a made-up status.
func hostExitEvent(exitErr error) conversation.LaunchEvent {
	var noCode rexNoCode
	if errors.As(exitErr, &noCode) {
		return conversation.LaunchEvent{Kind: conversation.LaunchExitedWithoutCode, Detail: noCode.Error()}
	}
	code := observedExitCode(exitErr)
	return conversation.LaunchEvent{Kind: conversation.LaunchExited, ExitCode: &code, Detail: "job host observed process exit"}
}

// Host readers may retry a failed receipt while retaining the resource. Their
// service context bounds this wait; a Rex block is never acknowledged early.
func (cs *children) persistObservedExit(ctx context.Context, c *child, exitErr error, logf func(string, ...any)) bool {
	if cs.beforeExit == nil {
		return true
	}
	for {
		if err := cs.beforeExit(c, exitErr); err == nil {
			return true
		} else {
			logf("conversation: retaining host exit until journal recovery: %v", err)
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

const (
	// conversationJobsPoll separates passes, measured from each completion.
	conversationJobsPoll = time.Second
	// conversationProbeCap bounds the backoff of an unchanged dispatched
	// job's host and owner checks.
	conversationProbeCap = 30 * time.Second
	// conversationSafetyRefresh bounds how long pending actions go without a
	// refresh when no launch evidence changes.
	conversationSafetyRefresh = time.Minute
)

// conversationJobs is the server's one serial launch monitor. Discovery reads
// only committed changes; host and owner checks run on per-launch deadlines.
// Neither deadlines nor the view settle anything: only Launch.Settled retires
// an entry, and every write still goes through the locked append.
type conversationJobs struct {
	server *server
	now    func() time.Time

	view conversation.LaunchView
	// seen is the blob each indexed launch had when last handled.
	seen     map[string]string
	schedule map[string]*launchSchedule
	// preSpawnFailures are known failures still owed to the journal.
	preSpawnFailures map[string]string

	refreshOwed bool
	refreshedAt time.Time
}

type launchSchedule struct {
	due      time.Time
	interval time.Duration
	owed     bool // a write failed; check on the next pass
}

func newConversationJobs(s *server) *conversationJobs {
	return &conversationJobs{
		server: s, now: time.Now, view: conversation.LaunchView{Root: s.opts.Root},
		seen: map[string]string{}, schedule: map[string]*launchSchedule{},
		preSpawnFailures: map[string]string{}, refreshOwed: true,
	}
}

// reconciled records a refresh the coordinator performed itself.
func (j *conversationJobs) reconciled() {
	j.refreshOwed, j.refreshedAt = false, j.now()
}

// The next delay starts after each pass completes, errors included, so a slow
// pass never queues catch-up passes behind it.
func (s *server) runConversationJobs(ctx context.Context, jobs *conversationJobs, done chan struct{}) {
	defer close(done)
	for {
		if ctx.Err() != nil {
			return
		}
		if err := jobs.tick(ctx); err != nil {
			s.logf("conversation: handoff reconciliation: %v", err)
			if c := s.conversationService(); c != nil {
				c.Inhibit(err)
			}
		}
		timer := time.NewTimer(conversationJobsPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// tick is one pass. New and changed launch records, launches not yet
// dispatched and owed writes run first; then dispatched launches whose check
// is due, in index order.
func (j *conversationJobs) tick(ctx context.Context) error {
	poll, err := j.view.Poll()
	if err != nil {
		return err
	}
	now := j.now()
	type work struct {
		record conversation.LaunchRecord
		sched  *launchSchedule
	}
	var fresh, due []work
	for _, r := range poll.Records {
		id := r.Launch.ID
		changed := j.seen[id] != r.Blob
		if changed {
			j.refreshOwed = true
		}
		if r.Launch.Settled() {
			j.seen[id] = r.Blob
			delete(j.schedule, id)
			delete(j.preSpawnFailures, id)
			continue
		}
		sched := j.schedule[id]
		if sched == nil {
			sched = &launchSchedule{}
			j.schedule[id] = sched
		}
		_, dispatched := launchEvidence(r.Launch, conversation.LaunchDispatching)
		switch {
		case changed || sched.owed || !dispatched || j.preSpawnFailures[id] != "":
			fresh = append(fresh, work{r, sched})
		case !now.Before(sched.due):
			due = append(due, work{r, sched})
		}
	}
	for _, w := range append(fresh, due...) {
		if ctx.Err() != nil {
			return nil
		}
		wrote, err := j.check(ctx, w.record.Launch, w.sched)
		if err != nil {
			return err
		}
		j.seen[w.record.Launch.ID] = w.record.Blob
		done := j.now()
		if wrote || w.sched.owed {
			// New evidence, or a write still owed: look again on the next pass.
			j.refreshOwed = j.refreshOwed || wrote
			w.sched.interval, w.sched.due = 0, done
			continue
		}
		w.sched.interval = min(max(2*w.sched.interval, conversationJobsPoll), conversationProbeCap)
		w.sched.due = done.Add(w.sched.interval)
	}
	if !j.refreshOwed && now.Sub(j.refreshedAt) < conversationSafetyRefresh {
		return nil
	}
	c := j.server.conversationService()
	if c == nil {
		return nil
	}
	if err := c.RefreshActions(ctx); err != nil {
		j.refreshOwed = true
		if errors.Is(err, conversation.ErrUnavailable) {
			return nil
		}
		return err
	}
	j.reconciled()
	return nil
}

// check observes one unsettled launch from its committed evidence l. It
// reports whether it changed the journal; proposals the evidence already
// records are skipped before the journal write gate.
func (j *conversationJobs) check(ctx context.Context, l conversation.Launch, sched *launchSchedule) (bool, error) {
	s := j.server
	id := l.ID
	wrote := false
	sched.owed = false
	record := func(event conversation.LaunchEvent) error {
		if l.Records(event) {
			return nil
		}
		next, err := s.appendLaunch(id, event)
		if err != nil {
			return err
		}
		if len(next.Events) != len(l.Events) {
			wrote = true
		}
		l = next
		return nil
	}
	// A failed receipt is retried on the next pass; the host keeps the job.
	receipt := func(c *child) {
		if err := record(conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: c.host, Job: c.job}); err != nil {
			s.logf("conversation: host receipt: %v", err)
			sched.owed = true
		}
	}
	if detail := j.preSpawnFailures[id]; detail != "" {
		if _, dispatched := launchEvidence(l, conversation.LaunchDispatching); dispatched {
			if err := record(conversation.LaunchEvent{Kind: conversation.LaunchSpawnFailed, Detail: detail}); err != nil {
				return wrote, err
			}
			delete(j.preSpawnFailures, id)
			return wrote, nil
		}
		delete(j.preSpawnFailures, id)
	}
	dispatch, dispatched := launchEvidence(l, conversation.LaunchDispatching)
	if !dispatched {
		c := s.conversationService()
		if c == nil || c.Status().State == "reconciliation required" || c.Status().State == "unavailable" {
			return wrote, nil
		}
		// The view may trail the journal; dispatch needs fresh eligibility.
		current, err := (&conversation.Store{Root: s.opts.Root}).ReadLaunch(id)
		if err != nil {
			return wrote, err
		}
		if len(current.Events) != len(l.Events) {
			return true, nil
		}
		if err := s.reconcileHost(); err != nil {
			return wrote, record(conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "job host is unavailable before dispatch"})
		}
		// A Rex dispatch binds to the server instance and session its
		// preflight confirms, committed before anything can execute.
		dispatch := conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "local-pty"}
		s.children.spawnMu.Lock()
		var prepErr error
		if h, ok := s.children.host.(*rexHost); ok {
			dispatch.Host = "rex"
			dispatch.Instance, dispatch.Session, prepErr = h.prepare()
		}
		s.children.spawnMu.Unlock()
		if prepErr != nil {
			s.logf("conversation: rex preflight: %v", prepErr)
			return wrote, record(conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "job host is unavailable before dispatch"})
		}
		host := dispatch.Host
		if err := record(dispatch); err != nil {
			j.preSpawnFailures[id] = "dispatch receipt failed before the host was called"
			return wrote, err
		}
		child, err := s.children.spawn(conversationChildPrefix+id, s.opts.MoeBin, []string{"conversation-launch", id}, s.opts.Root, s.opts.Logger)
		if err != nil {
			kind, detail := conversation.LaunchUnknown, "Rex launch response is unresolved; this launch will not be repeated"
			if host == "local-pty" || errors.Is(err, errChildNotSpawned) {
				kind, detail = conversation.LaunchSpawnFailed, err.Error()
				j.preSpawnFailures[id] = detail
			}
			if err := record(conversation.LaunchEvent{Kind: kind, Detail: detail}); err != nil {
				return wrote, err
			}
			if kind == conversation.LaunchSpawnFailed {
				delete(j.preSpawnFailures, id)
			}
		} else {
			receipt(child)
		}
		return wrote, nil
	}
	label := conversationChildPrefix + id
	var child *child
	var known bool
	if dispatch.Host == "rex" {
		if dispatch.Instance == "" {
			// Recorded before dispatches carried their server instance: no
			// block can be shown to be this job. Never touch Rex for it.
			return wrote, record(conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: rexUnboundDetail})
		}
		s.children.spawnMu.Lock()
		h, ok := s.children.host.(*rexHost)
		var hostErr error
		if !ok {
			hostErr = errors.New("recorded Rex host unavailable")
		} else if hostErr = h.reconcile(); hostErr == nil {
			child, known, hostErr = h.lateJob(l, dispatch, label, s.opts.Logger)
		}
		if hostErr == nil && known {
			var r rexReply
			r, hostErr = h.inspect(h.jobOf(child))
			if out, exited := r.exit(); hostErr == nil && !r.Gone && exited {
				// The watcher performs eventual host acknowledgment; this read can
				// durably settle a dropped wait without interpreting terminal text.
				hostErr = record(conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: child.host, Job: child.job})
				if hostErr == nil {
					hostErr = record(hostExitEvent(out.err()))
				}
				s.children.spawnMu.Unlock()
				return wrote, hostErr
			}
		}
		s.children.spawnMu.Unlock()
		if errors.Is(hostErr, errRexIdentity) {
			return wrote, record(conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: rexRestartedDetail})
		}
		if hostErr != nil || !known {
			return wrote, record(conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "recorded Rex job cannot be observed; no replacement dispatched"})
		}
	} else {
		child, known = s.children.get(label)
	}
	if known {
		receipt(child)
		if exited, _ := child.snapshot(); exited {
			return wrote, nil
		}
	}
	claim, claimed := launchEvidence(l, conversation.LaunchClaimed)
	p, r, _ := strings.Cut(l.Target, "/")
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	owner, ownerErr := runsock.ReadStatus(probe, runsock.RuntimeDir(), runsock.Identity{Root: s.opts.Root, Project: p, Run: r})
	cancel()
	if ownerErr == nil && claimed && owner.Generation == claim.Owner && owner.Origin.ConversationLaunch == l.ID && owner.Origin.Host == dispatch.Host {
		return wrote, record(conversation.LaunchEvent{Kind: conversation.LaunchObserved, Owner: claim.Owner, Detail: "matching live run owner"})
	} else if claimed || !known {
		return wrote, record(conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "matching run owner unavailable; host exit not observed"})
	}
	return wrote, nil
}
