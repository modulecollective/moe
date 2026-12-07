package cli

import (
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/banner"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
)

// hookEvent is the named gate point a hook fires at. Declaring the
// type keeps the call sites explicit instead of stringly-typed; today
// only pre-push is wired up.
type hookEvent string

// hookEventPrePush fires after the built-in rebase-onto-default check
// and before the actual `git push`. "Pre-push, post-rebase": project
// scripts see the tree that's about to be pushed, not the pre-rebase
// tree the operator was editing. That's load-bearing — running gofmt /
// vet / etc. against the pre-rebase tree is exactly how a concurrent
// edit to the same surface slips past local hooks and breaks CI.
const hookEventPrePush hookEvent = "pre-push"

// hookFailure is the dispatcher's "a hook said no" error. Project
// scripts emit this on non-zero exit; the chain-back uses event +
// script + output to build the kickoff prompt.
type hookFailure struct {
	event  hookEvent
	script string
	output string
}

func (e *hookFailure) Error() string {
	return fmt.Sprintf("hooks: %s/%s failed", e.event, e.script)
}

// hookEnv carries the run context exposed to a hook. The dispatcher
// exports the MOE_* vars to project scripts (after any dev-env, so
// they always win) and passes the struct directly to built-ins.
type hookEnv struct {
	Project      string
	Run          string
	Document     string
	Workflow     string
	Sandbox      string
	Bureaucracy  string
	TargetBranch string
	remoteGit    push.RemoteGit
}

func (e hookEnv) envVars() []string {
	return []string{
		"MOE_PROJECT=" + e.Project,
		"MOE_RUN=" + e.Run,
		"MOE_DOCUMENT=" + e.Document,
		"MOE_WORKFLOW=" + e.Workflow,
		"MOE_SANDBOX=" + e.Sandbox,
		"MOE_BUREAUCRACY=" + e.Bureaucracy,
		"MOE_TARGET_BRANCH=" + e.TargetBranch,
	}
}

// builtinHook is a Go-side gate registered against a hook event.
// Built-ins run before project scripts so the scripts see the tree
// the rebase produced. Returning a non-nil error halts the chain;
// richer error types (e.g. *rebaseConflictError) flow through
// unchanged so the caller can errors.As on them and drive a custom
// chain-back. The returned map is the env this built-in contributes to
// the project scripts (the dev-env refresh returns the run's dev-env);
// nil contributes nothing.
type builtinHook struct {
	Name string
	Run  func(env hookEnv, stdout, stderr io.Writer) (map[string]string, error)
}

var builtinHooks = map[hookEvent][]builtinHook{}

// registerBuiltinHook appends a built-in to the per-event chain.
// Called from init() in whichever file owns the built-in.
func registerBuiltinHook(event hookEvent, h builtinHook) {
	builtinHooks[event] = append(builtinHooks[event], h)
}

// runHooks dispatches the registered built-ins for event, then the
// project drop-in directory. Built-ins run first so project scripts
// vet the post-rebase tree (the one about to be pushed) instead of
// the pre-rebase tree the operator was editing — see hookEventPrePush.
// The env maps the built-ins return are merged in built-in order and
// handed to the scripts. Returns nil on success, *hookFailure when a
// project script exits non-zero, or whatever error type a built-in
// chooses to return. A missing or empty hooks dir is a no-op.
func runHooks(root string, event hookEvent, env hookEnv, stdout, stderr io.Writer) error {
	devEnv := map[string]string{}
	for _, b := range builtinHooks[event] {
		contrib, err := b.Run(env, stdout, stderr)
		if err != nil {
			return err
		}
		maps.Copy(devEnv, contrib)
	}
	return runProjectHookScripts(root, event, env, devEnv, stdout, stderr)
}

// runProjectHookScripts walks projects/<p>/hooks/<event>.d in lex
// order, executes each executable script with CWD = sandbox clone,
// and returns *hookFailure on the first non-zero exit. Each script's
// environment is moe's own, then devEnv, then the MOE_* vars: scripts
// find the tools the dev-env put on PATH, and a dev-env script can't
// redirect MOE_SANDBOX or MOE_BUREAUCRACY for the gate.
func runProjectHookScripts(root string, event hookEvent, env hookEnv, devEnv map[string]string, stdout, stderr io.Writer) error {
	dirRel := filepath.Join(project.Dir(env.Project), "hooks", string(event)+".d")
	dir := filepath.Join(root, dirRel)
	// listExecutables filters dotfiles + non-executables upfront so the
	// section header can name an accurate count. The walker shares the
	// "missing dir / empty dir → silent no-op" contract pre-push relies
	// on for projects with no hooks installed.
	scripts, err := listExecutables(dir)
	if err != nil {
		return fmt.Errorf("hooks: list %s: %w", dir, err)
	}
	if len(scripts) == 0 {
		return nil
	}
	banner.HookSection(stdout, string(event)+" hooks", len(scripts), dirRel)

	for _, name := range scripts {
		path := filepath.Join(dir, name)
		rel := filepath.Join(dirRel, name)
		banner.HookStart(stdout, name)
		start := time.Now()

		// Capture stdout + stderr into one buffer for the chain-back
		// kickoff while passing each stream through live to its own
		// sink — pre-push scripts emit human status lines on both
		// streams and the failure-time output is the same text the
		// operator just read. os/exec copies the two pipes on two
		// goroutines, so one lock spans each chunk's capture and live
		// write: the capture holds every byte of both streams, and no
		// sink (even one passed as both stdout and stderr) is written
		// concurrently. Order within a stream is exact and each chunk
		// lands whole; the order of chunks across streams is not.
		var mu sync.Mutex
		var captured strings.Builder
		cmd := exec.Command(path)
		cmd.Dir = env.Sandbox
		cmd.Env = append(append(os.Environ(), mapToEnv(devEnv)...), env.envVars()...)
		cmd.Stdout = &lockedWriter{mu: &mu, w: io.MultiWriter(&captured, stdout)}
		cmd.Stderr = &lockedWriter{mu: &mu, w: io.MultiWriter(&captured, stderr)}
		runErr := cmd.Run()
		banner.HookDone(stdout, name, time.Since(start))
		if runErr != nil {
			return &hookFailure{
				event:  event,
				script: rel,
				output: captured.String(),
			}
		}
	}
	return nil
}

// lockedWriter serialises writes to w under a mutex it may share with
// other lockedWriters.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// openCodeSessionForHookFailure builds the generic chain-back kickoff for
// project hook failures. It names the failing event + script, dumps the
// captured output verbatim, and opens a fresh build session against the same
// run. The session's exit code is propagated so a clean fix-and-commit lets
// the workflow's chain prompt offer push next — same shape `moe <wf> code`
// already produces (interactive recovery). A headless recovery skips that
// prompt and returns to the cascade's push retry loop instead — see
// openCodeRecoverySession. Built-ins with richer semantics (the rebase check) keep
// their own kickoff — see openCodeSessionForRebaseConflict. The second return
// is a *PushDeferredError marking the deferral so the cascade renders
// "deferred to recovery" instead of mistaking the recovery's clean exit for a
// successful ship.
//
// Overridable in tests.
var openCodeSessionForHookFailure = func(md *run.Metadata, fail *hookFailure, headless bool, stdout, stderr io.Writer) (int, error) {
	kickoff := buildHookFailureKickoff(md.Workflow, fail)
	return openCodeRecoverySession(md, "hook-failure", headless, kickoff, stdout, stderr)
}

// openCodeRecoverySession owns the common push-recovery session shape:
// build document, sandbox on, optional headless one-shot, and typed
// deferral for the cascade. The post-turn chain prompt is preserved for
// interactive recovery (so the operator is offered the push retry) but
// suppressed for headless, so the recovery returns cleanly and the
// cascade's push retry loop regains control instead of blocking on a
// prompt no one can answer.
//
// The recovery is a "build" turn, but the stage it should chain to is
// push, not build's successor (review): NextStageOverride: "push" makes the
// interactive prompt offer the push retry. "push" is a literal because
// the recovery is only ever reached from the push gate (see push.go) —
// push is, by construction, the stage being retried.
func openCodeRecoverySession(md *run.Metadata, recovery string, headless bool, kickoff string, stdout, stderr io.Writer) (int, error) {
	if headless {
		moePrintf(stderr, "       opening a headless build recovery turn for %s; will retry push if recovery resolves cleanly\n", recovery)
	} else {
		moePrintf(stderr, "       opening a fresh build session for %s; the chain prompt will offer push next\n", recovery)
	}
	code, park := openRecoveryStageSession(md, "build", "push", headless, kickoff, stdout, stderr)
	return code, &PushDeferredError{
		Recovery:     recovery,
		Project:      md.Project,
		Run:          md.ID,
		recoveryPark: park,
	}
}

// openRecoveryStageSession is the bare recovery-turn seam both the
// push-gate recovery and the review-gate kickback share: open the
// named document with the sandbox on and the kickoff as its initial
// prompt, and set NextStageOverride so the post-turn chain prompt
// re-offers the stage being retried rather than the document's ordinary
// successor.
//
//   - document is the stage to open — "build" for both push recovery and
//     a review kickback that lands in build, "design" for a kickback
//     the operator routes to design instead.
//   - override is the stage to re-offer once the document commits —
//     "push" for push recovery, or the blocked stage ("review")
//     for a kickback, so the chain re-runs the gate that blocked.
//   - headless runs one recovery turn and returns to the cascade.
//     Interactive recovery keeps the post-turn chain prompt.
//
// Push recovery wraps this with its *PushDeferredError contract; the
// kickback path returns the exit code in either mode. Keeping
// the deferred-error bookkeeping in openCodeRecoverySession rather than
// here is deliberate: a kickback is not a push deferral, so it should
// not manufacture one.
//
// Design and directory-form documents must be stamped ready before the
// recovery hands on to its destination. The interactive path gets that
// check from the post-turn chain prompt; a headless recovery has no
// prompt, so the check runs here and an unready stage exits 1 — the
// caller's retry (push) or re-dispatch (review) never runs over
// unverified work.
func openRecoveryStageSession(md *run.Metadata, document, override string, headless bool, kickoff string, stdout, stderr io.Writer) (int, string) {
	var landed bool
	skeleton := ""
	if document == "design" {
		skeleton = designCanvasSkeleton
	}
	code := runStageSession(md.Project, md.ID, document, stageSessionOpts{
		CommitFilings:          true,
		CanvasSkeleton:         skeleton,
		ValidateEntry:          sdlcSessionEntry,
		NeedsSandbox:           true,
		EnforceSandboxBoundary: document == "design",
		Headless:               headless,
		InitialPrompt:          kickoff,
		NextStageOverride:      override,
		ExtraStagePaths:        stageCommitPathsPresent,
		turnLanded:             &landed,
	}, stdout, stderr)
	if !headless || (code != 0 && !landed) {
		return code, ""
	}
	root, err := findRoot(stderr)
	if err != nil {
		if code != 0 {
			return code, ""
		}
		return 1, ""
	}
	gateCode, park := requireStageReady(root, md, document, stderr)
	if code != 0 {
		return code, park
	}
	return gateCode, park
}

// requireStageReady returns a park reason when the stage's gate refuses
// advancement. Read errors stop the caller without establishing a verdict.
func requireStageReady(root string, md *run.Metadata, stage string, stderr io.Writer) (int, string) {
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return 0, ""
	}
	problems, err := wf.StageGateProblems(root, md, stage)
	if err != nil {
		moePrintf(stderr, "%s gate: %v\n", stage, err)
		return 1, ""
	}
	if len(problems) > 0 {
		moePrintf(stderr, "%s", stageNotReadyMessage(root, wf.Name, md, stage, problems))
		if stageNominatedClose(root, md, stage) {
			return 1, stage + " nominated close"
		}
		return 1, stage + " gate is blocked"
	}
	return 0, ""
}

// buildHookFailureKickoff carries the failed hook's evidence into build.
func buildHookFailureKickoff(workflow string, f *hookFailure) string {
	var b strings.Builder
	fmt.Fprintf(&b, "`moe %s push`: %s hook `%s` failed.\n\n", workflow, f.event, f.script)
	if f.output == "" {
		b.WriteString("(the hook produced no output)\n\n")
	} else {
		b.WriteString("Output:\n\n")
		b.WriteString(f.output)
		if !strings.HasSuffix(f.output, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("Leave a committed fix in the sandbox. After a ready recovery, the harness offers or retries push.\n")
	return b.String()
}

// buildKickbackKickoff is shared by recovery turns in build and design.
func buildKickbackKickoff(workflow, blockedStage, canvas string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "`moe %s %s` returned a blocked gate. Canvas verbatim:\n\n", workflow, blockedStage)
	b.WriteString(canvas)
	if !strings.HasSuffix(canvas, "\n") {
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString("Record a disposition and verification for each blocking finding. In design, address findings on the canvas with the source tree read-only. In build, cover every site in the diff with the same defect and list the sites you swept. ")
	fmt.Fprintf(&b, "After a ready recovery, the harness offers or retries `moe %s %s`.\n", workflow, blockedStage)
	return b.String()
}
