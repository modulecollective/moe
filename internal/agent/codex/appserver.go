package codex

// The app-server client live delivery uses: a WebSocket over the stage's
// per-session unix socket (the socket speaks HTTP upgrade then JSON-RPC
// text frames, not line-delimited JSON), just enough of RFC 6455 for one
// client — masked text frames out; text, continuation, ping and close in.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsConn is one client WebSocket.
type wsConn struct {
	c   net.Conn
	r   *bufio.Reader
	wmu sync.Mutex
}

// dialWS opens a WebSocket to the app-server listening on a unix socket.
func dialWS(ctx context.Context, socket string) (*wsConn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	return handshakeWS(ctx, c)
}

// handshakeWS upgrades an open connection to a client WebSocket.
func handshakeWS(ctx context.Context, c net.Conn) (*wsConn, error) {
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		c.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	req := "GET / HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if deadline, ok := ctx.Deadline(); ok {
		c.SetDeadline(deadline)
	}
	if _, err := io.WriteString(c, req); err != nil {
		c.Close()
		return nil, err
	}
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodGet})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("websocket handshake: %w", err)
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		c.Close()
		return nil, fmt.Errorf("websocket handshake: %s", resp.Status)
	}
	c.SetDeadline(time.Time{})
	return &wsConn{c: c, r: r}, nil
}

func (w *wsConn) writeFrame(op byte, payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	hdr := []byte{0x80 | op}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	hdr = append(hdr, mask[:]...)
	body := make([]byte, n)
	for i := range payload {
		body[i] = payload[i] ^ mask[i%4]
	}
	_, err := w.c.Write(append(hdr, body...))
	return err
}

// readMessage returns the next complete text message, answering pings
// on the way. A close frame or a broken connection is an error.
func (w *wsConn) readMessage() ([]byte, error) {
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.r, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0f
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		var mask []byte
		if h[1]&0x80 != 0 {
			mask = make([]byte, 4)
			if _, err := io.ReadFull(w.r, mask); err != nil {
				return nil, err
			}
		}
		if n > 64<<20 {
			return nil, errors.New("websocket: frame too large")
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(w.r, payload); err != nil {
			return nil, err
		}
		for i := range payload {
			if mask != nil {
				payload[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			if err := w.writeFrame(0xA, payload); err != nil {
				return nil, err
			}
			continue
		case 0xA:
			continue
		case 0x0, 0x1, 0x2:
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		}
	}
}

func (w *wsConn) Close() error {
	_ = w.writeFrame(0x8, nil)
	return w.c.Close()
}

// rpcClient is a JSON-RPC client on one app-server connection. Server
// notifications and server-initiated requests are read and dropped: a
// delivery client only asks.
type rpcClient struct {
	ws      *wsConn
	mu      sync.Mutex
	next    int
	waiting map[int]chan rpcResponse
	done    chan struct{}
	err     error
}

type rpcResponse struct {
	ID     *int            `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// dialAppServer connects and initializes a client named clientName.
func dialAppServer(ctx context.Context, socket, clientName string) (*rpcClient, error) {
	ws, err := dialWS(ctx, socket)
	if err != nil {
		return nil, err
	}
	return startRPC(ctx, ws, clientName)
}

// startRPC runs the JSON-RPC client on ws and initializes it.
func startRPC(ctx context.Context, ws *wsConn, clientName string) (*rpcClient, error) {
	c := &rpcClient{ws: ws, waiting: map[int]chan rpcResponse{}, done: make(chan struct{})}
	go c.readLoop()
	if _, err := c.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": clientName, "version": "1"}}); err != nil {
		c.Close()
		return nil, err
	}
	if err := c.notify("initialized", nil); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *rpcClient) readLoop() {
	defer close(c.done)
	for {
		raw, err := c.ws.readMessage()
		if err != nil {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()
			return
		}
		var r rpcResponse
		if json.Unmarshal(raw, &r) != nil || r.ID == nil || r.Method != "" {
			continue
		}
		c.mu.Lock()
		ch := c.waiting[*r.ID]
		delete(c.waiting, *r.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- r
		}
	}
}

func (c *rpcClient) notify(method string, params any) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return err
	}
	return c.ws.writeFrame(0x1, body)
}

// call sends one request and waits for its response.
func (c *rpcClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan rpcResponse, 1)
	c.waiting[id] = ch
	c.mu.Unlock()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := c.ws.writeFrame(0x1, body); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if r.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, r.Error.Message)
		}
		return r.Result, nil
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return nil, fmt.Errorf("%s: connection closed: %v", method, c.err)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *rpcClient) Close() error { return c.ws.Close() }

// stageThread is the session's thread and, when a turn is running, that
// turn's id.
type stageThread struct {
	ID         string
	ActiveTurn string
}

// findStageThread picks the stage's thread among the loaded ones: not
// ephemeral (the server lists an ephemeral one beside it), and the one
// whose working directory is the session's.
func (c *rpcClient) findStageThread(ctx context.Context, cwd string) (stageThread, error) {
	raw, err := c.call(ctx, "thread/loaded/list", map[string]any{})
	if err != nil {
		return stageThread{}, err
	}
	var list struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return stageThread{}, err
	}
	for _, id := range list.Data {
		raw, err := c.call(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": true})
		if err != nil {
			continue // an ephemeral thread refuses includeTurns
		}
		var read struct {
			Thread struct {
				ID        string `json:"id"`
				Cwd       string `json:"cwd"`
				Ephemeral bool   `json:"ephemeral"`
				Status    struct {
					Type string `json:"type"`
				} `json:"status"`
				Turns []struct {
					ID     string `json:"id"`
					Status string `json:"status"`
				} `json:"turns"`
			} `json:"thread"`
		}
		if err := json.Unmarshal(raw, &read); err != nil || read.Thread.Ephemeral {
			continue
		}
		if cwd != "" && read.Thread.Cwd != "" && !sameDir(read.Thread.Cwd, cwd) {
			continue
		}
		t := stageThread{ID: read.Thread.ID}
		if read.Thread.Status.Type == "active" {
			for i := len(read.Thread.Turns) - 1; i >= 0; i-- {
				if read.Thread.Turns[i].Status == "inProgress" {
					t.ActiveTurn = read.Thread.Turns[i].ID
					break
				}
			}
		}
		return t, nil
	}
	return stageThread{}, errNoThread
}

var errNoThread = errors.New("no stage thread loaded yet")

func sameDir(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// handOver gives the session text: a new turn when the thread is idle,
// a steer into the running turn when it is working. The reply is the
// agent's acknowledgment.
func (c *rpcClient) handOver(ctx context.Context, cwd, text string) error {
	t, err := c.findStageThread(ctx, cwd)
	if err != nil {
		return err
	}
	input := []map[string]any{{"type": "text", "text": text}}
	if t.ActiveTurn != "" {
		_, err = c.call(ctx, "turn/steer", map[string]any{"threadId": t.ID, "expectedTurnId": t.ActiveTurn, "input": input})
		if err == nil {
			return nil
		}
		// The turn may have ended between the read and the steer: start one.
	}
	_, err = c.call(ctx, "turn/start", map[string]any{"threadId": t.ID, "input": input})
	return err
}
