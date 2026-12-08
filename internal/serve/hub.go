package serve

// The live channel: one Server-Sent Events stream per visible tab, carrying
// change signals and nothing else. An event is a topic name; the page answers
// it by refetching what it shows through the GETs it already has. No state
// rides the stream, so a missed or duplicated event costs nothing and a
// reconnect refetches once.
//
// Two topics. `board` comes from one sampler goroutine that runs only while a
// subscriber exists and publishes when its digest of the board changes.
// `chat` comes from the conversation coordinator's change hook. Publishing
// never blocks: each subscriber holds a set of pending topics and a one-slot
// wake channel, so many publishes into a slow reader coalesce into one write.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
)

const (
	topicBoard = "board"
	topicChat  = "chat"
)

// boardCadence is how often the sampler observes the board while a page is
// subscribed. A variable so tests can run it fast.
var boardCadence = 2 * time.Second

// keepAlive is the comment-line interval that stops intermediaries closing an
// idle stream and lets a write fail on a dead client.
var keepAlive = 25 * time.Second

type subscriber struct {
	mu      sync.Mutex
	pending map[string]bool
	wake    chan struct{}
}

// take returns and clears the pending topics, in a fixed order.
func (s *subscriber) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, t := range []string{topicBoard, topicChat} {
		if s.pending[t] {
			out = append(out, t)
		}
	}
	clear(s.pending)
	return out
}

type hub struct {
	mu     sync.Mutex
	subs   map[*subscriber]struct{}
	closed bool
	done   chan struct{}
	// sample is the board observation the sampler digests; nil runs no
	// sampler (a hub with only chat traffic, or a test).
	sample func() []byte
	// onBoard runs after the sampler sees a change, before it publishes —
	// serve refreshes its nav snapshot there.
	onBoard       func()
	samplerCancel context.CancelFunc
	samplerDone   chan struct{}
	// samples counts sampler observations, for tests.
	samples int
}

func newHub() *hub {
	return &hub{subs: map[*subscriber]struct{}{}, done: make(chan struct{})}
}

// subscribe registers a reader. The first subscriber starts the sampler.
// ok is false once the hub is closed.
func (h *hub) subscribe() (*subscriber, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, false
	}
	sub := &subscriber{pending: map[string]bool{}, wake: make(chan struct{}, 1)}
	h.subs[sub] = struct{}{}
	if len(h.subs) == 1 && h.sample != nil && h.samplerCancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		h.samplerCancel, h.samplerDone = cancel, done
		go h.runSampler(ctx, done)
	}
	return sub, true
}

// unsubscribe removes a reader. The last one out stops the sampler and waits
// for it, so no sampler outlives its readers.
func (h *hub) unsubscribe(sub *subscriber) {
	h.mu.Lock()
	delete(h.subs, sub)
	var cancel context.CancelFunc
	var done chan struct{}
	if len(h.subs) == 0 && h.samplerCancel != nil {
		cancel, done = h.samplerCancel, h.samplerDone
		h.samplerCancel, h.samplerDone = nil, nil
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// publish marks topic pending on every subscriber and wakes each without
// blocking. Safe to call from any goroutine, including under another
// package's locks: it takes only the hub's and each subscriber's short mutex.
func (h *hub) publish(topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs {
		sub.mu.Lock()
		sub.pending[topic] = true
		sub.mu.Unlock()
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

// close ends every stream: handlers return when done closes. Called before
// the HTTP server's graceful shutdown so it does not wait out held streams.
func (h *hub) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.done)
	cancel, done := h.samplerCancel, h.samplerDone
	h.samplerCancel, h.samplerDone = nil, nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (h *hub) subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func (h *hub) sampleCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.samples
}

// runSampler observes the board on the cadence and publishes once per
// observed change. The first observation is the baseline for later samples.
func (h *hub) runSampler(ctx context.Context, done chan struct{}) {
	defer close(done)
	var last [sha256.Size]byte
	first := true
	t := time.NewTicker(boardCadence)
	defer t.Stop()
	for {
		digest := sha256.Sum256(h.sample())
		h.mu.Lock()
		h.samples++
		h.mu.Unlock()
		if !first && digest != last {
			if h.onBoard != nil {
				h.onBoard()
			}
			h.publish(topicBoard)
		}
		first, last = false, digest
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// handleEvents holds one text/event-stream response. It returns when the
// client goes away or the hub closes.
func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.hub.subscribe()
	if !ok {
		http.Error(w, "serve is stopping", http.StatusServiceUnavailable)
		return
	}
	defer s.hub.unsubscribe(sub)
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	// The retry hint keeps a restarted serve's reconnect quick.
	if _, err := w.Write([]byte("retry: 3000\n: connected\n\n")); err != nil {
		return
	}
	if rc.Flush() != nil {
		return
	}
	ping := time.NewTicker(keepAlive)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.hub.done:
			return
		case <-ping.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
		case <-sub.wake:
			for _, topic := range sub.take() {
				if _, err := w.Write([]byte("event: " + topic + "\ndata: \n\n")); err != nil {
					return
				}
			}
		}
		if rc.Flush() != nil {
			return
		}
	}
}

// boardSample is what the sampler digests: every input a live region shows.
// HEAD carries journal motion (opens, closes, tags, answers, completed runs,
// chore edits); the run-status map carries the control overlay and the set
// of pending quota waits changes when a retry is due; the serve
// panel carries cluster, pause, host and ride state; then the agent default,
// the open-question count and the box clock's minute. A region whose content
// changes without one of these changing is a missing input.
func (s *server) boardSample() []byte {
	now := time.Now()
	type sample struct {
		Head     string
		Statuses map[string]RunRowStatus
		Quota    map[string]bool
		Panel    servePanelVM
		Agent    agentVM
		Inputs   int
		Minute   string
	}
	var v sample
	v.Head, _ = git.HEAD(s.opts.Root)
	if s.opts.RunStatuses != nil {
		v.Statuses, _ = s.opts.RunStatuses("")
		for key, status := range v.Statuses {
			if status.QuotaWaiting {
				if v.Quota == nil {
					v.Quota = make(map[string]bool)
				}
				v.Quota[key] = true
			}
		}
	}
	v.Panel = s.activity.panel(now.UTC())
	v.Agent = defaultAgentView(s.opts.Root)
	v.Inputs = s.openPingCount()
	v.Minute = dash.Clock(now)
	b, _ := json.Marshal(v)
	return b
}
