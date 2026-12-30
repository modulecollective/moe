// Package git wraps the small set of `git` shell-outs the bureaucracy
// CLI does at runtime. Three execution primitives cover the
// fire-and-check / capture / interleave shapes — Run discards output
// on success and folds it into the error on failure, Output captures
// stdout for programmatic use, Combined returns stdout+stderr together
// for diagnostics — and two more cover shapes the rest of the codebase
// kept reaching past internal/git to get: Probe for silent exit-code
// answers and Stream for live stdio passthrough on interactive ops
// (push, pull) where progress and credential prompts need to reach the
// operator. The context variants bound commands. Headless transfers also
// disable interactive credential fallbacks.
//
// Every primitive except Stream funnels through one private execGit,
// so the worktree-shared index.lock retry, the error shape, and the
// tracing hook all live in exactly one place. Stream sits outside the
// retry loop on purpose: an interactive run has already written prompts
// and progress to the terminal by the time it fails, and a retry would
// replay them.
//
// Convention: dir == "" leaves cmd.Dir unset, so the command runs in
// the caller's cwd. That covers the one operation we do outside any
// repo (LsRemoteDefault against a URL) without a separate signature.
//
// Probe returns bool — no error. A missing git binary or a corrupt
// repo will surface at the next Run/Output call (which folds stderr
// into a clear error). Current callers all run after a real-repo
// invariant has been established, so the conflation doesn't bite.
//
// Anything in the rest of the codebase that shells out to `git`
// directly is a bug — bypassing this package skips the index-lock
// retry, drops out of the tracing hook, and reinvents the error shape.
// A forbid lint enforces that; see `make check-git-boundary`.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/procgroup"
)

// writeRetryCap, readRetryCap, and indexLockRetryStep bound the retry
// loop on the worktree-shared `index.lock: File exists` race. Vars
// rather than consts so tests can shrink them; production values are
// 2s/500ms wall-time with 50ms steps. The split caps balance two
// asymmetric needs:
//
//   - Run (writes) gets the longer cap because a stuck write lock from
//     a crashed prior git invocation needs to eventually surface as a
//     hard fail — a too-short cap would mask the real problem.
//   - Output/Combined/Probe/typed wrappers (reads) get the shorter cap
//     because they sit on hot polling paths (`hunk diff --watch`) where
//     a UI stall longer than ~500ms is what the user notices. 10 ticks
//     at 50ms catches the typical 50-200ms race comfortably.
//
// Stream has no retry at all — interactive ops have already painted
// progress and prompts to the terminal by the time they fail.
var (
	writeRetryCap      = 2 * time.Second
	readRetryCap       = 500 * time.Millisecond
	indexLockRetryStep = 50 * time.Millisecond
)

// waitDelay bounds Wait after a cancel killed the process group. The
// group SIGKILL is what normally ends the wait; this is the second net,
// for a grandchild that escaped the group (a credential helper that
// daemonised, say) and still holds the captured output pipe. Two
// seconds of slack beats a deadline that hangs anyway.
const waitDelay = 2 * time.Second

// indexLockSubstr is the stderr fragment git emits when another
// process holds the worktree index lock. Both the bare-repo and
// linked-worktree paths produce this same suffix, so a substring
// match catches every shape — no need to anchor on the directory
// portion.
const indexLockSubstr = "index.lock': File exists"

// Hook, if set, is called after every git invocation that went through
// this package — including each retry attempt and the final Stream
// call. dir is the cmd.Dir we used (empty when we left it unset); args
// is git's argv (sans the leading "git"); dur is wall-time for that
// single attempt; err is the cmd.Run error (nil on success).
//
// Used as a test seam (intercept calls without subprocess mocking) and
// as the entry point for MOE_GIT_TRACE=1 (installGitTrace in
// internal/cli, installed at cli.Run).
// Setting Hook from multiple goroutines without external coordination
// is the caller's problem — production callers set it once at startup.
var Hook func(dir string, args []string, dur time.Duration, err error)

// Run invokes git in dir. Stdout and stderr are captured together; on
// success they're discarded, on failure they're folded into the
// returned error. For write operations (commit, add, fetch, push when
// non-interactive); use Stream when stdio needs to reach the terminal.
//
// Worktree-shared `index.lock` contention is retried inside
// writeRetryCap. Any other error is returned on the first attempt —
// the retry only fires when stderr contains the lock-file substring
// git itself prints, so unrelated failures pass through untouched.
//
// Every primitive here, Stream included, refuses `git commit` while a
// merge, cherry-pick, revert or rebase is paused in dir's worktree: the
// error wraps a *PausedError and Git never starts. See PausedOperation.
func Run(dir string, args ...string) error {
	combined, _, err := execGit(context.Background(), dir, args, true, writeRetryCap)
	if err != nil {
		if out := strings.TrimSpace(string(combined)); out != "" {
			return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, out)
		}
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// Output runs git in dir capturing stdout. On failure, stderr is
// folded into the returned error message. Index-lock retry uses the
// shorter read cap.
func Output(dir string, args ...string) (string, error) {
	return OutputContext(context.Background(), dir, args...)
}

// OutputContext bounds a headless command when ctx is cancellable.
func OutputContext(ctx context.Context, dir string, args ...string) (string, error) {
	return output(ctx, dir, args)
}

// OutputLocal is Output with implicit object fetches disabled in partial clones.
// Callers can handle missing objects with their own bounded fetch.
func OutputLocal(dir string, args ...string) (string, error) {
	return output(context.Background(), dir, args, "GIT_NO_LAZY_FETCH=1")
}

func output(ctx context.Context, dir string, args []string, env ...string) (string, error) {
	stdout, stderr, err := execGitLimited(ctx, dir, args, false, ctx.Done() != nil, readRetryCap, 0, nil, env...)
	if err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(stderr)))
	}
	return string(stdout), nil
}

// WithIndex runs Git against a caller-owned alternate index. Its path must
// be absolute because Git and its hooks can run from different directories.
func WithIndex(dir, index string, args ...string) (string, error) {
	stdout, stderr, err := execGitLimited(context.Background(), dir, args, false, false, writeRetryCap, 0, nil, "GIT_INDEX_FILE="+index)
	if err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(stdout)+"\n"+string(stderr)))
	}
	return string(stdout), nil
}

// OutputInput is Output with body on stdin. Writing commands (hash-object -w)
// get the index-lock retry budget like Run.
func OutputInput(dir string, body []byte, args ...string) (string, error) {
	stdout, stderr, err := execGitLimited(context.Background(), dir, args, false, false, writeRetryCap, 0, body)
	if err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(stderr)))
	}
	return string(stdout), nil
}

// OutputInputLocal reads with stdin and disables partial-clone lazy fetches.
func OutputInputLocal(dir string, body []byte, args ...string) (string, error) {
	stdout, stderr, err := execGitLimited(context.Background(), dir, args, false, false, readRetryCap, 0, body, "GIT_NO_LAZY_FETCH=1")
	if err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(stderr)))
	}
	return string(stdout), nil
}

// SparseIncluded reports which of the supplied paths match the worktree's
// sparse checkout rules. NUL framing preserves literal Git paths.
func SparseIncluded(dir string, paths []string) ([]string, error) {
	enabled, err := Output(dir, "config", "--type=bool", "--default=false", "--get", "core.sparseCheckout")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(enabled) == "false" {
		return paths, nil
	}
	args := []string{"sparse-checkout", "check-rules", "-z"}
	out, stderr, err := execGitLimited(context.Background(), dir, args, false, false, readRetryCap, 0, []byte(strings.Join(paths, "\x00")+"\x00"))
	if err != nil {
		return nil, fmt.Errorf("git sparse-checkout check-rules: %w (%s)", err, strings.TrimSpace(string(stderr)))
	}
	if len(out) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// Inspect captures bounded stdout from a read-only Git command. Exhaustion
// returns no inventory: callers must never interpret a truncated scan as proof
// that work is disposable. A context deadline is required, so both process
// lifetime and output size have a bound. Repository-selection environment
// overrides are removed; the supplied directory owns the inspection.
func Inspect(ctx context.Context, dir string, limit int, args ...string) (string, error) {
	if _, bounded := ctx.Deadline(); !bounded || limit <= 0 {
		return "", errors.New("git inspection requires a context deadline and positive output limit")
	}
	args = append([]string{"--no-optional-locks", "--no-replace-objects", "-c", "core.fsmonitor=false", "-c", "core.commitGraph=false", "-c", "diff.external=", "-c", "core.pager=cat"}, args...)
	out, stderr, err := execGitLimited(ctx, dir, args, false, false, readRetryCap, limit, nil)
	if err != nil {
		return "", fmt.Errorf("git inspect %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(stderr)))
	}
	return string(out), nil
}

// Combined runs git in dir capturing stdout+stderr in git's own write
// order, trimmed, and returns the captured output even on error so
// callers can include it verbatim in diagnostics. Index-lock retry
// uses the shorter read cap.
func Combined(dir string, args ...string) (string, error) {
	out, _, err := execGit(context.Background(), dir, args, true, readRetryCap)
	return strings.TrimSpace(string(out)), err
}

// CombinedContext is Combined bounded by a caller-supplied context. It
// retains the caller's credential environment. On expiry the
// error names the nonnegative remaining budget at execGitLimited entry,
// rounded by roundBudget, and unwraps to ctx.Err(), so
// errors.Is(err, context.DeadlineExceeded) holds. Dispatch delay can
// consume part of the caller's original timeout before that entry.
//
// Cancellation reaps git's whole process group, not just the leader:
// git-remote-https inherits the captured output pipe, so a leader-only
// kill leaves Wait blocked on a helper still sitting on a dead socket.
// Callers passing a non-cancellable context keep stock exec behaviour.
func CombinedContext(ctx context.Context, dir string, args ...string) (string, error) {
	out, _, err := execGit(ctx, dir, args, true, readRetryCap)
	return strings.TrimSpace(string(out)), err
}

// CombinedHeadless bounds an unattended Git command. It detaches from the
// controlling terminal and disables interactive credential fallbacks. On
// Linux a cancelled call returns only after Git's process group has exited
// (see runHeadless).
func CombinedHeadless(ctx context.Context, dir string, args ...string) (string, error) {
	out, _, err := execGitLimited(ctx, dir, args, true, true, readRetryCap, 0, nil)
	return strings.TrimSpace(string(out)), err
}

// Probe runs git in dir and reports whether it exited 0. All output is
// suppressed — Probe is for the shape where exit code IS the answer
// (`diff --quiet`, `rev-parse --verify --quiet`, `remote get-url`).
// Index-lock retry uses the shorter read cap; the typed wrapper HasRef
// is the most-common shape.
func Probe(dir string, args ...string) bool {
	_, _, err := execGit(context.Background(), dir, args, true, readRetryCap)
	return err == nil
}

// Stream runs git in dir with stdin wired to os.Stdin and
// stdout/stderr piped to the supplied writers. For interactive runs
// (push, pull, anything that may prompt for credentials or paint
// progress). No retry — interactive callers see errors directly and a
// retry would replay prompts.
func Stream(dir string, stdout, stderr io.Writer, args ...string) error {
	return StreamContext(context.Background(), dir, stdout, stderr, args...)
}

// StreamContext runs Git once with both outputs live. A cancellable context
// detaches the transfer, disables interactive credential fallbacks and leaves
// stdin disconnected; on Linux a cancelled transfer returns only after Git's
// process group has exited (see runHeadless). A background context retains
// Stream's foreground terminal and stdin.
func StreamContext(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	return streamContext(ctx, dir, stdout, stderr, args, "")
}

func streamContext(ctx context.Context, dir string, stdout, stderr io.Writer, args []string, privateIndex string) error {
	if err := refuseCommitWhilePaused(dir, args); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	start := time.Now()
	headless := ctx.Done() != nil
	var env []string
	if privateIndex != "" {
		env = []string{"GIT_INDEX_FILE=" + privateIndex}
	}
	cmd := gitCommand(ctx, dir, args, headless, env...)
	if !headless {
		cmd.Stdin = os.Stdin
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	var err error
	if headless {
		err = runHeadless(ctx, cmd, privateIndex != "")
	} else {
		err = cmd.Run()
	}
	if Hook != nil {
		Hook(dir, args, time.Since(start), err)
	}
	if err != nil {
		if ctx.Err() != nil {
			if privateIndex != "" {
				err = errors.Join(contextError(ctx, start), err)
			} else {
				err = contextError(ctx, start)
			}
		}
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func gitCommand(ctx context.Context, dir string, args []string, headless bool, extraEnv ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if len(extraEnv) != 0 {
		cmd.Env = append(cmd.Environ(), extraEnv...)
	}
	switch {
	case headless:
		procgroup.Detach(cmd)
		cmd.Env = append(cmd.Environ(), unattendedEnv...)
		cmd.WaitDelay = waitDelay
	case ctx.Done() != nil:
		procgroup.Isolate(cmd)
		cmd.WaitDelay = waitDelay
	}
	return cmd
}

// runGit runs a command gitCommand prepared. A headless run's completion
// includes the exit of Git's process group after a cancel (see runHeadless),
// so a caller that unlocks after Git returns never races a dying helper.
func runGit(ctx context.Context, cmd *exec.Cmd, headless bool) error {
	if headless {
		return runHeadless(ctx, cmd, false)
	}
	return cmd.Run()
}

// execGit runs Git with captured output. combined==true shares
// one buffer between stdout and stderr (preserving git's interleave
// order, used by Run/Combined/Probe); combined==false captures them
// separately (used by Output and typed wrappers that parse stdout).
// retryCap bounds the index-lock retry loop; 0 disables retry.
//
// Hook (if set) fires once per attempt — retries are visible to a
// tracer, not hidden inside this loop.
func execGit(ctx context.Context, dir string, args []string, combined bool, retryCap time.Duration) (stdoutBuf, stderrBuf []byte, err error) {
	return execGitLimited(ctx, dir, args, combined, false, retryCap, 0, nil)
}

func execGitLimited(ctx context.Context, dir string, args []string, combined, headless bool, retryCap time.Duration, limit int, input []byte, extraEnv ...string) (stdoutBuf, stderrBuf []byte, err error) {
	if err := refuseCommitWhilePaused(dir, args); err != nil {
		return nil, nil, err
	}
	callStart := time.Now()
	deadline := callStart.Add(retryCap)
	for {
		start := time.Now()
		attemptCtx := ctx
		cancel := func() {}
		if limit > 0 {
			attemptCtx, cancel = context.WithCancel(ctx)
		}
		cmd := gitCommand(attemptCtx, dir, args, headless, extraEnv...)
		if input != nil {
			cmd.Stdin = bytes.NewReader(input)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		if combined {
			cmd.Stderr = &outBuf
		} else {
			cmd.Stderr = &errBuf
		}
		var cappedOut, cappedErr *cappedWriter
		if limit > 0 {
			cmd.Env = inspectionEnv()
			cappedOut = &cappedWriter{dst: &outBuf, remaining: limit, cancel: cancel}
			cappedErr = &cappedWriter{dst: &errBuf, remaining: limit, cancel: cancel}
			cmd.Stdout, cmd.Stderr = cappedOut, cappedErr
		}
		err = runGit(attemptCtx, cmd, headless)
		cancel()
		if limit > 0 && (cappedOut.exceeded || cappedErr.exceeded) {
			err = errors.New("inspection output limit exceeded")
		}
		if Hook != nil {
			Hook(dir, args, time.Since(start), err)
		}
		if err == nil {
			return outBuf.Bytes(), errBuf.Bytes(), nil
		}
		// A finished context outranks whatever git said on the way out
		// ("signal: killed" carries no diagnosis) and ends the retry
		// loop — there is no budget left to sleep against.
		if ctx.Err() != nil {
			return outBuf.Bytes(), errBuf.Bytes(), contextError(ctx, callStart)
		}
		// Pick the buffer that actually carries git's stderr — when
		// combined, it's the shared outBuf; otherwise errBuf.
		check := errBuf.Bytes()
		if combined {
			check = outBuf.Bytes()
		}
		if retryCap > 0 && bytes.Contains(check, []byte(indexLockSubstr)) && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return outBuf.Bytes(), errBuf.Bytes(), contextError(ctx, callStart)
			case <-time.After(indexLockRetryStep):
				continue
			}
		}
		return outBuf.Bytes(), errBuf.Bytes(), err
	}
}

type cappedWriter struct {
	dst       *bytes.Buffer
	remaining int
	cancel    context.CancelFunc
	exceeded  bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		w.exceeded = true
		w.cancel()
		return 0, errors.New("inspection output limit exceeded")
	}
	w.remaining -= len(p)
	return w.dst.Write(p)
}

// Git can invoke askpass even when terminal prompts are disabled. Keep
// credential helpers and agent sockets while disabling interactive fallbacks.
var unattendedEnv = []string{
	"GIT_TERMINAL_PROMPT=0",
	"GIT_ASKPASS=",
	"SSH_ASKPASS=",
	"SSH_ASKPASS_REQUIRE=never",
	"GCM_INTERACTIVE=0",
}

func inspectionEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") && key != "GIT_CONFIG_GLOBAL" && key != "GIT_CONFIG_SYSTEM" && key != "GIT_EXEC_PATH" {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
}

// contextError renders a finished context as the error the caller
// should see in place of git's own "signal: killed". Wrapping ctx.Err()
// keeps errors.Is(err, context.DeadlineExceeded) true for callers that
// branch on it. The budget is the nonnegative time from start to the
// context's effective deadline. start is captured once at execGitLimited
// entry for the whole call, including index-lock retries, rather than
// after cancellation and cleanup.
func contextError(ctx context.Context, start time.Time) error {
	err := ctx.Err()
	dl, ok := ctx.Deadline()
	if !ok || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &timeoutError{budget: max(dl.Sub(start), 0), err: err}
}

// timeoutError is a git call that blew its deadline. budget is the
// remaining time at Git-call entry. Error() rounds it and returns the
// bare clause; callers prefix it with the operation they were running.
type timeoutError struct {
	budget time.Duration
	err    error
}

func (e *timeoutError) Error() string { return "timed out after " + roundBudget(e.budget).String() }

func (e *timeoutError) Unwrap() error { return e.err }

// roundBudget rounds the remaining budget to seconds at or above one
// second, and milliseconds below it. For example, 59.9999s prints as
// "1m0s"; rounding does not recover time consumed before Git-call entry.
func roundBudget(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(time.Second)
	}
	return d.Round(time.Millisecond)
}

// RevParse returns the resolved SHA for ref in dir.
func RevParse(dir, ref string) (string, error) {
	out, err := Output(dir, "rev-parse", ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// HEAD returns the SHA of dir's HEAD. Sugar over RevParse(dir, "HEAD").
func HEAD(dir string) (string, error) {
	return RevParse(dir, "HEAD")
}

// UnbornHEAD reports whether HEAD names a branch whose ref does not yet
// exist. Detached HEAD is not unborn; Git failures remain errors.
func UnbornHEAD(dir string) (bool, error) {
	ref, err := Output(dir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil // Detached HEAD.
		}
		return false, err
	}
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, "refs/heads/") {
		return false, nil
	}
	_, err = Output(dir, "show-ref", "--verify", "--quiet", ref)
	if err == nil {
		return false, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return true, nil
	}
	return false, err
}

// HasRef reports whether ref resolves in dir. Probe sugar for
// `rev-parse --verify --quiet <ref>` — the most-common Probe shape and
// worth naming so callers don't open-code the flags every time.
func HasRef(dir, ref string) bool {
	return Probe(dir, "rev-parse", "--verify", "--quiet", ref)
}

// RefExists checks an exact ref name, distinguishing absence from a lookup
// failure. A present ref may still fail to resolve to an object.
func RefExists(dir, ref string) (bool, error) {
	_, err := Output(dir, "show-ref", "--exists", ref)
	if err == nil {
		return true, nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 2 {
		return false, nil
	}
	return false, err
}

// ResolveCommit verifies that ref names a commit and returns its object ID.
func ResolveCommit(dir, ref string) (string, error) {
	out, err := Output(dir, "rev-parse", "--verify", ref+"^{commit}")
	return strings.TrimSpace(out), err
}

// ResolveTree verifies that rev peels to a tree and returns its object ID.
func ResolveTree(dir, rev string) (string, error) {
	out, err := Output(dir, "rev-parse", "--verify", rev+"^{tree}")
	return strings.TrimSpace(out), err
}

// Upstream returns the upstream ref name (e.g. "origin/main") for the
// branch checked out in dir, or "" if no upstream is configured (or
// HEAD is detached, or any other rev-parse @{u} failure). The "" case
// is intentionally permissive: callers want a single check for "is
// there an upstream to pull from / push to" and any failure here means
// the answer is "no". A real repo problem (missing git, corrupt index)
// will surface at the next Run/Output call.
func Upstream(dir string) string {
	stdout, _, err := execGit(context.Background(), dir,
		[]string{"rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"},
		false, readRetryCap)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(stdout))
}

// AheadOf returns the commit count of base..head — i.e. how many
// commits head has that base doesn't. Returns a wrapped error (with
// stderr) when rev-list fails, e.g. because base doesn't resolve; the
// caller decides what an uncomputable count means. Wraps
// `rev-list --count <base>..<head>`.
func AheadOf(dir, base, head string) (int, error) {
	stdout, stderr, err := execGit(context.Background(), dir,
		[]string{"rev-list", "--count", base + ".." + head},
		false, readRetryCap)
	if err != nil {
		return 0, fmt.Errorf("git rev-list --count %s..%s: %w (%s)",
			base, head, err, strings.TrimSpace(string(stderr)))
	}
	n, parseErr := strconv.Atoi(strings.TrimSpace(string(stdout)))
	if parseErr != nil {
		return 0, fmt.Errorf("git rev-list --count %s..%s: parse %q: %w",
			base, head, strings.TrimSpace(string(stdout)), parseErr)
	}
	return n, nil
}

// LsRemoteDefault returns the default-branch name advertised by url —
// the "<branch>" of `ref: refs/heads/<branch>\tHEAD` in
// `ls-remote --symref -- <url> HEAD` output. Pure URL operation: runs
// outside any repo (dir == "").
func LsRemoteDefault(url string) (string, error) {
	stdout, stderr, err := execGit(context.Background(), "",
		[]string{"ls-remote", "--symref", "--", url, "HEAD"},
		false, readRetryCap)
	if err != nil {
		return "", fmt.Errorf("git ls-remote --symref %s: %w (%s)",
			url, err, strings.TrimSpace(string(stderr)))
	}
	for line := range strings.SplitSeq(string(stdout), "\n") {
		if !strings.HasPrefix(line, "ref: ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		const prefix = "refs/heads/"
		if after, ok := strings.CutPrefix(fields[1], prefix); ok {
			return after, nil
		}
	}
	return "", fmt.Errorf("git ls-remote --symref %s: no symbolic HEAD in output", url)
}

// ShortSHA returns the 7-character short form of sha (git's default).
// Returns sha unchanged if shorter than 7.
func ShortSHA(sha string) string {
	if len(sha) < 7 {
		return sha
	}
	return sha[:7]
}

// StatusEntry is one record of `git status --porcelain=v1 -z` output:
// the two-character XY code plus the path verbatim. From is the
// original path on rename/copy entries (X or Y is 'R' or 'C') and
// empty otherwise.
type StatusEntry struct {
	XY   string
	Path string
	From string
}

// Untracked reports whether the entry is a file git doesn't track.
// Untracked files are never in the index, so they can't ride a
// path-scoped `git add` + `git commit` — clean-tree guards fronting
// those commits ignore them. (`!!` never appears: Status doesn't pass
// --ignored.)
func (e StatusEntry) Untracked() bool { return e.XY == "??" }

// Status reports the working-tree status of dir, scoped to paths
// (all paths if none given). Output is parsed from
// `git status --porcelain=v1 -z --untracked-files=all`, so paths
// arrive verbatim — no core-quoting, no octal escapes — and rename
// records carry both new (Path) and original (From).
//
// -z reports rename records as NEW\0OLD (the reverse of the human
// `R old -> new` form), so the first NUL-terminated path is current
// and the second is the source.
func Status(dir string, paths ...string) ([]StatusEntry, error) {
	return status(context.Background(), dir, []string{"--untracked-files=all"}, paths)
}

// TrackedStatus reports changes to the tracked index and working tree,
// including modified submodules and changed gitlinks. Scratch files in
// submodules would otherwise appear as modifications to the gitlink.
// Suppress optional index writes during this preflight.
func TrackedStatus(dir string) ([]StatusEntry, error) {
	return TrackedStatusContext(context.Background(), dir)
}

// TrackedStatusContext uses the headless runner with a cancellable context.
func TrackedStatusContext(ctx context.Context, dir string) ([]StatusEntry, error) {
	return status(ctx, dir, []string{"--untracked-files=no", "--ignore-submodules=untracked"}, nil, "GIT_OPTIONAL_LOCKS=0")
}

func status(ctx context.Context, dir string, options, paths []string, env ...string) ([]StatusEntry, error) {
	args := append([]string{"status", "--porcelain=v1", "-z"}, options...)
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	stdout, stderr, err := execGitLimited(ctx, dir, args, false, ctx.Done() != nil, readRetryCap, 0, nil, env...)
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); ok || (ctx.Done() != nil && len(stderr) > 0) {
			return nil, fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(stderr)))
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return parseStatusZ(stdout)
}

func parseStatusZ(out []byte) ([]StatusEntry, error) {
	// -z terminates every field with NUL (no trailing newline). An
	// empty output means a clean tree.
	out = bytes.TrimRight(out, "\x00")
	if len(out) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(out, []byte{0})
	var entries []StatusEntry
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 {
			return nil, fmt.Errorf("git status: malformed record %q", string(tok))
		}
		// Layout per record: "XY <path>" with a single space at index 2.
		xy := string(tok[:2])
		path := string(tok[3:])
		entry := StatusEntry{XY: xy, Path: path}
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			i++
			if i >= len(tokens) {
				return nil, fmt.Errorf("git status: rename record %q missing source path", xy+" "+path)
			}
			entry.From = string(tokens[i])
		}
		entries = append(entries, entry)
	}
	return entries, nil
}
