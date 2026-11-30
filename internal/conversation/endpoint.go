package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"
)

const maxLocalFrame = 1 << 20
const maxEventPage = 64 << 10

type requestFrame struct {
	Version int             `json:"version"`
	Root    string          `json:"root"`
	Op      string          `json:"op"`
	Body    json.RawMessage `json:"body"`
}

type replyFrame struct {
	Version int             `json:"version"`
	Root    string          `json:"root"`
	OK      bool            `json:"ok"`
	Error   string          `json:"error,omitempty"`
	Code    string          `json:"code,omitempty"`
	Body    json.RawMessage `json:"body,omitempty"`
}

type SubmitRequest struct {
	RequestID string `json:"request_id"`
	Text      string `json:"text"`
}
type TurnRequest struct {
	TurnID string `json:"turn_id"`
}
type PageRequest struct {
	Before uint64 `json:"before"`
	Limit  int    `json:"limit"`
}
type EventsRequest struct {
	TurnID string `json:"turn_id"`
	After  uint64 `json:"after"`
	Limit  int    `json:"limit"`
}
type EventsPage struct {
	Reference Reference `json:"reference"`
	Events    []Event   `json:"events"`
	More      bool      `json:"more"`
}
type EventRequest struct {
	TurnID   string `json:"turn_id"`
	Sequence uint64 `json:"sequence"`
	Offset   int    `json:"offset"`
	Limit    int    `json:"limit"`
}
type EventPage struct {
	Data string `json:"data"`
	Next int    `json:"next"`
	Done bool   `json:"done"`
}
type ActionRequest struct {
	Generation string `json:"generation"`
	Action     Action `json:"action"`
}

func EndpointPath(root string) string {
	return filepath.Join(root, ".moe", "conversation", "endpoint.sock")
}

// Private transport seams use the same in-memory socket namespace as runsock
// tests. Production always uses a private filesystem Unix socket under .moe/.
var listenEndpoint = listenLocal
var dialEndpoint = dialLocal

type Endpoint struct {
	coordinator *Coordinator
	listener    net.Listener
	path        string
	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	closed      bool
	wg          sync.WaitGroup
	once        sync.Once
	closeErr    error
}

// ListenEndpoint binds before execution starts. The coordinator lifetime guard
// authorizes removal of a dead predecessor's socket, never another live owner's.
func ListenEndpoint(c *Coordinator) (*Endpoint, error) {
	c.dispatch.Lock()
	defer c.dispatch.Unlock()
	c.mu.Lock()
	unavailable := c.closed || c.started || c.endpoint != nil
	c.mu.Unlock()
	if unavailable {
		return nil, errors.New("conversation: endpoint must bind once before execution starts")
	}
	if err := c.owner.check(c.store); err != nil {
		return nil, err
	}
	path := EndpointPath(c.store.Root)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := listenEndpoint(path)
	if err != nil {
		return nil, fmt.Errorf("conversation: bind local endpoint: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	e := &Endpoint{coordinator: c, listener: ln, path: path, conns: map[net.Conn]struct{}{}}
	c.mu.Lock()
	c.endpoint = e
	c.mu.Unlock()
	e.wg.Go(e.accept)
	return e, nil
}

func (e *Endpoint) accept() {
	for {
		conn, err := e.listener.Accept()
		if err != nil {
			return
		}
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			conn.Close()
			return
		}
		e.conns[conn] = struct{}{}
		e.wg.Go(func() {
			defer func() { conn.Close(); e.mu.Lock(); delete(e.conns, conn); e.mu.Unlock() }()
			e.handle(conn)
		})
		e.mu.Unlock()
	}
}

func (e *Endpoint) Close() error { return e.coordinator.Close() }

func (e *Endpoint) closeTransport() error {
	e.once.Do(func() {
		e.mu.Lock()
		e.closed = true
		e.listener.Close()
		for conn := range e.conns {
			conn.Close()
		}
		e.mu.Unlock()
		e.wg.Wait()
		removeErr := os.Remove(e.path)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		e.closeErr = removeErr
	})
	return e.closeErr
}

func readFrame(r io.Reader, dst any) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), maxLocalFrame)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return err
		}
		return io.ErrUnexpectedEOF
	}
	return decode(scanner.Bytes(), dst)
}

func localError(err error) string {
	switch {
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrInvalidInput):
		return "invalid"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrSealed):
		return "sealed"
	case errors.Is(err, ErrExpired):
		return "expired"
	case errors.Is(err, ErrUnresolved):
		return "unresolved"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	default:
		return "error"
	}
}

func (e *Endpoint) handle(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	var req requestFrame
	reply := replyFrame{Version: Version, Root: e.coordinator.store.Root}
	var result any
	err := readFrame(conn, &req)
	if err == nil {
		if req.Version != Version || req.Root != e.coordinator.store.Root {
			err = errors.New("conversation: local protocol identity mismatch")
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			result, err = e.call(ctx, req.Op, req.Body)
			cancel()
		}
	}
	if err == nil {
		reply.Body, err = json.Marshal(result)
	}
	if err != nil {
		reply.Code, reply.Error = localError(err), err.Error()
	} else {
		reply.OK = true
	}
	body, err := json.Marshal(reply)
	if err != nil {
		return
	}
	if len(body) >= maxLocalFrame {
		body, _ = json.Marshal(replyFrame{Version: Version, Root: e.coordinator.store.Root, Code: "oversized", Error: "conversation: response exceeds local frame; use smaller event pages or event byte chunks"})
	}
	_, _ = conn.Write(append(body, '\n'))
}

func (e *Endpoint) call(ctx context.Context, op string, body json.RawMessage) (any, error) {
	c := e.coordinator
	switch op {
	case "submit":
		var p SubmitRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		turn, err := c.Submit(p.RequestID, p.Text)
		return turn.Reference, err
	case "cancel":
		var p TurnRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		return nil, c.Cancel(p.TurnID)
	case "status":
		if err := decode(body, &struct{}{}); err != nil {
			return nil, err
		}
		return c.Status(), nil
	case "page":
		var p PageRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		return c.store.Index(p.Before, p.Limit)
	case "search":
		var p SearchRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		return c.store.Search(p)
	case "view":
		var p EventsRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		return c.View(p)
	case "events":
		var p EventsRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		return c.Events(p)
	case "event":
		var p EventRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		return c.EventChunk(p)
	case "action":
		var p ActionRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		return c.Do(ctx, p.Generation, p.Action)
	case "read_tool":
		var p ReadToolRequest
		if err := decode(body, &p); err != nil {
			return nil, err
		}
		return c.ReadTool(ctx, p)
	default:
		return nil, errors.New("conversation: unsupported local operation")
	}
}

// Events returns an append-only suffix. Slow clients can page old output without
// requiring an unbounded frame or losing their own scroll/selection state.
func (c *Coordinator) Events(p EventsRequest) (EventsPage, error) {
	if p.Limit < 1 || p.Limit > 100 {
		return EventsPage{}, errors.New("conversation: event page size must be 1..100")
	}
	turn, err := c.Read(p.TurnID)
	if err != nil {
		return EventsPage{}, err
	}
	if p.After > uint64(len(turn.Events)) {
		return EventsPage{}, ErrConflict
	}
	end := min(len(turn.Events), int(p.After)+p.Limit)
	return EventsPage{Reference: turn.Reference, Events: turn.Events[int(p.After):end], More: end < len(turn.Events)}, nil
}

// EventChunk retrieves the original JSON for one event, including oversized tool
// results. Cursors count UTF-8 bytes and always end at a rune boundary.
func (c *Coordinator) EventChunk(p EventRequest) (EventPage, error) {
	if p.Limit < 1 || p.Limit > maxEventPage || p.Offset < 0 || p.Sequence == 0 {
		return EventPage{}, errors.New("conversation: invalid event chunk cursor/size")
	}
	turn, err := c.Read(p.TurnID)
	if err != nil {
		return EventPage{}, err
	}
	return eventChunk(turn, p)
}

func (s *Store) EventChunk(p EventRequest) (EventPage, error) {
	if p.Limit < 1 || p.Limit > maxEventPage || p.Offset < 0 || p.Sequence == 0 {
		return EventPage{}, errors.New("conversation: invalid event chunk cursor/size")
	}
	turn, err := s.Read(p.TurnID)
	if err != nil {
		return EventPage{}, err
	}
	return eventChunk(turn, p)
}
func eventChunk(turn Turn, p EventRequest) (EventPage, error) {
	if p.Sequence > uint64(len(turn.Events)) {
		return EventPage{}, errors.New("conversation: unknown event sequence")
	}
	body, err := json.Marshal(turn.Events[p.Sequence-1])
	if err != nil {
		return EventPage{}, err
	}
	if p.Offset > len(body) || (p.Offset < len(body) && !utf8.RuneStart(body[p.Offset])) {
		return EventPage{}, ErrConflict
	}
	end := min(len(body), p.Offset+p.Limit)
	for end < len(body) && end > p.Offset && !utf8.RuneStart(body[end]) {
		end--
	}
	if end == p.Offset && end < len(body) {
		return EventPage{}, errors.New("conversation: chunk size cannot contain the next UTF-8 rune")
	}
	return EventPage{Data: string(body[p.Offset:end]), Next: end, Done: end == len(body)}, nil
}

// Client never creates runtime directories, queues drafts or starts a coordinator.
// Missing/stopped serve is an explicit unavailable result; callers keep the draft.
type Client struct{ Root string }

func (c Client) Call(ctx context.Context, op string, request, response any) error {
	root, err := LiveRoot(c.Root)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	conn, err := dialEndpoint(ctx, EndpointPath(root))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer conn.Close()
	deadline := time.Now().Add(time.Minute)
	if d, ok := ctx.Deadline(); ok {
		deadline = minTime(d, deadline)
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	frame, err := json.Marshal(requestFrame{Version: Version, Root: root, Op: op, Body: body})
	if err != nil {
		return err
	}
	if len(frame) >= maxLocalFrame {
		return errors.New("conversation: local request exceeds frame limit")
	}
	if _, err := conn.Write(append(frame, '\n')); err != nil {
		return err
	}
	var reply replyFrame
	if err := readFrame(conn, &reply); err != nil {
		return err
	}
	if reply.Version != Version || reply.Root != root {
		return errors.New("conversation: invalid local reply identity")
	}
	if !reply.OK {
		var cause error
		switch reply.Code {
		case "not_found":
			cause = ErrNotFound
		case "invalid":
			cause = ErrInvalidInput
		case "conflict":
			cause = ErrConflict
		case "sealed":
			cause = ErrSealed
		case "expired":
			cause = ErrExpired
		case "unresolved":
			cause = ErrUnresolved
		case "unavailable":
			cause = ErrUnavailable
		}
		if cause != nil {
			return fmt.Errorf("%w: %s", cause, reply.Error)
		}
		return errors.New(reply.Error)
	}
	if response == nil {
		return nil
	}
	return decode(reply.Body, response)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// SetLocalTransport installs a process-start transport adapter. Like runsock's
// transport seam, it lets orchestration tests run over an in-memory namespace
// where the agent sandbox refuses local sockets. Restore after joining owners.
func SetLocalTransport(listen func(string) (net.Listener, error), dial func(context.Context, string) (net.Conn, error)) func() {
	previousListen, previousDial := listenEndpoint, dialEndpoint
	listenEndpoint, dialEndpoint = listen, dial
	return func() { listenEndpoint, dialEndpoint = previousListen, previousDial }
}
