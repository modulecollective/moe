package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Every Rex observation and mutation serve makes after discovery goes
// through one fixed Lua program run by `rex do --json -e CODE --args JSON`.
// The program first reads server.status on the control connection the
// operation then uses, and refuses to act when the answering server process
// is not the one a job was launched on: a restored terminal keeps its block
// ID and label across a Rex server restart, but its program is a new shell.
// A restart between the check and the effect drops the connection, so the
// replacement server never sees the effect.
//
// Values travel as data in --args, never as code. Rex serves session-scoped
// methods only on a stream attached to the session, so those operations
// also pass `-s SESSION`. A missing session fails that attachment before
// the program runs (status 3); do then asks the unattached, guarded session
// check whether that instance really lacks the session.
//
// Lua 5.1 in Rex drops a null field and renders an empty array as {}; the
// program therefore decides presence and absence itself and returns flags,
// and a returned block list carries its own count.
const rexProgram = `local a = rex.args
local st = assert(rex.call("server.status"))
local inst = st.instance_id
if type(inst) ~= "string" or inst == "" then error("server.status has no instance_id") end
if a.instance ~= nil and a.instance ~= inst then return {instance = inst, mismatch = true} end
if a.op == "status" then return {instance = inst} end
if a.op == "create" then
  local r = assert(rex.call("session.create", {label = a.label}))
  if type(r.session_id) ~= "string" or r.session_id == "" then error("session.create returned no session_id") end
  return {instance = inst, session = r.session_id}
end
local listed = assert(rex.call("session.list", {}))
if type(listed.sessions) ~= "table" then error("session.list returned no sessions") end
local present = false
for _, s in ipairs(listed.sessions) do
  if type(s.session_id) ~= "string" or s.session_id == "" then error("session.list returned a session without an ID") end
  if s.session_id == a.session then present = true end
end
if not present then return {instance = inst, absent = true} end
if a.op == "session" then return {instance = inst} end
if a.op == "launch" then
  local r = assert(rex.call("session.new_window", {session_id = a.session, focus = false, layout = {block = {
    flavor = "com.superlogical.terminal.shell", label = a.label,
    options = {command = a.argv, cwd = a.cwd, exit = {on_completion = false}}}}}))
  return {instance = inst, block_ids = r.block_ids}
end
local all = assert(rex.call("session.list_blocks", {session_id = a.session}))
if type(all.blocks) ~= "table" then error("session.list_blocks returned no blocks") end
local blocks, found = {}, nil
for _, b in ipairs(all.blocks) do
  if type(b.block_id) ~= "string" or b.block_id == "" then error("session.list_blocks returned a block without an ID") end
  if type(b.label) ~= "string" then error("session.list_blocks returned a block without a label") end
  blocks[#blocks + 1] = {block_id = b.block_id, label = b.label}
  if b.block_id == a.block then found = b end
end
if a.op == "list" then return {instance = inst, count = #blocks, blocks = blocks} end
if found == nil then return {instance = inst, gone = true} end
local function exit_of()
  local p = assert(rex.call("com.superlogical.terminal.process", {session_id = a.session, block_id = a.block}))
  local e = p.last_exit
  if type(e) ~= "table" or type(e.exit_code) ~= "number" then return nil, nil end
  if type(e.error) ~= "string" then return e.exit_code, nil end
  return e.exit_code, e.error
end
if a.op == "inspect" then
  local code, why = exit_of()
  return {instance = inst, label = found.label, exit_code = code, exit_error = why}
end
if found.label ~= a.label then
  if a.op == "rename" and found.label == a.to then return {instance = inst, label = found.label, done = true} end
  return {instance = inst, label = found.label, wrong_label = true}
end
local code = exit_of()
if code == nil then return {instance = inst, label = found.label, running = true} end
if a.code ~= nil and code ~= a.code then return {instance = inst, label = found.label, exit_code = code, disagree = true} end
if a.op == "capture" then
  local f = assert(rex.call("com.superlogical.terminal.format", {session_id = a.session, block_id = a.block, trim = true}))
  return {instance = inst, label = found.label, exit_code = code, content = f.content}
end
if a.op == "rename" then
  assert(rex.call("session.set_block_label", {session_id = a.session, block_id = a.block, label = a.to}))
  return {instance = inst, label = a.to, exit_code = code, done = true}
end
if a.op == "close" then
  assert(rex.call("block.close", {session_id = a.session, block_id = a.block}))
  return {instance = inst, exit_code = code, done = true}
end
error("unknown operation " .. tostring(a.op))
`

// rexJob is the immutable handle of one Rex-hosted job: the server process
// that created it, its session and block, the logical child id serve
// registers and the label the active block carries. It keeps its original
// session even if serve later records a replacement.
type rexJob struct {
	instance string
	session  string
	block    string
	id       string
	label    string
}

func (j rexJob) doneLabel() string { return "done:" + j.label }

// rexRequest is the --args object. Code is the exit a mutation must agree
// with, when serve knows it.
type rexRequest struct {
	Op       string   `json:"op"`
	Instance string   `json:"instance,omitempty"`
	Session  string   `json:"session,omitempty"`
	Block    string   `json:"block,omitempty"`
	Label    string   `json:"label,omitempty"`
	To       string   `json:"to,omitempty"`
	Code     *int     `json:"code,omitempty"`
	Cwd      string   `json:"cwd,omitempty"`
	Argv     []string `json:"argv,omitempty"`
}

type rexReply struct {
	Instance   string          `json:"instance"`
	Mismatch   bool            `json:"mismatch"`
	Absent     bool            `json:"absent"`
	Gone       bool            `json:"gone"`
	Session    string          `json:"session"`
	Count      *int            `json:"count"`
	Blocks     json.RawMessage `json:"blocks"`
	BlockIDs   json.RawMessage `json:"block_ids"`
	Label      *string         `json:"label"`
	ExitCode   json.RawMessage `json:"exit_code"`
	ExitError  *string         `json:"exit_error"`
	WrongLabel bool            `json:"wrong_label"`
	Running    bool            `json:"running"`
	Disagree   bool            `json:"disagree"`
	Done       bool            `json:"done"`
	Content    *string         `json:"content"`
}

// errRexIdentity means the answering Rex server is not the process a job
// was launched on, or the job carries no instance at all. It is permanent
// for that binding: the original server process is gone.
var errRexIdentity = errors.New("rex job belongs to another server instance")

type rexIdentityError struct{ want, got, detail string }

func (e *rexIdentityError) Error() string {
	if e.detail != "" {
		return e.detail
	}
	if e.want == "" {
		return "rex job was recorded without a server instance"
	}
	return fmt.Sprintf("rex server instance is %s, not the job's %s", e.got, e.want)
}
func (e *rexIdentityError) Unwrap() error { return errRexIdentity }

// errRexNoSessionTarget is `rex do -s SESSION` refusing before the program
// runs because the answering server has no such session. It proves
// nothing until that server's own guarded listing says so.
var errRexNoSessionTarget = errors.New("rex session target not found")

// rexAttached reports whether op calls session-scoped methods, which Rex
// serves only on a stream attached to the session (`rex do -s`).
func rexAttached(op string) bool {
	return op != "status" && op != "create" && op != "session"
}

// do runs the guarded program. A reply naming another instance is an
// identity error; an unusable reply or failed call is an error that proves
// nothing about the job. A session-scoped operation runs attached to its
// session; when Rex refuses that attachment before the program starts,
// the unattached session check decides between a changed instance, a
// proven absence (reported as Absent) and an unexplained failure.
func (h *rexHost) do(ctx context.Context, req rexRequest) (rexReply, error) {
	r, err := h.doOnce(ctx, req)
	if !errors.Is(err, errRexNoSessionTarget) {
		return r, err
	}
	check, cerr := h.doOnce(ctx, rexRequest{Op: "session", Instance: req.Instance, Session: req.Session})
	switch {
	case cerr != nil:
		return rexReply{}, cerr
	case check.Absent:
		return check, nil
	}
	return rexReply{}, err
}

func (h *rexHost) doOnce(ctx context.Context, req rexRequest) (rexReply, error) {
	if req.Instance != "" && h.instanceStale(req.Instance) {
		return rexReply{}, &rexIdentityError{want: req.Instance, got: "a later server"}
	}
	var args bytes.Buffer
	enc := json.NewEncoder(&args)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(req); err != nil {
		return rexReply{}, err
	}
	argv := []string{"do", "--json"}
	if rexAttached(req.Op) {
		argv = append(argv, "-s", req.Session)
	}
	argv = append(argv, "-e", rexProgram, "--args", strings.TrimSpace(args.String()))
	out, err := h.call(ctx, argv...)
	if err != nil {
		var exit *exec.ExitError
		if rexAttached(req.Op) && errors.As(err, &exit) && exit.ExitCode() == 3 && strings.Contains(err.Error(), "session target") && strings.Contains(err.Error(), "not found") {
			return rexReply{}, fmt.Errorf("%w: %w", errRexNoSessionTarget, err)
		}
		return rexReply{}, err
	}
	var r rexReply
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil || !rexInstancePattern.MatchString(r.Instance) {
		return rexReply{}, fmt.Errorf("rex do %s: %w %q", req.Op, errRexReply, firstLine(string(out)))
	}
	if req.Instance != "" && (r.Mismatch || r.Instance != req.Instance) {
		h.markStale(req.Instance)
		return rexReply{}, &rexIdentityError{want: req.Instance, got: r.Instance}
	}
	if r.Mismatch {
		return rexReply{}, fmt.Errorf("rex do %s: %w: unexpected mismatch", req.Op, errRexReply)
	}
	return r, nil
}

func (h *rexHost) instanceStale(instance string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stale[instance]
}

func (h *rexHost) markStale(instance string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stale == nil {
		h.stale = map[string]bool{}
	}
	h.stale[instance] = true
}

// rexNoExitCode is the exit_code Rex's process read reports for a program
// that exited without one: a signal killed it. Rex gives no signal number.
const rexNoExitCode = -1

// rexOutcome is an exit the job's own instance confirmed: a code in 0–255,
// or rexNoExitCode with Rex's optional reason. The raw code stays inside
// the adapter, where capture, acknowledgment and cleanup must agree with it.
type rexOutcome struct {
	code   int
	reason string
}

// err is the child's exit as the shared exit path sees it.
func (o rexOutcome) err() error {
	switch {
	case o.code == rexNoExitCode:
		return rexNoCode{reason: o.reason}
	case o.code != 0:
		return rexExit(o.code)
	}
	return nil
}

// rexNoCode is a Rex-hosted program that exited without a code. It is a
// failure; it carries no ExitCode, so nothing mistakes it for a status.
type rexNoCode struct{ reason string }

func (e rexNoCode) Error() string {
	if e.reason == "" {
		return "Rex job exited without a code"
	}
	return "Rex job exited without a code: " + e.reason
}

// rexReasonLimit bounds Rex's reason before it reaches a log line, the
// activity ring or the launch journal.
const rexReasonLimit = 160

// exit reads the reply's exit evidence: an explicit integer code in 0–255,
// or rexNoExitCode, which carries Rex's reason as one bounded line.
// Anything else — a missing, null, fractional or other out-of-range code —
// is no exit. The reason never classifies a numeric code.
func (r rexReply) exit() (rexOutcome, bool) {
	if len(r.ExitCode) == 0 || bytes.Equal(r.ExitCode, []byte("null")) {
		return rexOutcome{}, false
	}
	code, err := strconv.Atoi(string(r.ExitCode))
	switch {
	case err != nil:
		return rexOutcome{}, false
	case code == rexNoExitCode:
		reason := ""
		if r.ExitError != nil {
			reason = boundedLine(*r.ExitError, rexReasonLimit)
		}
		return rexOutcome{code: code, reason: reason}, true
	case code < 0 || code > 255:
		return rexOutcome{}, false
	}
	return rexOutcome{code: code}, true
}

// boundedLine is s's first line, without control characters, cut to at
// most limit bytes on a rune boundary.
func boundedLine(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, firstLine(s))
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "…"
}

// blocks decodes a list reply. Lua renders an empty list as {}, accepted
// only beside a zero count.
func (r rexReply) blockList() ([]rexBlock, error) {
	if r.Count == nil {
		return nil, fmt.Errorf("rex list: %w: no count", errRexReply)
	}
	if *r.Count == 0 && bytes.Equal(bytes.TrimSpace(r.Blocks), []byte("{}")) {
		return []rexBlock{}, nil
	}
	var bs []rexBlock
	if err := json.Unmarshal(r.Blocks, &bs); err != nil || bs == nil || len(bs) != *r.Count {
		return nil, fmt.Errorf("rex list: %w: blocks %q", errRexReply, firstLine(string(r.Blocks)))
	}
	for _, b := range bs {
		if b.ID == "" {
			return nil, errors.New("rex list: block without an ID")
		}
	}
	return bs, nil
}

// rexInstancePattern bounds an instance ID before it reaches a label.
var rexInstancePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// rexStatus reads the answering server's instance.
func (h *rexHost) rexStatus(ctx context.Context) (string, error) {
	r, err := h.do(ctx, rexRequest{Op: "status"})
	return r.Instance, err
}

// ownedLabel is a Rex label in MoE's reserved namespace, parsed at the Rex
// boundary. id is the registry's logical child id; instance is the server
// generation a heartbeat label carries ("" on a label written before
// instances were recorded).
type ownedLabel struct {
	id       string
	instance string
	done     bool
}

// parseOwnedLabel reports ok=false for a label outside MoE's namespace and
// an error for a malformed one inside it.
func parseOwnedLabel(label string) (ownedLabel, bool, error) {
	rest, done := strings.CutPrefix(label, "done:")
	switch {
	case strings.HasPrefix(rest, heartbeatChildPrefix):
		id, instance, suffixed := strings.Cut(rest, "@")
		if heartbeatProject(id) == "" || (suffixed && !rexInstancePattern.MatchString(instance)) {
			return ownedLabel{}, true, fmt.Errorf("rex malformed owned label %q", label)
		}
		return ownedLabel{id: id, instance: instance, done: done}, true, nil
	case strings.HasPrefix(rest, conversationChildPrefix):
		if conversationJob(rest) == "" {
			return ownedLabel{}, true, fmt.Errorf("rex malformed owned label %q", label)
		}
		return ownedLabel{id: rest, done: done}, true, nil
	}
	return ownedLabel{}, false, nil
}

// heartbeatLabel is the Rex label of a heartbeat job launched on instance.
func heartbeatLabel(id, instance string) string { return id + "@" + instance }

// Validate the whole list before any observer or path access can start:
// malformed owned labels and two active blocks for one logical job hold
// the host, whichever spelling each uses.
func validateOwnedBlocks(bs []rexBlock) error {
	seen := map[string]bool{}
	for _, b := range bs {
		owned, ok, err := parseOwnedLabel(b.Label)
		if err != nil {
			return err
		}
		if !ok || owned.done {
			continue
		}
		if seen[owned.id] {
			return fmt.Errorf("rex duplicate active label %q", owned.id)
		}
		seen[owned.id] = true
	}
	return nil
}
