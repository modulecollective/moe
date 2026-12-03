package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
)

var (
	ErrUnavailable = errors.New("conversation: serve is unavailable")
	ErrExpired     = errors.New("conversation: turn generation is no longer authorized")
	ErrUnresolved  = errors.New("conversation: this target operation has an unresolved prior action")
)

// Execution belongs to one explicit accepted message. A worker must complete
// each Emit before the corresponding native execution/action proceeds. Production
// workers run in a separate bounded process, never on the serve agent registry.
type Execution struct {
	Turn       Turn              `json:"turn"`
	Generation string            `json:"generation"`
	Native     *NativeCheckpoint `json:"native,omitempty"`
	Pending    []PendingAction   `json:"pending,omitempty"`
}

type WorkerResult struct {
	Native *NativeCheckpoint `json:"native,omitempty"`
	// A known admission deferral spends no model turn. Selection is re-resolved
	// on retry; the worker uses this evidence to avoid re-probing unchanged quota.
	Wait      *TurnStatus `json:"wait,omitempty"`
	RecheckAt time.Time   `json:"recheck_at,omitzero"`
}

type Worker func(context.Context, Execution, func(string, any) error) (WorkerResult, error)

type ActionResult struct {
	State     string `json:"state"`
	Reference string `json:"reference,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

type PendingAction struct {
	TurnID string `json:"turn_id"`
	Action Action `json:"action"`
}

type ActionHandler func(context.Context, Action, *actionorigin.Origin) (ActionResult, error)

// ActionResolver reads ordinary effect/host receipts for a sealed interrupted
// action. It must never repeat its domain mutation or launch an unrecorded job.
type ActionResolver func(context.Context, Action, *actionorigin.Origin) (ActionResult, error)

type CoordinatorOptions struct {
	Catalog Catalog
	Worker  Worker
	// Serialize is serve's short journal-write gate, also used by its other HTTP
	// writers. It is not repolock; domain writers still take their own repo lock.
	Serialize func(func() error) error
	// OnChange is called after the conversation publishes something a reader
	// can see: an event readable through View, a status or admission change,
	// a terminal or a poison transition. It must not block; serve wires it to
	// a coalescing, non-blocking signal.
	OnChange func()
}

type activeTurn struct {
	turn       Turn
	generation string
	cancel     context.CancelFunc
	spool      *Spool
	events     []Event
	stopping   bool
}

type CoordinatorStatus struct {
	TurnID  string    `json:"turn_id,omitempty"`
	State   string    `json:"state"`
	Error   string    `json:"error,omitempty"`
	Backend string    `json:"backend,omitempty"`
	Model   string    `json:"model,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	RetryAt time.Time `json:"retry_at,omitzero"`
}

// Coordinator is the sole conversation dispatcher. No journal lock is held
// while a worker waits for quota, runs a model or hands off ordinary coding work.
type Coordinator struct {
	store       *Store
	owner       *Owner
	opts        CoordinatorOptions
	journal     sync.Mutex
	dispatch    sync.Mutex
	mu          sync.Mutex
	active      *activeTurn
	waiting     *Turn
	pending     []PendingAction
	poison      error
	started     bool
	closed      bool
	cancel      context.CancelFunc
	wake        chan struct{}
	fault       chan struct{}
	done        chan struct{}
	endpoint    *Endpoint
	closeOnce   sync.Once
	closeErr    error
	cursor      uint64    // only the dispatch goroutine advances the committed-turn cursor
	reconcileAt time.Time // bounds repeated infrastructure-failure repair attempts
}

// NewCoordinator reconciles storage before callers can accept or execute work.
// Bind the local endpoint before Start; a bind failure must start no worker.
func NewCoordinator(root string, opts CoordinatorOptions) (*Coordinator, error) {
	if opts.Worker == nil {
		return nil, errors.New("conversation: worker is required")
	}
	if err := opts.Catalog.Validate(); err != nil {
		return nil, err
	}
	owner, err := Acquire(root)
	if err != nil {
		return nil, err
	}
	c := &Coordinator{store: &Store{Root: owner.root}, owner: owner, opts: opts, wake: make(chan struct{}, 1), fault: make(chan struct{}, 1), done: make(chan struct{})}
	if err := c.write(func() error { return owner.Recover(c.store, time.Now().UTC()) }); err != nil {
		owner.Close()
		return nil, err
	}
	if err := c.write(func() error {
		if err := c.loadPending(); err != nil {
			return err
		}
		return c.reconcileActions(context.Background())
	}); err != nil {
		owner.Close()
		return nil, err
	}
	return c, nil
}

func (c *Coordinator) write(fn func() error) error {
	if c.opts.Serialize != nil {
		return c.opts.Serialize(fn)
	}
	c.journal.Lock()
	defer c.journal.Unlock()
	return fn()
}

// ReconcileBeforeStart incorporates host observations made during service
// startup before any accepted message can drain into a native worker.
func (c *Coordinator) ReconcileBeforeStart(ctx context.Context) error {
	c.dispatch.Lock()
	defer c.dispatch.Unlock()
	return c.write(func() error {
		c.mu.Lock()
		started, closed := c.started, c.closed
		c.mu.Unlock()
		if started || closed {
			return ErrUnavailable
		}
		if err := c.owner.Recover(c.store, time.Now().UTC()); err != nil {
			return err
		}
		if err := c.loadPending(); err != nil {
			return err
		}
		if err := c.reconcileActions(ctx); err != nil {
			return err
		}
		c.mu.Lock()
		c.poison = nil
		c.mu.Unlock()
		return nil
	})
}

func (c *Coordinator) Start(ctx context.Context) error {
	c.dispatch.Lock()
	defer c.dispatch.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrUnavailable
	}
	if c.started {
		return errors.New("conversation: coordinator already started")
	}
	ctx, c.cancel = context.WithCancel(ctx)
	c.started = true
	go c.run(ctx)
	return nil
}

func (c *Coordinator) Close() error {
	c.closeOnce.Do(func() {
		c.dispatch.Lock()
		c.mu.Lock()
		c.closed = true
		started := c.started
		endpoint := c.endpoint
		if c.cancel != nil {
			c.cancel()
		}
		c.mu.Unlock()
		c.dispatch.Unlock()
		var endpointErr error
		if endpoint != nil {
			endpointErr = endpoint.closeTransport()
		}
		if started {
			<-c.done
		}
		c.closeErr = errors.Join(endpointErr, c.write(func() error { return c.owner.Close() }))
	})
	return c.closeErr
}

// changed tells the change hook that View or Status may now answer
// differently. Called after the publication, never under mu.
func (c *Coordinator) changed() {
	if c.opts.OnChange != nil {
		c.opts.OnChange()
	}
}

func (c *Coordinator) notify() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Coordinator) available() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || !c.started {
		return ErrUnavailable
	}
	if c.poison != nil {
		return fmt.Errorf("conversation: reconciliation required: %w", c.poison)
	}
	return nil
}

func (c *Coordinator) Submit(requestID, text string) (Turn, error) {
	var turn Turn
	err := c.write(func() error {
		if err := c.available(); err != nil {
			return err
		}
		var err error
		turn, err = c.store.Accept(requestID, text, time.Now().UTC())
		if err != nil && !errors.Is(err, ErrInvalidInput) && !errors.Is(err, ErrConflict) {
			c.fail(err)
		}
		return err
	})
	// A retry also wakes reconciliation; it does not acknowledge or queue a
	// message while the service is unhealthy. The draft keeps its request ID.
	c.notify()
	if err == nil {
		c.changed()
	}
	return turn, err
}

func (c *Coordinator) Status() CoordinatorStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	status := CoordinatorStatus{State: "ready"}
	if c.closed || !c.started {
		status.State = "unavailable"
	}
	if c.poison != nil {
		status.State = "reconciliation required"
		status.Error = c.poison.Error()
	}
	var events []Event
	if a := c.active; a != nil {
		status.TurnID = a.turn.Reference.ID
		events = a.events
	} else if c.waiting != nil {
		status.TurnID = c.waiting.Reference.ID
		events = c.waiting.Events
	}
	if events != nil {
		status.State = "waiting"
		for _, e := range events {
			if e.Kind == Status {
				var p TurnStatus
				_ = json.Unmarshal(e.Payload, &p)
				status.State, status.Detail, status.RetryAt = p.State, p.Detail, p.RetryAt
				if p.Backend != "" {
					status.Backend, status.Model = p.Backend, p.Model
				}
			}
			if e.Kind == Selection {
				var p AgentSelection
				_ = json.Unmarshal(e.Payload, &p)
				status.Backend, status.Model = p.Backend, p.Model
				if p.SessionID != "" {
					status.State = "replying"
					status.Detail, status.RetryAt = "", time.Time{}
				}
			}
		}
		if c.active != nil && c.active.stopping {
			status.State = "stopping"
		}
	}
	if c.poison != nil {
		status.State = "reconciliation required"
	}
	return status
}

func cloneEvents(events []Event) []Event {
	out := slices.Clone(events)
	for i := range out {
		out[i].Payload = slices.Clone(out[i].Payload)
	}
	return out
}

func (c *Coordinator) Read(id string) (Turn, error) {
	turn, err := c.store.Read(id)
	if err != nil {
		return Turn{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if a := c.active; a != nil && a.turn.Reference.ID == id && len(a.events) > len(turn.Events) {
		turn.Events = cloneEvents(a.events)
	}
	return turn, nil
}

// Cancel takes effect at the same short boundary as an action. The worker is
// stopped and drained; a handed-off coding run has a separate owner/lifetime.
func (c *Coordinator) Cancel(id string) error {
	c.dispatch.Lock()
	defer c.dispatch.Unlock()
	return c.write(func() error {
		if err := c.available(); err != nil {
			return err
		}
		c.mu.Lock()
		if a := c.active; a != nil && a.turn.Reference.ID == id {
			a.stopping = true
			a.cancel()
			c.mu.Unlock()
			c.changed()
			return nil
		}
		c.mu.Unlock()
		turn, err := c.store.Read(id)
		if err != nil {
			return err
		}
		if turn.Sealed() {
			return nil
		}
		spool, err := c.owner.BeginSpool(c.store, id)
		if err != nil {
			return err
		}
		defer spool.Close()
		if _, err := spool.Append(time.Now().UTC(), Terminal, TurnStatus{State: "cancelled", Detail: "cancelled before execution"}); err != nil {
			return err
		}
		err = c.store.Checkpoint(id, spool.Events(), nil)
		if err == nil {
			c.mu.Lock()
			if c.waiting != nil && c.waiting.Reference.ID == id {
				c.waiting = nil
			}
			c.mu.Unlock()
			c.notify()
			c.changed()
		} else {
			c.Inhibit(err)
		}
		return err
	})
}

func (c *Coordinator) fail(err error) {
	c.mu.Lock()
	c.poison = err
	if a := c.active; a != nil {
		a.cancel()
	}
	c.mu.Unlock()
	c.changed()
}

// emitLocked is called under the short journal-write gate, never under mu.
func (c *Coordinator) emitLocked(a *activeTurn, kind string, payload any) error {
	event, err := a.spool.Append(time.Now().UTC(), kind, payload)
	if err != nil {
		c.fail(err)
		return err
	}
	events := a.spool.view()
	c.mu.Lock()
	a.events = events // publish only after the spool boundary is fsynced
	poisoned := c.poison != nil
	c.mu.Unlock()
	if poisoned {
		return errors.New("conversation: reconciliation required")
	}
	if kind == Assistant {
		var message Message
		_ = json.Unmarshal(event.Payload, &message)
		if message.Partial {
			// The fsynced spool is the publication boundary for text deltas.
			// Completed messages/tools/status flush the suffix in one journal
			// checkpoint; streaming must never create a commit for each token.
			c.changed()
			return nil
		}
	}
	if err := c.store.Checkpoint(a.turn.Reference.ID, events, nil); err != nil {
		c.fail(err)
		return err
	}
	c.changed()
	return nil
}

func (c *Coordinator) emit(a *activeTurn, kind string, payload any) error {
	switch kind {
	case Selection, Assistant, ToolCall, ToolResult, Compaction, SessionReplacement, Status:
	default:
		return errors.New("conversation: worker cannot author this event kind")
	}
	return c.write(func() error {
		c.mu.Lock()
		valid := c.active == a
		c.mu.Unlock()
		if !valid {
			return ErrExpired
		}
		return c.emitLocked(a, kind, payload)
	})
}

func (c *Coordinator) next() (Turn, error) {
	head, state, err := c.store.snapshot()
	if err != nil {
		return Turn{}, err
	}
	for _, ref := range state.Turns {
		if ref.Sequence <= c.cursor {
			continue
		}
		turn, err := readTurn(c.store.Root, head, ref)
		if err != nil {
			return Turn{}, err
		}
		if turn.Sealed() {
			c.cursor = ref.Sequence
			continue
		}
		return turn, nil
	}
	return Turn{}, nil
}

func (c *Coordinator) run(ctx context.Context) {
	defer close(c.done)
	for {
		if ctx.Err() != nil {
			return
		}
		c.dispatch.Lock()
		if err := c.available(); err != nil {
			c.dispatch.Unlock()
			if !c.repair(ctx) {
				return
			}
			continue
		}
		turn, err := c.next()
		if err != nil {
			c.dispatch.Unlock()
			c.fail(err)
			continue
		}
		if turn.Reference.ID == "" {
			c.dispatch.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-c.wake:
				continue
			case <-c.fault:
				continue
			}
		}
		spool, err := c.owner.BeginSpool(c.store, turn.Reference.ID)
		if err != nil {
			c.dispatch.Unlock()
			c.fail(err)
			continue
		}
		// The existing occupied quota budget is six hours; a subsequent ordinary
		// headless turn is bounded to three. The process cannot outlive both.
		workCtx, cancel := context.WithTimeout(ctx, 9*time.Hour)
		a := &activeTurn{turn: turn, generation: randomID(), cancel: cancel, spool: spool}
		var state State
		var pending []PendingAction
		// Recovery may finish while the spool is being published. Read both
		// sides of worker admission under the same gate as RefreshActions.
		err = c.write(func() error {
			if err := c.available(); err != nil {
				return err
			}
			var err error
			state, err = c.store.Snapshot()
			if err != nil {
				return err
			}
			c.mu.Lock()
			a.events = spool.view()
			c.active = a
			c.waiting = nil
			pending = slices.Clone(c.pending)
			c.mu.Unlock()
			return nil
		})
		c.dispatch.Unlock()
		if err != nil {
			cancel()
			c.fail(errors.Join(err, spool.Close()))
			continue
		}
		c.changed()
		result, workErr := c.opts.Worker(workCtx, Execution{Turn: turn, Generation: a.generation, Native: state.Native, Pending: pending}, func(kind string, payload any) error { return c.emit(a, kind, payload) })
		cancelled := workCtx.Err()
		cancel()
		retry := false
		c.dispatch.Lock()
		finishErr := c.write(func() error {
			c.mu.Lock()
			stopping, poisonErr := a.stopping, c.poison
			poisoned := poisonErr != nil
			c.mu.Unlock()
			if result.Wait != nil && workErr == nil && cancelled == nil && !stopping && !poisoned {
				if result.Wait.State != "waiting" || executionStarted(a.spool.Events()) {
					workErr = errors.New("conversation: invalid admission deferral")
				} else {
					events := a.spool.Events()
					last := events[len(events)-1]
					unchanged := false
					if last.Kind == Status {
						var previous TurnStatus
						_ = json.Unmarshal(last.Payload, &previous)
						unchanged = sameJSON(previous, *result.Wait)
					}
					if unchanged {
						retry = true
					} else if err := c.emitLocked(a, Status, *result.Wait); err == nil {
						retry = true
					}
				}
			}
			// A shutdown during admission has not spent this message. Preserve
			// its waiting evidence for the next serve rather than fabricating a turn.
			if cancelled != nil && !stopping && !poisoned && !executionStarted(a.spool.Events()) {
				retry = true
			}
			if !retry {
				if workErr == nil && result.Wait == nil && !executionStarted(a.spool.Events()) {
					workErr = errors.New("conversation: worker returned without executing a turn")
				}
				status := TurnStatus{State: "completed"}
				if workErr != nil {
					status = TurnStatus{State: "failed", Detail: workErr.Error()}
				}
				if cancelled != nil {
					status = TurnStatus{State: "interrupted", Detail: cancelled.Error()}
				}
				if stopping {
					status = TurnStatus{State: "cancelled", Detail: "reply stopped; handed-off runs retain their own controls"}
				}
				if poisoned {
					status = TurnStatus{State: "interrupted", Detail: "checkpoint/action outcome requires reconciliation: " + poisonErr.Error()}
				}
				at := time.Now().UTC()
				_, err := a.spool.Append(at, Terminal, status)
				if errors.Is(err, errIncompleteTurn) {
					// The provider ended successfully with an unfinished exchange.
					// Validation refused completion before writing to the spool.
					status = TurnStatus{State: "failed", Detail: err.Error()}
					_, err = a.spool.Append(at, Terminal, status)
				}
				if err != nil {
					c.fail(err)
				} else {
					events := a.spool.view()
					c.mu.Lock()
					a.events = events
					c.mu.Unlock()
					if !poisoned {
						n := result.Native
						if status.State != "completed" {
							n = nil
						}
						if err := c.store.checkpoint(turn.Reference.ID, events, n, state.NextAcceptance); err != nil {
							c.fail(err)
						}
					}
				}
				c.cursor = turn.Reference.Sequence
			}
			return nil
		})
		if finishErr != nil {
			c.fail(finishErr)
		}
		if err := spool.Close(); err != nil {
			c.fail(err)
		}
		c.mu.Lock()
		poisoned := c.poison != nil
		if !poisoned {
			c.active = nil
			c.waiting = nil
			if retry {
				waiting := a.turn
				waiting.Events = cloneEvents(a.events)
				c.waiting = &waiting
			}
		}
		// Until recovery commits the suffix, keep it reachable by the owning
		// endpoint even though its worker has drained and lost authority.
		c.mu.Unlock()
		c.dispatch.Unlock()
		c.changed()
		if poisoned {
			continue
		}
		if ctx.Err() == nil {
			if err := c.RefreshActions(ctx); err != nil {
				continue
			}
		}
		if retry {
			if ctx.Err() != nil {
				return
			}
			// Re-read configuration at least once a minute. The worker receives the
			// durable waiting evidence and suppresses unchanged provider quota probes.
			wait := time.Minute
			if result.Wait.RetryAt.After(time.Now()) {
				wait = min(wait, time.Until(result.Wait.RetryAt))
			}
			if result.RecheckAt.After(time.Now()) {
				wait = min(wait, time.Until(result.RecheckAt))
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-c.wake:
				timer.Stop()
			}
		}
	}
}

func uncertain(state string) bool {
	return state == "" || state == "unknown" || state == "launch status unknown" || state == "launching" || state == "waiting for quota"
}

func (c *Coordinator) loadPending() error {
	head, state, err := c.store.snapshot()
	if err != nil {
		return err
	}
	intents, latest := map[string]Action{}, map[string]Action{}
	var order []string
	for _, ref := range state.Turns {
		turn, err := readTurn(c.store.Root, head, ref)
		if err != nil {
			return err
		}
		if ref.Kind == Recovery {
			var link RecoveryMessage
			if err := json.Unmarshal(turn.Events[0].Payload, &link); err != nil {
				return err
			}
			key := link.OriginTurn + "/" + link.Action.ID
			original := link.Action
			original.Outcome, original.Reference, original.Detail = "", "", ""
			intent, found := intents[key]
			if !found || !sameJSON(intent, original) {
				return fmt.Errorf("%w: recovery has no matching original intent", ErrMalformed)
			}
			latest[key] = link.Action
			continue
		}
		for _, e := range turn.Events {
			if e.Kind != ActionIntent && e.Kind != ActionOutcome {
				continue
			}
			var action Action
			_ = json.Unmarshal(e.Payload, &action)
			key := ref.ID + "/" + action.ID
			if e.Kind == ActionIntent {
				order = append(order, key)
				intents[key] = action
			}
			latest[key] = action
		}
	}
	launchNeedsUpdate := map[string]bool{}
	for _, id := range state.Launches {
		l, err := readLaunch(c.store.Root, head, id)
		if err != nil {
			return err
		}
		key := l.Origin.Turn + "/" + l.Origin.Action
		report := l.Report()
		previous := latest[key]
		launchNeedsUpdate[key] = !l.Settled() || previous.Outcome != report.State || previous.Reference != report.Reference || previous.Detail != report.Detail
	}
	var pending []PendingAction
	for _, key := range order {
		if action := latest[key]; uncertain(action.Outcome) || launchNeedsUpdate[key] {
			turnID, _, _ := strings.Cut(key, "/")
			pending = append(pending, PendingAction{TurnID: turnID, Action: action})
		}
	}
	c.mu.Lock()
	c.pending = pending
	c.mu.Unlock()
	return nil
}

// Do is reachable only through the scoped worker bridge. Handlers are a named
// allowlist, not a shell/file-write escape hatch. Intents precede every effect;
// a failed outcome checkpoint poisons mutation authority until reconciliation.
func (c *Coordinator) Do(ctx context.Context, generation string, action Action) (ActionResult, error) {
	var result ActionResult
	err := c.write(func() error {
		if err := c.available(); err != nil {
			return err
		}
		c.mu.Lock()
		a := c.active
		valid := a != nil && a.generation == generation && !a.stopping
		pending := slices.Clone(c.pending)
		c.mu.Unlock()
		if !valid || !executionStarted(a.events) {
			return ErrExpired
		}
		var message OperatorMessage
		_ = json.Unmarshal(a.turn.Events[0].Payload, &message)
		if action.MessageID != message.MessageID || action.Outcome != "" || action.Reference != "" || action.Detail != "" {
			return ErrExpired
		}
		tool, registered := c.opts.Catalog.Lookup(action.Kind)
		if !registered || tool.Apply == nil {
			return errors.New("conversation: unsupported action")
		}
		if err := validateAction(tool, action); err != nil {
			return err
		}
		for _, e := range a.spool.Events() {
			if e.Kind != ActionIntent && e.Kind != ActionOutcome {
				continue
			}
			var prior Action
			_ = json.Unmarshal(e.Payload, &prior)
			if prior.ID != action.ID {
				continue
			}
			intent := prior
			intent.Outcome, intent.Reference, intent.Detail = "", "", ""
			if !sameJSON(intent, action) {
				return ErrConflict
			}
			if e.Kind == ActionOutcome {
				result = ActionResult{State: prior.Outcome, Reference: prior.Reference, Detail: prior.Detail}
				return nil
			}
			// Find its outcome before deciding an intent is unresolved.
			result.State = "unresolved"
		}
		if result.State == "unresolved" {
			return ErrUnresolved
		}
		for _, p := range pending {
			if p.Action.Kind == action.Kind && p.Action.Target == action.Target && uncertain(p.Action.Outcome) {
				return ErrUnresolved
			}
		}
		if err := c.emitLocked(a, ActionIntent, action); err != nil {
			return err
		}
		state, err := c.store.Snapshot()
		if err != nil {
			c.fail(err)
			return err
		}
		result, err = tool.Apply(ctx, action, &actionorigin.Origin{Conversation: state.ID, Turn: a.turn.Reference.ID, Message: message.MessageID, Action: action.ID})
		if err != nil {
			c.fail(err)
			return err
		}
		if result.State == "" {
			err = errors.New("conversation: action returned no outcome")
			c.fail(err)
			return err
		}
		outcome := action
		outcome.Outcome, outcome.Reference = result.State, result.Reference
		outcome.Detail = result.Detail
		if err := c.emitLocked(a, ActionOutcome, outcome); err != nil {
			return err
		}
		if uncertain(result.State) {
			c.mu.Lock()
			c.pending = append(c.pending, PendingAction{TurnID: a.turn.Reference.ID, Action: outcome})
			c.mu.Unlock()
		}
		return nil
	})
	return result, err
}

// Inhibit preserves mutation refusal after an asynchronous journal failure.
func (c *Coordinator) Inhibit(err error) {
	if err == nil {
		return
	}
	c.fail(err)
	select {
	case c.fault <- struct{}{}:
	default:
	}
}
