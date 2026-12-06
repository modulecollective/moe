// Package codex is the agent.Agent implementation for the OpenAI
// Codex CLI (`codex`). It owns two subprocess shapes — interactive
// (`codex`) and one-shot streaming (`codex exec --json`) — plus the
// per-session rollout file glob that mirrors codex's transcripts into
// the document directory.
//
// Two structural differences from claude shape the implementation:
//
//   - Codex generates session ids itself and does not (yet) accept a
//     caller-supplied id, and ordinary stages never resume: every stage
//     turn, interactive or one-shot, starts a new conversation. The separate
//     stable-workspace conversation adapter can resume an exact owned session.
//     Codex
//     records `developer_instructions` once, when the session is
//     created, and silently drops the text a later `codex resume`
//     passes, so a resumed stage would run on the first turn's canvas
//     paths and stage guidance (knowledge topic codex-cli.md,
//     "Developer instructions are fixed at session start"). Each turn
//     reads the new id back from the `thread.started` JSON event
//     (one-shot, verified in 0.130.0) or from the rollout file's name
//     suffix (interactive — TUI has no stdout stream to read). Callers
//     persist the returned id when it differs from what they passed in.
//
//   - Codex has no `--ask-for-approval` on `codex exec`. We pin the
//     one-shot approval policy explicitly with `-c approval_policy=never`
//     so a non-`never` policy in `~/.codex/config.toml` can't abort the
//     turn at the approval gate (the symptom: "patch rejected:
//     writing outside of the project; rejected by user approval
//     settings"). The sandbox stays on — the permissions profile in
//     commonArgs plus the `--add-dir` set is still what bounds writes;
//     this change only removes the human-in-the-loop expectation that
//     the one-shot path can't satisfy. On interactive `codex` we pass
//     `--ask-for-approval never` so MoE-managed interactive Codex has
//     the same approval posture while keeping the same sandbox
//     boundary, plus `--no-daemon`: the `-c` overrides already force
//     embedded mode, and the flag stops codex warning about it.
//
// System prompt injection uses `-c developer_instructions="""<prompt>"""`.
// The triple-quoted TOML multi-line form sidesteps the
// "prose-accidentally-parses-as-TOML" risk the design names: the parser
// always takes the string path. Escape `"""` (if present) and any
// backslashes so the TOML reader returns the prompt verbatim.
package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/procgroup"
	"github.com/modulecollective/moe/internal/run"
)

func init() {
	agent.Register("codex", Agent{})
}

// scrubbedKeys names the env vars stripped from every codex
// subprocess's environment — both the inherited os.Environ() and the
// dev-env-injected extra. OPENAI_API_KEY is auto-read by codex at
// startup and overrides the ChatGPT-plan OAuth token an operator signed
// in with, silently switching the agent to per-token API billing. A
// project whose dev-env emits the key must not be able to flip billing
// either, so the scrub spans extra as well as inheritance.
var scrubbedKeys = []string{
	"OPENAI_API_KEY",
}

// noEditorEnv pins git's editors to `true` (the no-op shell builtin
// that exits 0) for every codex subprocess. Without it, git falls back
// to vim for the rare editor-spawning operation — `git rebase
// --continue` finalizing a rebase, `git commit` with no `-m`, an
// interactive-rebase todo list — and vim hangs with no TTY in a
// headless turn, leaving the clone wedged mid-rebase with the
// resolution staged-but-uncommitted (run codex-rebase-weirdness). With
// `true`, git proceeds non-interactively using the preserved/default
// message, so the agent's bare `git rebase --continue` finalizes the
// step. Applied to interactive and headless turns alike: the operator
// decision is that MoE-managed codex never pops an editor.
var noEditorEnv = []string{
	"GIT_EDITOR=true",
	"GIT_SEQUENCE_EDITOR=true",
}

// filteredEnv returns os.Environ() with scrubbedKeys removed, then
// appends the no-editor pins and extra — extra also scrubbed. Same
// shape as the claude backend's helper; kept per-package so the drop
// list lives next to the backend that owns it. noEditorEnv is appended
// after the inherited environment so it overrides any inherited
// GIT_EDITOR. extra (the caller's ExtraEnv) stays last so dev-env vars
// win — except the scrubbed keys, which a project's dev-env must not be
// able to re-introduce to flip the agent's billing to metered API.
func filteredEnv(extra []string) []string {
	out := dropScrubbed(os.Environ())
	out = append(out, noEditorEnv...)
	return append(out, dropScrubbed(extra)...)
}

// dropScrubbed returns in with any entry whose key is in scrubbedKeys
// removed, preserving order.
func dropScrubbed(in []string) []string {
	out := make([]string, 0, len(in))
	for _, kv := range in {
		drop := false
		for _, k := range scrubbedKeys {
			if strings.HasPrefix(kv, k+"=") {
				drop = true
				break
			}
		}
		if drop {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Agent is the codex implementation of agent.Agent. Stateless — same
// shape as claude.Agent.
type Agent struct{}

// Execute drives an interactive `codex` turn with stdio wired to the
// operator's terminal. Every launch is a new codex session, whatever
// r.NewSession says (see the package comment for why codex never
// resumes). Returns the id discovered from the rollout file written
// during the turn — codex's id, not the one passed in.
//
// The interactive TUI has no JSON stdout to read, so id readback finds
// a newly created rollout whose metadata names this cwd. Codex writes
// no rollout when the operator quits before sending anything; on a
// document that already has a session that returns r.SessionID, so an
// empty reopen keeps the stored id and its mirror. On a document's
// first launch there is nothing to fall back to and it stays an error.
func (Agent) Execute(r agent.Request) (string, error) {
	bin, err := exec.LookPath("codex")
	if err != nil {
		return r.SessionID, fmt.Errorf("codex: CLI not found on PATH: %w", err)
	}

	cmdArgs := executeArgs(r)
	// Live delivery: serve the session from an app-server on a private
	// socket and attach the TUI to it, so a second client can start or
	// steer a turn. Without a waiter the TUI runs embedded, as before.
	var live *liveSession
	if r.Delivery != nil && r.Delivery.Waiter != nil {
		live, err = startAppServer(bin, r)
		if err != nil {
			if r.Stderr != nil {
				fmt.Fprintf(r.Stderr, "codex: live delivery off for this session: %v\n", err)
			}
			live = nil
		} else {
			defer live.stop()
			cmdArgs = remoteArgs(interactiveArgs(r, true), live.socket)
		}
	}

	cmd := exec.Command(bin, cmdArgs...)
	// cwd-inversion shape: codex always runs cwd = r.Root (the
	// bureaucracy session worktree). Code-bearing stages reach the
	// project clone via --add-dir; document-only stages have no clone
	// and write the canvas directly under root. Claude diverges and
	// runs cwd = r.SessionCwd because it encodes cwd into its on-disk
	// session bucket and needs a stable cwd for `--resume`; codex
	// keeps cwd=root because apply_patch enforces a project-scope
	// check, and it never resumes, so there is no session lookup for
	// cwd to keep stable.
	cmd.Dir = r.Root
	cmd.Env = filteredEnv(r.ExtraEnv)
	cmd.Stdin = r.Stdin
	cmd.Stdout = r.Stdout
	cmd.Stderr = r.Stderr
	if cmd.Stdin == nil {
		cmd.Stdin = os.Stdin
	}
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}

	before, err := rolloutSnapshot()
	if err != nil {
		return "", fmt.Errorf("codex: snapshot interactive rollouts: %w", err)
	}
	// Route through agent.StartCommand so an operator Ctrl-C while
	// codex is running becomes a non-nil runErr (ErrInterrupted) rather
	// than a clean-looking exit; non-zero codex exits keep their
	// *exec.ExitError shape.
	var runErr error
	ac, startErr := agent.StartCommand(cmd)
	if startErr != nil {
		runErr = startErr
	} else {
		if live != nil {
			go live.deliver(r.Delivery.Waiter, r.Root)
		}
		runErr = ac.Wait()
	}

	source := "cli"
	if live != nil {
		source = appServerSource
	}
	sid, err := discoverSessionIDFrom(before, r.Root, source)
	if errors.Is(err, errNoRollout) && !r.NewSession {
		sid, err = r.SessionID, nil
	}
	if err != nil {
		return "", errors.Join(runErr, fmt.Errorf("codex: discover interactive session: %w", err))
	}

	// Transcript copy is best-effort, same shape as claude's path.
	// Codex always writes to its own agent-tagged file.
	if r.Metadata != nil && sid != "" {
		threadPath := filepath.Join(r.Root, run.ThreadPathFor("codex", r.Metadata.Project, r.Metadata.ID, r.DocID))
		if _, err := CopyTranscript(sid, threadPath); err != nil && r.Stderr != nil {
			fmt.Fprintf(r.Stderr, "save transcript: %v\n", err)
		}
	}
	return sid, runErr
}

// ExecuteOneShot runs `codex exec --json` non-interactively, translates
// the JSON event stream into one-line-per-tool progress on r.Stdout,
// and returns the session id read from the `thread.started` event.
// `codex exec` has no `--ask-for-approval` flag, so the one-shot
// approval policy is pinned with `-c approval_policy=never` (see the
// package doc).
func (Agent) ExecuteOneShot(r agent.OneShotRequest) (string, error) {
	bin, err := exec.LookPath("codex")
	if err != nil {
		return "", fmt.Errorf("codex: CLI not found on PATH: %w", err)
	}

	cmdArgs := executeOneShotArgs(r)

	ctx := context.Background()
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, bin, cmdArgs...)
	// Same cwd rule as Execute: always r.Root. See the comment there.
	cmd.Dir = r.Root
	cmd.Env = filteredEnv(r.ExtraEnv)
	// Codex blocks on stdin when invoked non-interactively with a
	// non-tty stdin; explicitly close it.
	cmd.Stdin = nil
	stdout := r.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := r.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	rawOut, rawErr, finishCapture := captureStreams(r.Capture, stderr)
	defer finishCapture()
	if rawErr != nil {
		stderr = io.MultiWriter(rawErr, stderr)
	}

	// StdoutPipe + Start/Wait (not Run): Wait must not run until the
	// progress goroutine below has drained the pipe — Wait closes the
	// read end on reap, so waiting first drops buffered events.
	// DrainThenWait enforces that order.
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("codex: exec stdout pipe: %w", err)
	}
	// Own both drains: an escaped child can hold stderr open as well as
	// stdout, so the deadline's force-close must cover both descriptors.
	errPipe, err := cmd.StderrPipe()
	if err != nil {
		pipe.Close()
		return "", fmt.Errorf("codex: exec stderr pipe: %w", err)
	}
	// Isolate the child in its own process group so the deadline kill
	// takes tool children too, not just the codex leader — a zombie tool
	// process can't outlive the turn holding this pipe open or writing
	// into the sandbox clone.
	procgroup.Isolate(cmd)
	// agent.StartCommand wraps cmd.Start so an operator Ctrl-C during
	// the headless turn surfaces as a non-nil waitErr (ErrInterrupted)
	// instead of a clean exit. Context timeout-kills still win on
	// deadline because that returns a non-nil process error, which
	// StartCommand preserves verbatim.
	ac, err := agent.StartCommand(cmd)
	if err != nil {
		return "", fmt.Errorf("codex: exec start: %w", err)
	}
	sidCh := make(chan string, 1)
	done := make(chan struct{})
	stderrDone := make(chan struct{})
	var stderrErr error
	go func() {
		defer close(stderrDone)
		_, stderrErr = io.Copy(stderr, errPipe)
	}()
	go func() {
		defer close(done)
		var input io.Reader = pipe
		if rawOut != nil {
			input = io.TeeReader(input, rawOut)
		}
		pipeExecProgress(input, stdout, r.Root, sidCh)
		<-stderrDone
	}()
	// Drain the pipe fully before reaping (ac.Wait closes the read end):
	// otherwise a fast-failing turn can lose the thread.started event and
	// with it the sid, killing the transcript mirror and auto-tail.
	waitErr := agent.DrainThenWait(ctx, done, pipe, ac, errPipe)
	if waitErr == nil {
		waitErr = stderrErr
	}
	close(sidCh)
	// Shared post-Wait tail: drain the sid, mirror the transcript, map
	// the exit to a timeout or the raw waitErr. Routed through the agent
	// package so codex matches claude on the timeout path — it used to
	// return "" with no mirror on a deadline kill, losing the auto-tail
	// render and the resumable session.
	timedOut := waitErr != nil && r.Timeout > 0 && ctx.Err() == context.DeadlineExceeded
	return agent.FinishOneShot(sidCh, r, timedOut, waitErr, "codex: exec", CopyTranscript)
}

// CopyTranscript globs `~/.codex/sessions/*/*/*/rollout-*-<sid>.jsonl`
// and copies the first match (UUIDs are unique, so there's at most
// one) to dest. Returns (found, err): false found means "no rollout
// yet" — the legitimate no-op state.
func (Agent) CopyTranscript(sessionID, _ string, dest string) (bool, error) {
	return CopyTranscript(sessionID, dest)
}

// TranscriptExists reports whether a rollout file with the suffix
// `-<sessionID>.jsonl` exists anywhere under ~/.codex/sessions/. cwd
// is ignored: codex's rollout layout is date-sharded, not cwd-keyed,
// so the same id resolves identically regardless of where the agent
// ran from.
func (Agent) TranscriptExists(sessionID, _ string) (bool, error) {
	path, err := rolloutPath(sessionID)
	if err != nil {
		return false, err
	}
	return path != "", nil
}

// RestoreTranscript is a no-op for codex: TranscriptExists already
// globs every date shard for the rollout file, so a miss there means
// the rollout truly isn't on disk and there's nowhere else for codex
// to look. The mirror-restore path that claude needs doesn't apply —
// codex won't accept a hand-staged rollout without a matching session
// id of its own choosing. Stage.go treats RestoreMissing the same as
// the pre-Option-A re-mint behaviour.
func (Agent) RestoreTranscript(_, _, _ string) (agent.RestoreOutcome, error) {
	return agent.RestoreOutcome{Result: agent.RestoreMissing}, nil
}

// CopyTranscript is the package-level form used both by Agent's
// CopyTranscript method and by stage.go's per-agent thread mirror.
func CopyTranscript(sessionID, dest string) (bool, error) {
	src, err := rolloutPath(sessionID)
	if err != nil {
		return false, err
	}
	if src == "" {
		return false, nil
	}
	in, err := os.Open(src)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("codex: open rollout: %w", err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, fmt.Errorf("codex: mkdir thread dir: %w", err)
	}
	out, err := os.Create(dest)
	if err != nil {
		return false, fmt.Errorf("codex: create thread file: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return false, fmt.Errorf("codex: copy rollout: %w", err)
	}
	if err := out.Close(); err != nil {
		return false, fmt.Errorf("codex: close thread file: %w", err)
	}
	return true, nil
}

// sessionsDir returns the effective codex sessions root —
// $CODEX_HOME/sessions when set, else ~/.codex/sessions. Empty when
// neither is available.
func sessionsDir() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return filepath.Join(d, "sessions")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex", "sessions")
}

// rolloutPath returns the rollout file path whose filename suffix
// matches the given session id, or "" with nil err when no match
// exists. The glob is intentionally broad — codex shards rollouts by
// `YYYY/MM/DD` under sessions/; the session id alone disambiguates.
func rolloutPath(sessionID string) (string, error) {
	root := sessionsDir()
	if root == "" {
		return "", nil
	}
	pattern := filepath.Join(root, "*", "*", "*", "rollout-*-"+sessionID+".jsonl")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", fmt.Errorf("codex: glob rollouts: %w", err)
	}
	if len(matches) == 0 {
		return "", nil
	}
	return matches[0], nil
}

// executeArgs builds the full codex argv for the interactive path. It
// never emits `codex resume <sid>` (see the package comment), so the
// argv does not depend on r.NewSession or r.SessionID. Kept separate
// from Execute so the argument shape (and its dependence on AddDirs)
// is unit-testable without shelling out.
func executeArgs(r agent.Request) []string {
	return interactiveArgs(r, false)
}

// interactiveArgs is executeArgs, or with remote set the argv for a TUI
// attached to an app-server: a remote TUI refuses --add-dir, so the
// clone and every stage add-dir become absolute write grants in the
// permissions profile instead, with .git writable as under
// :workspace_roots. The server takes the same profile (serverArgs), so
// the write boundary is the one an embedded session has.
func interactiveArgs(r agent.Request, remote bool) []string {
	var args []string
	if remote {
		roots := append([]string{}, r.AddDirs...)
		if r.ClonePath != "" {
			roots = append([]string{r.ClonePath}, roots...)
		}
		args = commonArgsRoots("", r.Prompt, roots)
	} else {
		args = commonArgs(r.ClonePath, r.Prompt)
		// Stage-provided AddDirs (dev-env MOE_HOME / MOE_DEV_TMPDIR) widen
		// the writable scope alongside the clone path commonArgs passes.
		// Loop shape mirrors executeOneShotArgs's so the two call sites
		// stay structurally identical.
		for _, d := range r.AddDirs {
			args = append(args, "--add-dir", d)
		}
	}
	// --model mirrors the one-shot path; empty leaves the flag off so
	// codex uses its configured default.
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	// Interactive mode uses the same approval posture as the one-shot
	// path. The sandbox and add-dir set remain the write boundary;
	// failures return to the model/operator instead of asking for
	// approval.
	args = append(args, "--ask-for-approval", "never")
	// Codex builds its pane title from a fixed list of items, none of
	// them free text, and no launch flag names a thread, so MoE cannot
	// hand it the stage title. An empty list makes Codex manage no title
	// and the one MoE wrote at stage entry stands. Its OSC 7501 status
	// reporting is gated separately and stays on. `codex exec` draws no
	// interface, so the one-shot path doesn't carry this.
	args = append(args, "-c", "tui.terminal_title=[]")
	// The -c overrides above already force codex's embedded app server;
	// --no-daemon only makes that choice explicit so codex stops warning
	// "Running without the shared background server". The flag exists
	// from codex 0.156.0; `codex exec` has no such flag and never
	// consults the daemon, so the one-shot path doesn't carry it.
	args = append(args, "--no-daemon")
	if r.InitialPrompt != "" {
		args = append(args, r.InitialPrompt)
	}
	return args
}

// executeOneShotArgs builds the full codex argv for the non-interactive
// streaming path (`codex exec --json …`). Same testability rationale
// as executeArgs.
func executeOneShotArgs(r agent.OneShotRequest) []string {
	args := commonArgs(r.ClonePath, r.Prompt)
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	for _, d := range r.AddDirs {
		args = append(args, "--add-dir", d)
	}
	// Pin approval to "never": `codex exec` has no `--ask-for-approval`
	// flag, so a non-`never` `approval_policy` in `~/.codex/config.toml`
	// would abort the turn at the approval gate. The sandbox still
	// enforces add-dirs.
	args = append(args, "-c", "approval_policy=never")
	cmdArgs := append([]string{"exec", "--json", "--skip-git-repo-check"}, args...)
	cmdArgs = append(cmdArgs, r.UserPrompt)
	return cmdArgs
}

// gitWritableProfile is the permissions profile MoE defines and selects
// for every codex turn. It reproduces what `--sandbox workspace-write`
// grants (root read, tmpdir + /tmp write, cwd and every `--add-dir`
// root writable) and adds the one thing that mode withholds: `.git`
// write inside those roots. Command networking is enabled separately so
// stage tools such as gh can use the operator's existing credentials.
//
// Defined inline rather than referenced from the operator's
// `~/.codex/config.toml` because a profile MoE depends on but doesn't
// ship can silently stop existing — an earlier `workspace-git` profile
// sat in the operator's config looking correct for weeks while codex
// ignored it, and nothing surfaced that until a stage couldn't commit.
//
// `":slash_tmp" = "write"` is load-bearing: without it the profile-only
// shape sets `exclude_slash_tmp`, which would take away the `/tmp`
// surface `--sandbox workspace-write` gives today (dev-env scratch
// dirs, tools that hardcode /tmp).
//
// There is deliberately no `":project_roots"` entry. The operator-config
// profile this replaces carried one, but codex 0.144.6 doesn't know the
// name — selecting a profile containing it prints "Configured filesystem
// path `:project_roots` is not recognized by this version of Codex and
// will be ignored" twice on every interactive turn. It was never doing
// anything: `:workspace_roots` covers cwd plus every `--add-dir`, which
// is MoE's entire geometry. The warning only surfaced once the profile
// started being applied at all — `--sandbox` used to override it before
// codex got as far as validating it.
const (
	gitWritableProfileName = "moe-workspace-git"
	gitWritableProfile     = `permissions.` + gitWritableProfileName + `.filesystem={ ` +
		`":root" = "read", ":tmpdir" = "write", ":slash_tmp" = "write", ` +
		`":workspace_roots" = { "." = "write", ".git" = "write" } }`
	gitWritableProfileNetwork = `permissions.` + gitWritableProfileName + `.network.enabled=true`
)

// commonArgs builds the codex flag set shared across exec and
// interactive: developer-instructions injection, the sandbox permissions
// profile, and the per-stage clone add-dir.
//
// cwd-inversion shape: every stage runs cwd = bureaucracy worktree,
// which the profile's writable workspace root covers automatically — no
// explicit `--add-dir <root>` needed. Code-bearing stages reach the
// project clone via add-dir while cwd sits on the bureaucracy worktree;
// AGENTS.md discovery walks from cwd up to the git root, so
// project-specific AGENTS.md under the clone is no longer auto-loaded
// and is handled separately (system prompt or symlink) where needed.
// Document-only stages have an empty clonePath; cwd alone gives them
// the canvas's writable surface.
func commonArgs(clonePath, systemPrompt string) []string {
	return commonArgsRoots(clonePath, systemPrompt, nil)
}

// gitWritableProfileRoots is gitWritableProfile with extra absolute
// roots granted write, .git included.
func gitWritableProfileRoots(roots []string) string {
	if len(roots) == 0 {
		return gitWritableProfile
	}
	var extra strings.Builder
	for _, r := range roots {
		fmt.Fprintf(&extra, `, %s = { "." = "write", ".git" = "write" }`, tomlBasic(r))
	}
	return strings.TrimSuffix(gitWritableProfile, " }") + extra.String() + " }"
}

// tomlBasic quotes s as a TOML basic string.
func tomlBasic(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func commonArgsRoots(clonePath, systemPrompt string, roots []string) []string {
	args := []string{
		"-c", "developer_instructions=" + tomlMultilineBasic(systemPrompt),
	}
	// No `--sandbox workspace-write` here, deliberately. On codex
	// 0.144.x the explicit flag overrides `default_permissions`, so the
	// profile below would be parsed, reported in the rollout, and then
	// ignored — `.git` stayed read-only on every workspace root. What
	// let commits through at all was a codex carveout that lifts `.git`
	// protection only when *every* segment of the shell chain is a
	// mutating git command: `git add && git commit` landed, while
	// `git status && git add && git commit` (or any `git diff`, or a
	// `gofmt` prefix) hit EROFS. That is the whole "intermittency" —
	// it tracked whether the model happened to prepend a status check.
	// Selecting the profile alone drops the flag override and makes
	// `.git` genuinely writable, chain shape irrelevant. The sandbox
	// stays on: the profile bounds writes exactly as before.
	args = append(args, "-c", gitWritableProfileRoots(roots))
	// Network access defaults off in a permissions profile. Enable it for
	// ordinary development tools; without the proxy this is intentionally
	// direct command networking rather than a destination allowlist.
	args = append(args, "-c", gitWritableProfileNetwork)
	args = append(args, "-c", "default_permissions="+gitWritableProfileName)
	if clonePath != "" {
		args = append(args, "--add-dir", clonePath)
	}
	return args
}

// tomlMultilineBasic encodes s as a TOML multi-line basic string
// (`"""..."""`). Escapes the only sequences TOML treats specially in
// that context: backslashes (which start escape sequences) and
// literal `"""` (which ends the string). All other content — newlines,
// tabs, UTF-8 — passes through verbatim. This sidesteps the
// "prose-accidentally-parses-as-TOML" risk by always taking the
// string-parse path.
func tomlMultilineBasic(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"""`, `\"""`)
	return `"""` + s + `"""`
}

// rolloutSnapshot records paths across every date shard. Paths, rather
// than mtimes, exclude old sessions touched during this turn.
func rolloutSnapshot() (map[string]struct{}, error) {
	root := sessionsDir()
	if root == "" {
		return nil, errors.New("sessions directory unavailable")
	}
	snapshot := make(map[string]struct{})
	info, err := os.Stat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return snapshot, nil // Codex may not have created sessions/ yet.
	}
	if err != nil {
		return nil, fmt.Errorf("stat sessions directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("sessions path %s is not a directory", root)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve sessions directory: %w", err)
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		parts := strings.Split(rel, string(os.PathSeparator))
		if entry.IsDir() && len(parts) > 3 {
			return filepath.SkipDir
		}
		if !entry.IsDir() && len(parts) == 4 && strings.HasPrefix(entry.Name(), "rollout-") && strings.HasSuffix(entry.Name(), ".jsonl") {
			snapshot[path] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan rollouts: %w", err)
	}
	return snapshot, nil
}

// errNoRollout is discoverSessionID's answer when the turn created no
// interactive rollout for cwd at all, as opposed to one it can't
// safely bind. Execute falls back to the stored id on it.
var errNoRollout = errors.New("no interactive rollout")

// discoverSessionID accepts exactly one new interactive rollout owned by
// cwd. A missing or ambiguous owner cannot safely bind the run.
func discoverSessionID(before map[string]struct{}, cwd string) (string, error) {
	return discoverSessionIDFrom(before, cwd, "cli")
}

// appServerSource is the session source an app-server records for a
// thread a remote TUI started (observed on 0.173.0).
const appServerSource = "vscode"

// discoverSessionIDFrom is discoverSessionID for rollouts whose session
// source is source: "cli" for an embedded TUI, appServerSource for one
// attached to MoE's app-server.
func discoverSessionIDFrom(before map[string]struct{}, cwd, source string) (string, error) {
	after, err := rolloutSnapshot()
	if err != nil {
		return "", err
	}
	var sid string
	for path := range after {
		if _, existed := before[path]; existed {
			continue
		}
		file, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("open %s: %w", path, err)
		}
		var meta struct {
			Type    string `json:"type"`
			Payload struct {
				ID     string          `json:"id"`
				Cwd    string          `json:"cwd"`
				Source json.RawMessage `json:"source"`
			} `json:"payload"`
		}
		decodeErr := json.NewDecoder(file).Decode(&meta)
		closeErr := file.Close()
		if decodeErr != nil {
			return "", fmt.Errorf("decode %s session metadata: %w", path, decodeErr)
		}
		if closeErr != nil {
			return "", fmt.Errorf("close %s: %w", path, closeErr)
		}
		if meta.Type != "session_meta" || meta.Payload.ID == "" || meta.Payload.Cwd == "" || len(meta.Payload.Source) == 0 {
			return "", fmt.Errorf("incomplete session metadata in %s", path)
		}
		cli, err := sessionSourceIs(meta.Payload.Source, source)
		if err != nil {
			return "", fmt.Errorf("invalid session source in %s: %w", path, err)
		}
		id := parseSessionIDFromFilename(path)
		if !validSessionID(id) || meta.Payload.ID != id {
			return "", fmt.Errorf("session ID mismatch in %s", path)
		}
		if !cli || !filepath.IsAbs(meta.Payload.Cwd) || filepath.Clean(meta.Payload.Cwd) != filepath.Clean(cwd) {
			continue
		}
		if sid != "" {
			return "", fmt.Errorf("multiple interactive rollouts for %s", cwd)
		}
		sid = id
	}
	if sid == "" {
		return "", fmt.Errorf("%w for %s", errNoRollout, cwd)
	}
	return sid, nil
}

// Codex serializes SessionSource as a string for unit variants and as a
// tagged object for custom, internal, and subagent variants.
func cliSessionSource(raw json.RawMessage) (bool, error) {
	return sessionSourceIs(raw, "cli")
}

// sessionSourceIs reports whether a rollout's source is the unit variant
// want, validating the other variants as cliSessionSource always has.
func sessionSourceIs(raw json.RawMessage, want string) (bool, error) {
	var name string
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &name); err != nil {
			return false, err
		}
		if name == "" {
			return false, errors.New("empty source")
		}
		return name == want, nil
	}
	if raw[0] != '{' {
		return false, fmt.Errorf("expected string or object, got %s", raw)
	}
	var variants map[string]json.RawMessage
	if err := json.Unmarshal(raw, &variants); err != nil {
		return false, err
	}
	if len(variants) != 1 {
		return false, errors.New("source object must have one variant")
	}
	for variant, value := range variants {
		switch variant {
		case "custom", "internal":
			if value[0] != '"' {
				return false, fmt.Errorf("%s source must be a string", variant)
			}
			if err := json.Unmarshal(value, &name); err != nil {
				return false, err
			}
			if variant == "internal" && name != "memory_consolidation" {
				return false, fmt.Errorf("unknown internal source %q", name)
			}
		case "subagent":
			if value[0] == '"' {
				if err := json.Unmarshal(value, &name); err != nil {
					return false, err
				}
				if name != "review" && name != "compact" && name != "memory_consolidation" {
					return false, fmt.Errorf("unknown subagent source %q", name)
				}
			} else {
				var subagent map[string]json.RawMessage
				if err := json.Unmarshal(value, &subagent); err != nil {
					return false, err
				}
				if len(subagent) != 1 {
					return false, errors.New("subagent source must have one variant")
				}
				for kind, details := range subagent {
					switch kind {
					case "other":
						if details[0] != '"' {
							return false, errors.New("subagent other source must be a string")
						}
					case "thread_spawn":
						var spawn struct {
							ParentThreadID string `json:"parent_thread_id"`
							Depth          *int   `json:"depth"`
						}
						if err := json.Unmarshal(details, &spawn); err != nil {
							return false, err
						}
						if !validSessionID(spawn.ParentThreadID) || spawn.Depth == nil {
							return false, errors.New("incomplete subagent thread spawn")
						}
					default:
						return false, fmt.Errorf("unknown subagent source variant %q", kind)
					}
				}
			}
		default:
			return false, fmt.Errorf("unknown source variant %q", variant)
		}
	}
	return false, nil
}

func validSessionID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// parseSessionIDFromFilename extracts the trailing UUID from a codex
// rollout filename. Format: `rollout-<ISO-timestamp>-<uuid>.jsonl`.
// The uuid is the last hyphen-delimited segment of the basename
// (minus extension); a UUID contains four hyphens of its own (3+1
// versioning), so we count back from the end rather than split on
// "-".
func parseSessionIDFromFilename(path string) string {
	base := filepath.Base(path)
	base = strings.TrimSuffix(base, ".jsonl")
	parts := strings.Split(base, "-")
	const uuidParts = 5
	if len(parts) < uuidParts {
		return ""
	}
	return strings.Join(parts[len(parts)-uuidParts:], "-")
}

// pipeExecProgress reads codex's `--json` event stream and writes
// one-line-per-tool progress to w, mirroring claude's
// pipeOneShotProgress shape. The session id (from `thread.started`)
// is sent on sidCh exactly once; subsequent thread.started events
// (codex doesn't currently emit more than one per session) are
// dropped on a full channel.
func pipeExecProgress(r io.Reader, w io.Writer, trimRoot string, sidCh chan<- string) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev codexEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			if ev.ThreadID != "" {
				select {
				case sidCh <- ev.ThreadID:
				default:
				}
			}
		case "item.started":
			if ev.Item == nil || ev.Item.Type != "command_execution" {
				continue
			}
			fmt.Fprintf(w, "> %s\n", renderCommandExecution(ev.Item, trimRoot))
		}
	}
	// Scanner stops at its bounded token limit. Say so, or progress just goes
	// quiet; then keep draining so capture remains complete and the child
	// cannot block on a full pipe before Wait. ErrClosed is DrainThenWait's
	// deadline force-close, not news.
	if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		fmt.Fprintf(w, "> progress stopped: %v\n", err)
	}
	_, _ = io.Copy(io.Discard, r)
}

// codexEvent is the minimum subset of `codex exec --json` we read.
// The full event vocabulary is thread.started / turn.started /
// item.started / item.completed / turn.completed; we render the
// command_execution items and pluck thread_id from thread.started.
type codexEvent struct {
	Type     string     `json:"type"`
	ThreadID string     `json:"thread_id,omitempty"`
	Item     *codexItem `json:"item,omitempty"`
}

type codexItem struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Command string `json:"command,omitempty"`
	Text    string `json:"text,omitempty"`
}

// renderCommandExecution turns a command_execution item into a short
// progress line. Codex tool calls are nearly always
// `/bin/bash -lc <cmd>`, so we strip that wrapper to keep the line
// readable. Trim absolute paths under trimRoot so the output stays
// short on a deep bureaucracy clone.
func renderCommandExecution(it *codexItem, trimRoot string) string {
	cmd := it.Command
	for _, prefix := range []string{`/bin/bash -lc "`, `/bin/bash -lc `, `bash -lc "`, `bash -lc `} {
		if after, ok := strings.CutPrefix(cmd, prefix); ok {
			cmd = after
			cmd = strings.TrimSuffix(cmd, `"`)
			break
		}
	}
	if trimRoot != "" {
		cmd = strings.ReplaceAll(cmd, trimRoot+"/", "")
	}
	if len(cmd) > 80 {
		cmd = cmd[:79] + "…"
	}
	return "bash: " + cmd
}
