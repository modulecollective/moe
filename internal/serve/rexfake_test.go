package serve

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/atomicfile"
)

// fakeRex is a stand-in `rex`: this test binary re-executed with
// MOE_FAKE_REX_DIR set, so it reads the guarded program's --args as JSON
// (and its -s attachment, which session-scoped operations need and a
// missing session refuses with status 3 before the program runs)
// and keeps a real model of one Rex server in <dir>/state.json — its
// instance, sessions and blocks, each block's label and exit. The guarded
// operations (rex_do.go) behave as the Lua program does against that
// model; restart switches the instance and turns every restored block
// into a fresh shell with no exit, which is what a Rex server restart does.
//
// Every call appends one line to calls: plain argv for whoami, version
// and wait, and "do <op> <fields> @<expected instance>" for the guarded
// program. Every effect the model applies — a launch, a rename, a close, a
// session creation — appends to effects, so a test can assert that nothing
// was touched.
//
// Per call key ("whoami", "version", "wait", "do-<op>"), injection files
// shape failures: <key>.hold blocks the call while it exists; <key>.status
// makes it exit with that status; <key>.lost applies the effect before such
// a failure (a lost reply); <key>.out replaces the reply. <key>@<value>
// overrides the key when value is one of the call's arguments or request
// fields; the last match wins.
type fakeRex struct {
	t   *testing.T
	dir string
	bin string
}

type fakeRexState struct {
	Instance   string         `json:"instance"`
	Sessions   []string       `json:"sessions"`
	Blocks     []fakeRexBlock `json:"blocks"`
	Seq        int            `json:"seq"`
	NextBlocks []string       `json:"next_blocks"`
	NextSess   []string       `json:"next_sessions"`
	AutoExit   *int           `json:"auto_exit"`
	AutoError  *string        `json:"auto_error"`
	Screen     string         `json:"screen"`
}

type fakeRexBlock struct {
	ID      string   `json:"id"`
	Session string   `json:"session"`
	Label   string   `json:"label"`
	Exit    *int     `json:"exit"`
	Error   *string  `json:"error"`
	Argv    []string `json:"argv"`
	Cwd     string   `json:"cwd"`
	Screen  string   `json:"screen"`
}

const fakeRexEnv = "MOE_FAKE_REX_DIR"

func init() {
	if dir := os.Getenv(fakeRexEnv); dir != "" {
		os.Exit(fakeRexMain(dir, os.Args[1:]))
	}
}

func newFakeRex(t *testing.T) *fakeRex {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "rex")
	// Under -race the re-executed test binary would otherwise sleep a
	// second at exit, on every fake call.
	race := "atexit_sleep_ms=0"
	if prior := os.Getenv("GORACE"); prior != "" {
		race = prior + " " + race
	}
	script := "#!/bin/sh\nGORACE='" + race + "' " + fakeRexEnv + "='" + dir + "' exec '" + exe + "' \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fakeRex{t: t, dir: dir, bin: bin}
	f.update(func(s *fakeRexState) {
		*s = fakeRexState{Instance: "I1", Sessions: []string{"session:S"}}
	})
	return f
}

// --- test-side controls ---

func (f *fakeRex) update(fn func(*fakeRexState)) {
	f.t.Helper()
	if err := fakeRexUpdate(f.dir, func(s *fakeRexState) error { fn(s); return nil }); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeRex) state() fakeRexState {
	f.t.Helper()
	var out fakeRexState
	f.update(func(s *fakeRexState) { out = *s })
	return out
}

// addBlock puts a block in session, as a previous serve or the operator
// left it. exit nil means its program is still running.
func (f *fakeRex) addBlock(session, id, label string, exit *int) {
	f.update(func(s *fakeRexState) {
		if !slices.Contains(s.Sessions, session) {
			s.Sessions = append(s.Sessions, session)
		}
		s.Blocks = append(s.Blocks, fakeRexBlock{ID: id, Session: session, Label: label, Exit: exit})
	})
}

func intp(n int) *int { return &n }

// exit makes block's program exit with code.
func (f *fakeRex) exit(block string, c int) {
	f.update(func(s *fakeRexState) {
		for i := range s.Blocks {
			if s.Blocks[i].ID == block {
				s.Blocks[i].Exit, s.Blocks[i].Error = &c, nil
			}
		}
	})
}

// autoExit makes every block launched from now on exit at once with c.
func (f *fakeRex) autoExit(c int) {
	f.update(func(s *fakeRexState) { s.AutoExit, s.AutoError = &c, nil })
}

// autoKill makes every block launched from now on die at once without an
// exit code, as a signal leaves it: Rex reports -1 and, when reason is
// not empty, the error text beside it.
func (f *fakeRex) autoKill(reason string) {
	f.update(func(s *fakeRexState) {
		c := rexNoExitCode
		s.AutoExit, s.AutoError = &c, nil
		if reason != "" {
			s.AutoError = &reason
		}
	})
}

// kill makes block's program die without an exit code, with Rex's reason
// when not empty.
func (f *fakeRex) kill(block, reason string) {
	f.update(func(s *fakeRexState) {
		for i := range s.Blocks {
			if s.Blocks[i].ID == block {
				c := rexNoExitCode
				s.Blocks[i].Exit, s.Blocks[i].Error = &c, nil
				if reason != "" {
					s.Blocks[i].Error = &reason
				}
			}
		}
	})
}

// noAutoExit leaves blocks launched from now on running.
func (f *fakeRex) noAutoExit() { f.update(func(s *fakeRexState) { s.AutoExit = nil }) }

// nextBlocks queues the IDs launches will create, in order.
func (f *fakeRex) nextBlocks(ids ...string) {
	f.update(func(s *fakeRexState) { s.NextBlocks = append(s.NextBlocks, ids...) })
}

// nextSessions queues the IDs session creation will return, in order.
func (f *fakeRex) nextSessions(ids ...string) {
	f.update(func(s *fakeRexState) { s.NextSess = append(s.NextSess, ids...) })
}

func (f *fakeRex) setScreen(screen string) { f.update(func(s *fakeRexState) { s.Screen = screen }) }

// restart replaces the server process: a new instance restores every
// session, block ID and label, with a fresh shell and no exit in each.
func (f *fakeRex) restart(instance string) {
	f.update(func(s *fakeRexState) {
		s.Instance = instance
		for i := range s.Blocks {
			s.Blocks[i].Exit, s.Blocks[i].Error = nil, nil
		}
	})
}

func (f *fakeRex) dropSession(session string) {
	f.update(func(s *fakeRexState) {
		s.Sessions = slices.DeleteFunc(s.Sessions, func(id string) bool { return id == session })
		s.Blocks = slices.DeleteFunc(s.Blocks, func(b fakeRexBlock) bool { return b.Session == session })
	})
}

func (f *fakeRex) removeBlock(id string) {
	f.update(func(s *fakeRexState) {
		s.Blocks = slices.DeleteFunc(s.Blocks, func(b fakeRexBlock) bool { return b.ID == id })
	})
}

func (f *fakeRex) relabel(id, label string) {
	f.update(func(s *fakeRexState) {
		for i := range s.Blocks {
			if s.Blocks[i].ID == id {
				s.Blocks[i].Label = label
			}
		}
	})
}

// block returns the modelled block.
func (f *fakeRex) block(id string) (fakeRexBlock, bool) {
	for _, b := range f.state().Blocks {
		if b.ID == id {
			return b, true
		}
	}
	return fakeRexBlock{}, false
}

func (f *fakeRex) blockLabel(id string) string { b, _ := f.block(id); return b.Label }

// reply sets what the call key prints and its exit status.
func (f *fakeRex) reply(key, out string, status int) {
	f.t.Helper()
	path := filepath.Join(f.dir, key+".out")
	if out == "" {
		_ = os.Remove(path)
	} else if err := os.WriteFile(path, []byte(out+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	f.fail(key, status)
}

// fail makes the call key exit with status (0 clears it).
func (f *fakeRex) fail(key string, status int) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, key+".status"), []byte(strconv.Itoa(status)), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// lost makes a failing call key apply its effect first.
func (f *fakeRex) lost(key string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, key+".lost"), nil, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// hold makes the call key block until release.
func (f *fakeRex) hold(key string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, key+".hold"), nil, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeRex) release(key string) {
	_ = os.Remove(filepath.Join(f.dir, key+".hold"))
}

func (f *fakeRex) lines(name string) []string {
	f.t.Helper()
	body, _ := os.ReadFile(filepath.Join(f.dir, name))
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// calls returns every call the fake has seen, one line each, with the
// global flags every call carries checked and stripped.
func (f *fakeRex) calls() []string {
	f.t.Helper()
	var out []string
	for _, line := range f.lines("calls") {
		rest, ok := strings.CutPrefix(line, "--autostart=false --timeout 10s ")
		if !ok {
			f.t.Errorf("rex call %q lacks --autostart=false --timeout", line)
		}
		out = append(out, rest)
	}
	return out
}

// effects returns every change the model applied, in order.
func (f *fakeRex) effects() []string { return f.lines("effects") }

// called reports whether some call starts with prefix.
func (f *fakeRex) called(prefix string) bool {
	for _, c := range f.calls() {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// count is how many calls start with prefix.
func (f *fakeRex) count(prefix string) int {
	n := 0
	for _, c := range f.calls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// did reports whether some effect starts with prefix.
func (f *fakeRex) did(prefix string) bool {
	for _, e := range f.effects() {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// --- the fake binary ---

func fakeRexUpdate(dir string, fn func(*fakeRexState) error) error {
	lock, err := os.OpenFile(filepath.Join(dir, "state.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	path := filepath.Join(dir, "state.json")
	var s fakeRexState
	if body, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(body, &s); err != nil {
			return err
		}
	}
	if err := fn(&s); err != nil {
		return err
	}
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// Cancelling a host kills its fakes mid-call, and even a wait poll
	// rewrites the model. The kill also drops state.lock, so an in-place
	// write could leave the next reader a truncated file.
	return atomicfile.Write(path, body, 0o644)
}

func fakeRexAppend(dir, name, line string) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

func fakeRexExists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

type fakeRexRequest struct {
	Op       string   `json:"op"`
	Instance *string  `json:"instance"`
	Session  string   `json:"session"`
	Block    string   `json:"block"`
	Label    string   `json:"label"`
	To       string   `json:"to"`
	Code     *int     `json:"code"`
	Cwd      string   `json:"cwd"`
	Argv     []string `json:"argv"`
}

func fakeRexMain(dir string, argv []string) int {
	if len(argv) < 4 || argv[0] != "--autostart=false" {
		fakeRexAppend(dir, "calls", strings.Join(argv, " "))
		fmt.Fprintln(os.Stderr, "fake rex: unexpected argv")
		return 2
	}
	args := argv[3:]
	sub := args[0]
	key, tokens := sub, args[1:]
	line := strings.Join(argv, " ")
	var req fakeRexRequest
	if sub == "do" {
		i := slices.Index(args, "--args")
		if i < 0 || i+1 >= len(args) || json.Unmarshal([]byte(args[i+1]), &req) != nil || !slices.Contains(args, rexProgram) {
			fakeRexAppend(dir, "calls", line)
			fmt.Fprintln(os.Stderr, "fake rex: do without the guarded program")
			return 2
		}
		key = "do-" + req.Op
		tokens = []string{req.Session, req.Block, req.Label, req.To}
		line = strings.Join(argv[:3], " ") + " do " + req.Op
		for _, v := range fakeRexLogFields(req) {
			line += " " + v
		}
		if req.Instance != nil {
			line += " @" + *req.Instance
		}
	}
	fakeRexAppend(dir, "calls", line)
	base := key
	for _, tok := range tokens {
		if tok != "" && fakeRexExists(dir, base+"@"+tok+".status") {
			key = base + "@" + tok
		}
	}
	for fakeRexExists(dir, key+".hold") {
		time.Sleep(10 * time.Millisecond)
	}
	status := 0
	if body, err := os.ReadFile(filepath.Join(dir, key+".status")); err == nil {
		status, _ = strconv.Atoi(strings.TrimSpace(string(body)))
	}
	canned, cannedErr := os.ReadFile(filepath.Join(dir, key+".out"))
	if status != 0 {
		if fakeRexExists(dir, key+".lost") && sub != "wait" {
			_, _ = fakeRexPerform(dir, sub, args, req)
		}
		if cannedErr == nil {
			os.Stdout.Write(canned)
		}
		fmt.Fprintln(os.Stderr, "fake rex: injected failure")
		return status
	}
	if cannedErr == nil {
		os.Stdout.Write(canned)
		return 0
	}
	out, st := fakeRexPerform(dir, sub, args, req)
	os.Stdout.Write(out)
	return st
}

func fakeRexLogFields(r fakeRexRequest) []string {
	switch r.Op {
	case "create":
		return []string{r.Label}
	case "session", "list":
		return []string{r.Session}
	case "launch":
		return append([]string{r.Session, r.Label, "--cwd", r.Cwd, "--"}, r.Argv...)
	case "inspect":
		return []string{r.Session, r.Block}
	case "capture", "close":
		f := []string{r.Block, r.Label}
		if r.Code != nil {
			f = append(f, "code="+strconv.Itoa(*r.Code))
		}
		return f
	case "rename":
		f := []string{r.Block, r.Label, "->", r.To}
		if r.Code != nil {
			f = append(f, "code="+strconv.Itoa(*r.Code))
		}
		return f
	}
	return nil
}

func fakeRexPerform(dir, key string, args []string, req fakeRexRequest) ([]byte, int) {
	switch key {
	case "whoami":
		var s fakeRexState
		_ = fakeRexUpdate(dir, func(st *fakeRexState) error { s = *st; return nil })
		return []byte(`{"instance_id":"` + s.Instance + `"}` + "\n"), 0
	case "version":
		return []byte(`{"rex_version":"fake","api_revision":41}` + "\n"), 0
	case "wait":
		return fakeRexWait(dir, args)
	case "do":
		// Rex serves session-scoped methods only on a stream attached to
		// the session, and refuses an attachment to a missing session
		// before the program runs.
		attached := ""
		if i := slices.Index(args, "-s"); i >= 0 && i+1 < len(args) {
			attached = args[i+1]
		}
		scoped := rexAttached(req.Op)
		var reply map[string]any
		var refusal string
		status := 1
		err := fakeRexUpdate(dir, func(s *fakeRexState) error {
			switch {
			case !scoped && attached != "":
				refusal, status = "fake rex: unexpected -s for "+req.Op, 2
			case scoped && attached != req.Session:
				refusal = fmt.Sprintf("Error: -e:1: stream is not attached to session %s (status=409 code=conflict)", req.Session)
			case scoped && !slices.Contains(s.Sessions, attached):
				refusal, status = fmt.Sprintf("Error: session target %q not found", attached), 3
			default:
				reply = fakeRexDo(dir, s, req)
			}
			return nil
		})
		if refusal != "" {
			fmt.Fprintln(os.Stderr, refusal)
			return nil, status
		}
		if err != nil || reply == nil {
			fmt.Fprintln(os.Stderr, "Error: fake rex: operation failed")
			return nil, 1
		}
		body, _ := json.MarshalIndent(reply, "", "  ")
		return append(body, '\n'), 0
	}
	fmt.Fprintln(os.Stderr, "fake rex: unknown command", key)
	return nil, 2
}

// fakeRexDo mirrors rexProgram against the model.
func fakeRexDo(dir string, s *fakeRexState, a fakeRexRequest) map[string]any {
	inst := s.Instance
	if a.Instance != nil && *a.Instance != inst {
		return map[string]any{"instance": inst, "mismatch": true}
	}
	switch a.Op {
	case "status":
		return map[string]any{"instance": inst}
	case "create":
		id := fmt.Sprintf("session:N%d", s.Seq)
		s.Seq++
		if len(s.NextSess) > 0 {
			id, s.NextSess = s.NextSess[0], s.NextSess[1:]
		}
		s.Sessions = append(s.Sessions, id)
		fakeRexAppend(dir, "effects", "create "+id)
		return map[string]any{"instance": inst, "session": id}
	}
	if !slices.Contains(s.Sessions, a.Session) {
		return map[string]any{"instance": inst, "absent": true}
	}
	switch a.Op {
	case "session":
		return map[string]any{"instance": inst}
	case "launch":
		id := fmt.Sprintf("block:B%d", s.Seq)
		s.Seq++
		if len(s.NextBlocks) > 0 {
			id, s.NextBlocks = s.NextBlocks[0], s.NextBlocks[1:]
		}
		b := fakeRexBlock{ID: id, Session: a.Session, Label: a.Label, Argv: a.Argv, Cwd: a.Cwd, Screen: s.Screen}
		if s.AutoExit != nil {
			c := *s.AutoExit
			b.Exit, b.Error = &c, s.AutoError
		}
		s.Blocks = append(s.Blocks, b)
		fakeRexAppend(dir, "effects", "launch "+id+" "+a.Label)
		return map[string]any{"instance": inst, "block_ids": []string{id}}
	}
	var listed []map[string]any
	var found *fakeRexBlock
	for i := range s.Blocks {
		b := &s.Blocks[i]
		if b.Session != a.Session {
			continue
		}
		listed = append(listed, map[string]any{"block_id": b.ID, "label": b.Label})
		if b.ID == a.Block {
			found = b
		}
	}
	if a.Op == "list" {
		// Lua renders an empty array as an object.
		if len(listed) == 0 {
			return map[string]any{"instance": inst, "count": 0, "blocks": map[string]any{}}
		}
		return map[string]any{"instance": inst, "count": len(listed), "blocks": listed}
	}
	if found == nil {
		return map[string]any{"instance": inst, "gone": true}
	}
	if a.Op == "inspect" {
		r := map[string]any{"instance": inst, "label": found.Label}
		if found.Exit != nil {
			r["exit_code"] = *found.Exit
			if found.Error != nil {
				r["exit_error"] = *found.Error
			}
		}
		return r
	}
	if found.Label != a.Label {
		if a.Op == "rename" && found.Label == a.To {
			return map[string]any{"instance": inst, "label": found.Label, "done": true}
		}
		return map[string]any{"instance": inst, "label": found.Label, "wrong_label": true}
	}
	if found.Exit == nil {
		return map[string]any{"instance": inst, "label": found.Label, "running": true}
	}
	if a.Code != nil && *found.Exit != *a.Code {
		return map[string]any{"instance": inst, "label": found.Label, "exit_code": *found.Exit, "disagree": true}
	}
	switch a.Op {
	case "capture":
		return map[string]any{"instance": inst, "label": found.Label, "exit_code": *found.Exit, "content": found.Screen}
	case "rename":
		found.Label = a.To
		fakeRexAppend(dir, "effects", "rename "+found.ID+" "+a.To)
		return map[string]any{"instance": inst, "label": a.To, "exit_code": *found.Exit, "done": true}
	case "close":
		id, c := found.ID, *found.Exit
		s.Blocks = slices.DeleteFunc(s.Blocks, func(b fakeRexBlock) bool { return b.ID == id })
		fakeRexAppend(dir, "effects", "close "+id)
		return map[string]any{"instance": inst, "exit_code": c, "done": true}
	}
	return nil
}

// fakeRexWait models `rex wait --json --for D -s SESSION BLOCK`: it returns
// the exit payload once the block has one, status 3 for a block already
// gone, and status 1 when the server restarts under it.
func fakeRexWait(dir string, args []string) ([]byte, int) {
	block := args[len(args)-1]
	limit := time.Minute
	if i := slices.Index(args, "--for"); i >= 0 && i+1 < len(args) {
		if d, err := time.ParseDuration(args[i+1]); err == nil {
			limit = d
		}
	}
	var start string
	deadline := time.Now().Add(limit)
	for {
		var s fakeRexState
		_ = fakeRexUpdate(dir, func(st *fakeRexState) error { s = *st; return nil })
		if start == "" {
			start = s.Instance
		} else if s.Instance != start {
			fmt.Fprintln(os.Stderr, "Error: server disconnected")
			return nil, 1
		}
		var found *fakeRexBlock
		for i := range s.Blocks {
			if s.Blocks[i].ID == block {
				found = &s.Blocks[i]
			}
		}
		if found == nil {
			fmt.Fprintln(os.Stderr, "Error: block not found")
			return nil, 3
		}
		if found.Exit != nil && *found.Exit < 0 {
			// A signal death, as Rex 1.0.2 reports it: at once, status 1.
			why := "signal: killed"
			if found.Error != nil {
				why = *found.Error
			}
			body, _ := json.Marshal(map[string]any{"exit_code": *found.Exit, "error": why})
			return append(body, '\n'), 1
		}
		if found.Exit != nil {
			return []byte(fmt.Sprintf(`{"exit_code":%d}`+"\n", *found.Exit)), *found.Exit
		}
		if time.Now().After(deadline) {
			return nil, 1
		}
		time.Sleep(10 * time.Millisecond)
	}
}
