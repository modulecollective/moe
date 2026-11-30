package serve

import (
	"context"
	"errors"
	"fmt"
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

func (s *Server) writeLaunch(id string, event conversation.LaunchEvent) error {
	event.At = time.Now().UTC()
	err := s.journalWrite(func() error {
		store := &conversation.Store{Root: s.opts.Root}
		if event.Kind == conversation.LaunchUnknown || event.Kind == conversation.LaunchObserved {
			l, err := store.ReadLaunch(id)
			if err != nil {
				return err
			}
			if l.Settled() {
				return nil
			}
		}
		_, err := store.AppendLaunch(id, event)
		return err
	})
	if err != nil {
		if c := s.conversationService(); c != nil {
			c.Inhibit(err)
		}
	}
	return err
}

func (s *Server) conversationHostReceipt(c *child) error {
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
func (s *Server) conversationHostExit(c *child, exitErr error) error {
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
	event := conversation.LaunchEvent{Kind: conversation.LaunchExited, Detail: "job host observed process exit"}
	if errors.Is(exitErr, errRexBlockGone) {
		event.Kind, event.Detail = conversation.LaunchUnknown, "recorded Rex block disappeared without an observed exit"
	} else {
		code := observedExitCode(exitErr)
		event.ExitCode = &code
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

type conversationJobs struct {
	server           *Server
	cursor           int
	active           map[string]bool
	preSpawnFailures map[string]string
}

func (s *Server) runConversationJobs(ctx context.Context, done chan struct{}) {
	defer close(done)
	jobs := conversationJobs{server: s, active: map[string]bool{}, preSpawnFailures: map[string]string{}}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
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
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (j *conversationJobs) tick(ctx context.Context) error {
	s := j.server
	store := &conversation.Store{Root: s.opts.Root}
	state, err := store.Snapshot()
	if err != nil {
		return err
	}
	if j.cursor > len(state.Launches) {
		return errors.New("conversation: launch index shrank during service lifetime")
	}
	for _, id := range state.Launches[j.cursor:] {
		j.active[id] = true
	}
	j.cursor = len(state.Launches)
	for id := range j.active {
		if ctx.Err() != nil {
			return nil
		}
		l, err := store.ReadLaunch(id)
		if err != nil {
			return err
		}
		if l.Settled() {
			delete(j.active, id)
			continue
		}
		if detail := j.preSpawnFailures[id]; detail != "" {
			if _, dispatched := launchEvidence(l, conversation.LaunchDispatching); dispatched {
				if err := s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchSpawnFailed, Detail: detail}); err != nil {
					return err
				}
				delete(j.preSpawnFailures, id)
				continue
			}
			delete(j.preSpawnFailures, id)
		}
		dispatch, dispatched := launchEvidence(l, conversation.LaunchDispatching)
		if !dispatched {
			c := s.conversationService()
			if c == nil || c.Status().State == "reconciliation required" || c.Status().State == "unavailable" {
				continue
			}
			if err := s.reconcileHost(); err != nil {
				if err := s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "job host is unavailable before dispatch"}); err != nil {
					return err
				}
				continue
			}
			host := "local-pty"
			s.children.spawnMu.Lock()
			if _, ok := s.children.host.(*rexHost); ok {
				host = "rex"
			}
			s.children.spawnMu.Unlock()
			if err := s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: host}); err != nil {
				j.preSpawnFailures[id] = "dispatch receipt failed before the host was called"
				return err
			}
			child, err := s.children.spawn(conversationChildPrefix+id, s.opts.MoeBin, []string{"conversation-launch", id}, s.opts.Root, s.opts.Logger)
			if err != nil {
				kind, detail := conversation.LaunchUnknown, "Rex launch response is unresolved; this launch will not be repeated"
				if host == "local-pty" || errors.Is(err, errChildNotSpawned) {
					kind, detail = conversation.LaunchSpawnFailed, err.Error()
					j.preSpawnFailures[id] = detail
				}
				if err := s.writeLaunch(id, conversation.LaunchEvent{Kind: kind, Detail: detail}); err != nil {
					return err
				}
				if kind == conversation.LaunchSpawnFailed {
					delete(j.preSpawnFailures, id)
				}
			} else {
				s.conversationHostReceipt(child)
			}
			continue
		}
		label := conversationChildPrefix + id
		var child *child
		var known bool
		if dispatch.Host == "rex" {
			s.children.spawnMu.Lock()
			h, ok := s.children.host.(*rexHost)
			var hostErr error
			if !ok {
				hostErr = errors.New("recorded Rex host unavailable")
			} else if hostErr = h.reconcile(); hostErr == nil {
				// Reconciliation can already have adopted the block.
				child, known = s.children.get(label)
				if !known {
					var block string
					block, hostErr = h.findLabel(label)
					if hostErr == nil && block != "" {
						child = h.register(label, block, true, s.opts.Logger)
						known = true
					}
				}
			}
			if hostErr == nil && known {
				code, exited, err := h.lastExit(child.job)
				hostErr = err
				if err == nil && exited {
					// The watcher performs eventual host acknowledgment; this read can
					// durably settle a dropped wait without interpreting terminal text.
					hostErr = s.conversationHostReceipt(child)
					if hostErr == nil {
						hostErr = s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchExited, ExitCode: &code, Detail: "job host observed process exit"})
					}
					s.children.spawnMu.Unlock()
					if hostErr != nil {
						return hostErr
					}
					continue
				}
			}
			s.children.spawnMu.Unlock()
			if hostErr != nil || !known {
				if err := s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "recorded Rex job cannot be observed; no replacement dispatched"}); err != nil {
					return err
				}
				continue
			}
		} else {
			child, known = s.children.get(label)
		}
		if known {
			s.conversationHostReceipt(child)
			if exited, _ := child.snapshot(); exited {
				continue
			}
		}
		claim, claimed := launchEvidence(l, conversation.LaunchClaimed)
		p, r, _ := strings.Cut(l.Target, "/")
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		owner, ownerErr := runsock.ReadStatus(probe, runsock.RuntimeDir(), runsock.Identity{Root: s.opts.Root, Project: p, Run: r})
		cancel()
		if ownerErr == nil && claimed && owner.Generation == claim.Owner && owner.Origin.ConversationLaunch == l.ID && owner.Origin.Host == dispatch.Host {
			if err := s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchObserved, Owner: claim.Owner, Detail: "matching live run owner"}); err != nil {
				return err
			}
		} else if claimed || !known {
			if err := s.writeLaunch(id, conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "matching run owner unavailable; host exit not observed"}); err != nil {
				return err
			}
		}
	}
	if c := s.conversationService(); c != nil {
		if err := c.RefreshActions(ctx); err != nil && !errors.Is(err, conversation.ErrUnavailable) {
			return err
		}
	}
	return nil
}
