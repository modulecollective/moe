package codex

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
)

// A remote TUI refuses --add-dir, so the remote argv grants the clone
// and every add-dir in the permissions profile instead; the server takes
// the same -c overrides plus a pinned approval policy; the TUI attaches
// with --remote and drops --no-daemon.
func TestRemoteArgsMoveAddDirsIntoTheProfile(t *testing.T) {
	r := agent.Request{
		Root: "/b", ClonePath: "/b/clone", AddDirs: []string{"/tmp/moe-home"},
		Prompt: "system", InitialPrompt: "go", NewSession: true,
	}
	embedded := strings.Join(executeArgs(r), " ")
	if !strings.Contains(embedded, "--add-dir /b/clone") || !strings.Contains(embedded, gitWritableProfile) {
		t.Fatalf("embedded argv changed: %s", embedded)
	}

	remote := interactiveArgs(r, true)
	if slices.Contains(remote, "--add-dir") {
		t.Fatalf("remote argv carries --add-dir: %v", remote)
	}
	profile := gitWritableProfileRoots([]string{"/b/clone", "/tmp/moe-home"})
	if !slices.Contains(remote, profile) {
		t.Fatalf("remote argv lacks the rooted profile %q: %v", profile, remote)
	}
	for _, want := range []string{
		`":workspace_roots" = { "." = "write", ".git" = "write" }`,
		`"/b/clone" = { "." = "write", ".git" = "write" }`,
		`"/tmp/moe-home" = { "." = "write", ".git" = "write" } }`,
	} {
		if !strings.Contains(profile, want) {
			t.Errorf("profile missing %q: %s", want, profile)
		}
	}
	if got := gitWritableProfileRoots([]string{`/odd"path\x`}); !strings.Contains(got, `"/odd\"path\\x"`) {
		t.Errorf("root not TOML-quoted: %s", got)
	}

	tui := remoteArgs(remote, "/s/app.sock")
	if tui[0] != "--remote" || tui[1] != "unix:///s/app.sock" || slices.Contains(tui, "--no-daemon") {
		t.Fatalf("tui argv = %v", tui)
	}
	if tui[len(tui)-1] != "go" {
		t.Fatalf("initial prompt not last: %v", tui)
	}
	server := serverArgs(remote, "/s/app.sock")
	if strings.Join(server[:3], " ") != "app-server --listen unix:///s/app.sock" {
		t.Fatalf("server argv = %v", server)
	}
	var overrides []string
	for i, a := range server {
		if a == "-c" {
			overrides = append(overrides, server[i+1])
		} else if i >= 3 && (i == 0 || server[i-1] != "-c") {
			t.Errorf("server argv carries a non-override %q", a)
		}
	}
	for _, want := range []string{profile, "default_permissions=moe-workspace-git", `approval_policy="never"`} {
		if !slices.Contains(overrides, want) {
			t.Errorf("server overrides missing %q: %v", want, overrides)
		}
	}
}

// A thread an app-server started for a remote TUI records "vscode" as
// its source; discovery accepts it only when asked to.
func TestSessionSourceAppServer(t *testing.T) {
	if ok, err := sessionSourceIs(json.RawMessage(`"vscode"`), appServerSource); !ok || err != nil {
		t.Fatalf("vscode as app-server source = %v, %v", ok, err)
	}
	if ok, _ := sessionSourceIs(json.RawMessage(`"vscode"`), "cli"); ok {
		t.Fatal("an app-server rollout passed as a cli one")
	}
}

// fakeAppServer answers a client over one end of a pipe with canned
// thread state and records the methods called.
type fakeAppServer struct {
	threads  map[string]map[string]any // id → thread
	order    []string
	steerErr bool
	calls    chan string
	params   chan map[string]any
}

func (f *fakeAppServer) serve(t *testing.T, c net.Conn) {
	r := bufio.NewReader(c)
	req, err := http.ReadRequest(r)
	if err != nil {
		t.Errorf("fake server: %v", err)
		return
	}
	sum := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + wsGUID))
	fmt.Fprintf(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		base64.StdEncoding.EncodeToString(sum[:]))
	ws := &wsConn{c: c, r: r}
	// net.Pipe has no buffer: writes go out on their own goroutine so the
	// fake keeps reading, as a socket would let it.
	out := make(chan []byte, 64)
	defer close(out)
	go func() {
		for b := range out {
			c.Write(b)
		}
	}()
	// A notification and a ping before anything else: the client must
	// skip the one and answer the other.
	out <- serverFrame(0x81, []byte(`{"jsonrpc":"2.0","method":"thread/started","params":{}}`))
	out <- serverFrame(0x89, []byte("hi"))
	for {
		raw, err := ws.readMessage()
		if err != nil {
			return
		}
		var msg struct {
			ID     *int           `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		json.Unmarshal(raw, &msg)
		if msg.ID == nil {
			continue
		}
		var result any = map[string]any{}
		var rpcErr any
		switch msg.Method {
		case "thread/loaded/list":
			result = map[string]any{"data": f.order}
		case "thread/read":
			th := f.threads[msg.Params["threadId"].(string)]
			if th["ephemeral"] == true {
				rpcErr = map[string]any{"code": -32600, "message": "ephemeral threads do not support includeTurns"}
			} else {
				result = map[string]any{"thread": th}
			}
		case "turn/steer":
			f.calls <- msg.Method
			f.params <- msg.Params
			if f.steerErr {
				rpcErr = map[string]any{"code": -32600, "message": "no active turn"}
			}
		case "turn/start":
			f.calls <- msg.Method
			f.params <- msg.Params
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": *msg.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		body, _ := json.Marshal(resp)
		// Split the reply across a text frame and a continuation.
		half := len(body) / 2
		out <- serverFrame(0x01, body[:half])
		out <- serverFrame(0x80, body[half:])
	}
}

func handOverThrough(t *testing.T, f *fakeAppServer, cwd string) (string, map[string]any, error) {
	t.Helper()
	f.calls = make(chan string, 4)
	f.params = make(chan map[string]any, 4)
	client, server := net.Pipe()
	go f.serve(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, err := handshakeWS(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	c, err := startRPC(ctx, ws, "moe-test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	err = c.handOver(ctx, cwd, "## Operator input\n\nhello")
	var last string
	var params map[string]any
	for {
		select {
		case m := <-f.calls:
			last, params = m, <-f.params
			continue
		default:
		}
		break
	}
	return last, params, err
}

func thread(id, cwd, status string, ephemeral bool, turns ...map[string]any) map[string]any {
	return map[string]any{"id": id, "cwd": cwd, "ephemeral": ephemeral, "status": map[string]any{"type": status}, "turns": turns}
}

// The delivery client skips the ephemeral thread and one in another
// directory, starts a turn on an idle stage thread, steers a running one
// with its turn id, and starts a turn when the steer finds the turn gone.
func TestHandOverStartsOrSteers(t *testing.T) {
	threads := map[string]map[string]any{
		"eph":   thread("eph", "/b", "idle", true),
		"other": thread("other", "/elsewhere", "idle", false),
		"stage": thread("stage", "/b", "idle", false, map[string]any{"id": "t1", "status": "completed"}),
	}
	f := &fakeAppServer{threads: threads, order: []string{"eph", "other", "stage"}}
	method, params, err := handOverThrough(t, f, "/b/")
	if err != nil || method != "turn/start" || params["threadId"] != "stage" {
		t.Fatalf("idle: %s %v %v", method, params, err)
	}
	input := params["input"].([]any)[0].(map[string]any)
	if input["type"] != "text" || input["text"] != "## Operator input\n\nhello" {
		t.Fatalf("input = %v", input)
	}

	threads["stage"] = thread("stage", "/b", "active", false,
		map[string]any{"id": "t1", "status": "completed"}, map[string]any{"id": "t2", "status": "inProgress"})
	method, params, err = handOverThrough(t, f, "/b")
	if err != nil || method != "turn/steer" || params["expectedTurnId"] != "t2" {
		t.Fatalf("active: %s %v %v", method, params, err)
	}

	f.steerErr = true
	method, _, err = handOverThrough(t, f, "/b")
	if err != nil || method != "turn/start" {
		t.Fatalf("steer refused: %s %v", method, err)
	}

	f.order = []string{"eph", "other"}
	if _, _, err = handOverThrough(t, f, "/b"); err != errNoThread {
		t.Fatalf("no stage thread: %v", err)
	}
}

// serverFrame is an unmasked frame with the given first byte.
func serverFrame(first byte, payload []byte) []byte {
	n := len(payload)
	switch {
	case n < 126:
		return append([]byte{first, byte(n)}, payload...)
	case n <= 0xffff:
		return append([]byte{first, 126, byte(n >> 8), byte(n)}, payload...)
	}
	panic("frame too large for the fake")
}
