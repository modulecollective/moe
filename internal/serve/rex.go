package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/procgroup"
)

// Rex as the host for serve's background jobs.
//
// When a local Rex server answers at startup, each heartbeat ride runs
// as a terminal block in one Rex session labelled "moe" instead of on a
// PTY serve owns. Rex then owns the screen and the process lifetime: the
// operator can open the block, watch it, Ctrl-C it, and the job outlives
// a serve restart or crash. serve keeps the registry half of the child —
// id, start, exit, tail — and drives the installed `rex` CLI with --json
// to fill it in. No wire protocol, no SDK.
//
// Each job is bound to the Rex server process (its instance) that created
// it: a Rex server restart restores blocks with their IDs and labels but
// replaces their programs with fresh shells, whose exits say nothing about
// MoE's work. Every observation and mutation is checked against the job's
// instance on the connection that performs it (rex_do.go).
//
// An active heartbeat block carries its child id and instance
// ("heartbeat:<project>@<instance>"); a conversation block carries its
// child id and has its instance on the committed dispatch. Once reported,
// a block is renamed "done:<label>" so restart can distinguish a retained
// screen from an unprocessed exit. The only file is .moe/rex-session,
// which locates the session for new work.

// rexBin is the Rex CLI serve looks for on PATH. A var so the package's
// tests can point discovery at a name that never resolves — an armed
// test serve on a box with a real Rex server would otherwise launch real
// blocks.
var rexBin = "rex"

// rexTimeout bounds every non-streaming Rex request. `rex wait` streams,
// and the flag does not limit its event delivery.
const rexTimeout = "10s"

// rexMinAPIRevision is the oldest Rex API whose JSON shapes this file
// was written against (0.1.0-preview.12 reports 8). The guarded program
// additionally needs server.status instance IDs, probed at discovery.
const rexMinAPIRevision = 8

// rexSessionLabel is the one Rex session every serve job lives in.
const rexSessionLabel = "moe"

// rexRetryDelay paces the watcher when Rex can't say whether a block's
// program has exited or acknowledge its completion. Variable so tests
// can shorten it.
var rexRetryDelay = 5 * time.Second

// rexWaitBound caps one `rex wait`. The wait only wakes the watcher, which
// then rechecks the job's instance; a wait that started against a restored
// shell must not strand the watcher there. Variable for tests.
var rexWaitBound = 30 * time.Second

// rexHost owns Rex resources and retryable initialization. The ticker alone
// mutates readiness and candidates; observers read the published session under mu.
type rexHost struct {
	children         *children
	jobs             map[*child]rexJob // resource handles, guarded by children.mu
	ready            bool
	discoveryPending bool
	identityPending  bool
	permanentErr     error
	candidate        string
	bin              string
	root             string
	logger           io.Writer

	// ctx is cancelled by shutdown. It stops local observation, including
	// the watchers' `rex wait` processes: the blocks keep running.
	ctx    context.Context
	cancel context.CancelFunc

	// workers covers watchers through their final RPC and heartbeat completion.
	// Wait only after all launch/adoption calls have returned. Production
	// shutdown cancels without joining: post-exit RPCs can outlast its budget.
	workers sync.WaitGroup

	mu      sync.Mutex
	session string          // Rex session id; "" until the first launch creates one
	stale   map[string]bool // instances proven replaced; never answer again
}

func newRexHost(bin, root string, logger io.Writer) *rexHost {
	ctx, cancel := context.WithCancel(context.Background())
	return &rexHost{bin: bin, root: root, logger: logger, ctx: ctx, cancel: cancel, jobs: map[*child]rexJob{}}
}

// rexExit is a Rex-hosted program's non-zero exit, spelled the way
// exec.ExitError spells a local one so logs and /serve read the same.
type rexExit int

func (e rexExit) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e rexExit) ExitCode() int { return int(e) }

var errRexReply = errors.New("invalid Rex reply")

// errRexBlockGone is a block that vanished before reporting an exit —
// closed by hand, or lost with its session — proven by a listing from the
// job's own server instance.
var errRexBlockGone = errors.New("rex block closed before its program reported an exit")

// discoverRex picks the host for this process lifetime. (nil, nil) means
// no Rex here — not on PATH, or no server answering — and selects the
// local PTY host. An error means a Rex server answered but this code
// can't drive it, including one lacking the guarded program's operations;
// the caller must not fall back to local, because a previous serve may
// have left live Rex jobs a local launch would duplicate.
func discoverRex(root string, logger io.Writer) (*rexHost, error) {
	bin, err := exec.LookPath(rexBin)
	if err != nil {
		return nil, nil
	}
	probe := &rexHost{bin: bin}
	out, err := probe.call(context.Background(), "whoami", "--json")
	if err != nil {
		return nil, nil
	}
	var who struct {
		InstanceID string `json:"instance_id"`
	}
	if err := json.Unmarshal(out, &who); err != nil || who.InstanceID == "" {
		return nil, fmt.Errorf("rex whoami: unrecognised reply %q", firstLine(string(out)))
	}
	// The server's whoami carries no API revision; the CLI's version
	// does, and the CLI's JSON is the contract this file reads.
	out, err = probe.call(context.Background(), "version", "--json")
	if err != nil {
		return nil, fmt.Errorf("rex version: %w", err)
	}
	var ver struct {
		APIRevision *int `json:"api_revision"`
	}
	if err := json.Unmarshal(out, &ver); err != nil || ver.APIRevision == nil {
		return nil, fmt.Errorf("rex version: unrecognised reply %q", firstLine(string(out)))
	}
	if *ver.APIRevision < rexMinAPIRevision {
		return nil, fmt.Errorf("rex API revision %d is older than %d", *ver.APIRevision, rexMinAPIRevision)
	}
	if _, err := probe.rexStatus(context.Background()); err != nil {
		return nil, fmt.Errorf("rex lacks the instance-checked operations serve needs: %w", err)
	}
	return newRexHost(bin, root, logger), nil
}

// call runs one rex command and returns its stdout. Every call passes
// --autostart=false: serve must never start a Rex server of its own.
func (h *rexHost) call(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) > 0 && args[0] != "wait" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}
	argv := append([]string{"--autostart=false", "--timeout", rexTimeout}, args...)
	cmd := exec.CommandContext(ctx, h.bin, argv...)
	procgroup.Isolate(cmd)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return stdout.Bytes(), fmt.Errorf("rex %s: %w: %s", args[0], err, firstLine(msg))
		}
		return stdout.Bytes(), fmt.Errorf("rex %s: %w", args[0], err)
	}
	return stdout.Bytes(), nil
}

func (h *rexHost) logf(format string, a ...any) {
	if h.logger != nil {
		fmt.Fprintf(h.logger, "serve: "+format+"\n", a...)
	}
}

// rexSessionPath is where serve remembers its Rex session. Under .moe/,
// which carries a `*` gitignore.
func rexSessionPath(root string) string {
	return filepath.Join(root, ".moe", "rex-session")
}

func (h *rexHost) sessionID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.session
}

// rexBlock is one block of a session listing.
type rexBlock struct {
	ID    string `json:"block_id"`
	Label string `json:"label"`
}

// prepare reads the answering server's instance and confirms or
// establishes the recorded session on it, so new work can bind to both.
// Callers hold the spawn lock. A session is replaced only when the
// instance's own listing proves it absent; loss of contact never does.
func (h *rexHost) prepare() (instance, session string, err error) {
	instance, err = h.rexStatus(h.ctx)
	if err != nil {
		return "", "", err
	}
	if h.candidate != "" || h.sessionID() == "" {
		if err := h.establish(instance); err != nil {
			return "", "", err
		}
		return instance, h.sessionID(), nil
	}
	session = h.sessionID()
	r, err := h.do(h.ctx, rexRequest{Op: "session", Instance: instance, Session: session})
	if err != nil {
		return "", "", err
	}
	if r.Absent {
		h.logf("rex: session %s is gone — creating a replacement", session)
		if err := h.establish(instance); err != nil {
			return "", "", err
		}
		session = h.sessionID()
	}
	return instance, session, nil
}

// establish creates an empty session on instance, unless a candidate from
// an earlier failed publication is waiting, and records it before any
// work can start in it.
func (h *rexHost) establish(instance string) error {
	if h.candidate == "" {
		r, err := h.do(h.ctx, rexRequest{Op: "create", Instance: instance, Label: rexSessionLabel})
		if err != nil {
			return err
		}
		if !strings.HasPrefix(r.Session, "session:") {
			return fmt.Errorf("rex create session: %w %q", errRexReply, r.Session)
		}
		h.candidate = r.Session
	}
	if err := atomicfile.Write(rexSessionPath(h.root), []byte(h.candidate+"\n"), 0o600); err != nil {
		return fmt.Errorf("rex record session: %w", err)
	}
	h.mu.Lock()
	h.session = h.candidate
	h.mu.Unlock()
	h.candidate = ""
	return nil
}

// list returns the session's blocks as instance sees them, or absent when
// that instance's listing proves the session gone.
func (h *rexHost) list(instance, session string) (bs []rexBlock, absent bool, err error) {
	r, err := h.do(h.ctx, rexRequest{Op: "list", Instance: instance, Session: session})
	if err != nil {
		return nil, false, err
	}
	if r.Absent {
		return nil, true, nil
	}
	bs, err = r.blockList()
	return bs, false, err
}

// findLabel returns the one block carrying label in the session on
// instance, or "" when there is none. The whole listing is validated
// first.
func (h *rexHost) findLabel(instance, session, label string) (string, error) {
	bs, absent, err := h.list(instance, session)
	if err != nil || absent {
		return "", err
	}
	if err := validateOwnedBlocks(bs); err != nil {
		return "", err
	}
	if err := validateConversationBlocks(h.root, bs); err != nil {
		return "", err
	}
	id := ""
	for _, b := range bs {
		if b.Label == label {
			if id != "" {
				return "", fmt.Errorf("rex duplicate active label %q", label)
			}
			id = b.ID
		}
	}
	return id, nil
}

// inspect reads the job's block and exit on its own instance. A reply
// with Gone set proves the block (or its session) absent there.
func (h *rexHost) inspect(job rexJob) (rexReply, error) {
	if job.instance == "" {
		return rexReply{}, &rexIdentityError{}
	}
	r, err := h.do(h.ctx, rexRequest{Op: "inspect", Instance: job.instance, Session: job.session, Block: job.block})
	if err != nil {
		return rexReply{}, err
	}
	if r.Absent {
		r.Gone = true
	}
	if !r.Gone && (r.Label == nil || *r.Label != job.label) {
		label := ""
		if r.Label != nil {
			label = *r.Label
		}
		return rexReply{}, &rexIdentityError{want: job.instance, got: job.instance, detail: fmt.Sprintf("rex block %s is labelled %q, not %q", job.block, label, job.label)}
	}
	return r, nil
}

// waitExit returns the job's exit once its own server instance reports
// one — a code in 0–255, or an exit without a code, which a signal causes —
// errRexBlockGone once that instance proves the block absent, an identity
// error once another instance answers, or ctx's error once shutdown cancels
// the watch.
//
// Only the guarded process read is evidence. `rex wait` is a bounded wake-up
// between reads: its payload, its status and its disconnects prove nothing.
//
// A wait that returns quickly is followed by one read at once (a restart
// ends a wait that way, and so does a real exit). A second quick return in
// a row with still no exit from the read sleeps rexRetryDelay before the
// next read, whatever the wait said: a wait can return at once forever
// while the read reports a code it rejects.
func (h *rexHost) waitExit(job rexJob) (rexOutcome, error) {
	quick, reported := false, false
	for {
		r, err := h.inspect(job)
		switch {
		case errors.Is(err, errRexIdentity):
			return rexOutcome{}, err
		case err != nil:
			h.logf("rex: can't read block %s: %v — retrying", job.block, err)
		case r.Gone:
			return rexOutcome{}, errRexBlockGone
		default:
			if out, ok := r.exit(); ok {
				return out, nil
			}
			if raw := bytes.TrimSpace(r.ExitCode); !reported && len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
				reported = true
				h.logf("rex: block %s reports exit_code %s, which is not an exit status — still watching", job.block, raw)
			}
		}
		if h.ctx.Err() != nil {
			return rexOutcome{}, h.ctx.Err()
		}
		pace := err != nil
		if !pace {
			start := time.Now()
			ctx, cancel := context.WithTimeout(h.ctx, rexWaitBound+5*time.Second)
			_, _ = h.call(ctx, "wait", "--json", "--for", rexWaitBound.String(), "-s", job.session, job.block)
			cancel()
			fast := time.Since(start) < rexRetryDelay
			pace, quick = fast && quick, fast
		}
		if h.ctx.Err() != nil {
			return rexOutcome{}, h.ctx.Err()
		}
		if pace {
			select {
			case <-h.ctx.Done():
				return rexOutcome{}, h.ctx.Err()
			case <-time.After(rexRetryDelay):
			}
		}
	}
}

// mutate runs a guarded capture, rename or close of job's block, which
// must carry label and have exited (with code, when given). gone reports
// that the job's instance proves the block absent.
func (h *rexHost) mutate(ctx context.Context, op string, job rexJob, label string, code *int) (r rexReply, gone bool, err error) {
	if job.instance == "" {
		return rexReply{}, false, &rexIdentityError{}
	}
	req := rexRequest{Op: op, Instance: job.instance, Session: job.session, Block: job.block, Label: label, Code: code}
	if op == "rename" {
		req.To = job.doneLabel()
	}
	r, err = h.do(ctx, req)
	switch {
	case err != nil:
		return r, false, err
	case r.Absent || r.Gone:
		return r, true, nil
	case r.WrongLabel:
		got := ""
		if r.Label != nil {
			got = *r.Label
		}
		return r, false, fmt.Errorf("rex block %s is labelled %q, not %q", job.block, got, label)
	case r.Running:
		return r, false, fmt.Errorf("rex block %s has no exit to act on", job.block)
	case r.Disagree:
		got := "another exit"
		if out, ok := r.exit(); ok {
			got = fmt.Sprintf("exit_code %d", out.code)
		}
		return r, false, fmt.Errorf("rex block %s reports %s, not the recorded exit_code %d", job.block, got, *code)
	case !r.Done && op != "capture":
		return r, false, fmt.Errorf("rex %s block %s: %w", op, job.block, errRexReply)
	}
	return r, false, nil
}

// capture reads the exited job's screen.
func (h *rexHost) capture(job rexJob, code int) (string, error) {
	r, _, err := h.mutate(h.ctx, "capture", job, job.label, &code)
	if err != nil {
		return "", err
	}
	if r.Content == nil {
		return "", fmt.Errorf("rex capture block %s: %w", job.block, errRexReply)
	}
	return *r.Content, nil
}

// acknowledge marks an already reported exit without discarding its
// screen. A lost rename reply is resolved by the readback in the guarded
// program; uncertainty retries without replaying the completion hooks.
// False means the job's instance proves the block absent. An identity
// error ends the retries: the job's instance is gone, and nothing on its
// replacement may be touched.
func (h *rexHost) acknowledge(job rexJob, code int) (bool, error) {
	for {
		if h.ctx.Err() != nil {
			return false, h.ctx.Err()
		}
		_, gone, err := h.mutate(h.ctx, "rename", job, job.label, &code)
		if err == nil {
			return !gone, nil
		}
		if errors.Is(err, errRexIdentity) || h.ctx.Err() != nil {
			return false, err
		}
		h.logf("rex: acknowledge block %s: %v — retrying", job.block, err)
		select {
		case <-h.ctx.Done():
			return false, h.ctx.Err()
		case <-time.After(rexRetryDelay):
		}
	}
}

// retire closes a reported job's retained block, labelled label, after its
// own instance confirms the exit (and code, when given). A lost close reply
// is settled by the next attempt's proven absence. Retries until shutdown or
// an identity error.
func (h *rexHost) retire(job rexJob, label string, code *int) bool {
	for h.ctx.Err() == nil {
		_, _, err := h.mutate(h.ctx, "close", job, label, code)
		if err == nil {
			return true
		}
		if errors.Is(err, errRexIdentity) {
			h.logf("rex: leave block %s: %v", job.block, err)
			return false
		}
		h.logf("rex: close block %s: %v — retrying", job.block, err)
		select {
		case <-h.ctx.Done():
			return false
		case <-time.After(rexRetryDelay):
		}
	}
	return false
}

// launch starts argv in a new block labelled label in session, only if
// instance still answers. An identity error or proven session absence is
// a known failure before anything ran.
func (h *rexHost) launch(instance, session, label string, argv []string) (string, error) {
	r, err := h.do(context.Background(), rexRequest{Op: "launch", Instance: instance, Session: session, Label: label, Cwd: h.root, Argv: argv})
	if errors.Is(err, errRexIdentity) {
		return "", fmt.Errorf("%w: %w", errChildNotSpawned, err)
	}
	if err != nil {
		return "", err
	}
	if r.Absent {
		return "", fmt.Errorf("%w: rex session %s is gone on instance %s", errChildNotSpawned, session, instance)
	}
	var ids []string
	if err := json.Unmarshal(r.BlockIDs, &ids); err != nil || len(ids) != 1 || !strings.HasPrefix(ids[0], "block:") {
		return "", fmt.Errorf("rex launch: %w %q", errRexReply, firstLine(string(r.BlockIDs)))
	}
	return ids[0], nil
}

// rexJobArgv is the argv a Rex block runs for moe: absolute binaries, no
// shell text. The block starts in the account's login environment, which
// is what serve itself runs in; the variables serve adds ride an env
// prefix. TERM is Rex's own.
func rexJobArgv(moeBin string, env, args []string) ([]string, error) {
	bin, err := rexExecutable(moeBin)
	if err != nil {
		return nil, err
	}
	argv := append([]string{"/usr/bin/env"}, env...)
	argv = append(argv, bin)
	return append(argv, args...), nil
}

func rexExecutable(moeBin string) (string, error) {
	bin, err := exec.LookPath(moeBin)
	if err != nil {
		return "", err
	}
	return filepath.Abs(bin)
}
