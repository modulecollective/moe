package cli

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/run"
)

// bothStreamsHookLines is how many numbered lines bothStreamsHook
// writes to each stream — enough that the two copy goroutines os/exec
// starts overlap their writes.
const bothStreamsHookLines = 300

// bothStreamsHook prints numbered lines alternately to stdout and
// stderr, then exits 3.
var bothStreamsHook = fmt.Sprintf(`#!/bin/sh
i=1
while [ $i -le %d ]; do
  echo "out-$i"
  echo "err-$i" >&2
  i=$((i+1))
done
exit 3
`, bothStreamsHookLines)

// assertStreamLines checks that text holds every "<prefix>-N" line in
// order. Lines from the other stream may sit between them.
func assertStreamLines(t *testing.T, what, text, prefix string) {
	t.Helper()
	next := 1
	for line := range strings.SplitSeq(text, "\n") {
		if !strings.HasPrefix(line, prefix+"-") {
			continue
		}
		if want := fmt.Sprintf("%s-%d", prefix, next); line != want {
			t.Fatalf("%s: got line %q, want %q", what, line, want)
		}
		next++
	}
	if got := next - 1; got != bothStreamsHookLines {
		t.Fatalf("%s: %d %s lines, want %d", what, got, prefix, bothStreamsHookLines)
	}
}

func assertNoStreamLines(t *testing.T, what, text, prefix string) {
	t.Helper()
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasPrefix(line, prefix+"-") {
			t.Fatalf("%s: holds line %q from the other stream", what, line)
		}
	}
}

func bothStreamsHookEnv(t *testing.T) (root string, env hookEnv) {
	t.Helper()
	root = t.TempDir()
	writeHookScript(t, root, "tele", "pre-push", "10-both.sh", bothStreamsHook)
	return root, hookEnv{Project: "tele", Run: "r1", Sandbox: t.TempDir(), Bureaucracy: root}
}

// TestRunProjectHookScriptsCapturesBothStreams: a failing hook that
// writes both streams hands back every line of each, in per-stream
// order, while live output stays on its own stream. Cross-stream order
// is not asserted — two pipes give no such guarantee.
func TestRunProjectHookScriptsCapturesBothStreams(t *testing.T) {
	root, env := bothStreamsHookEnv(t)
	var stdout, stderr bytes.Buffer
	err := runProjectHookScripts(root, hookEventPrePush, env, nil, &stdout, &stderr)
	fail, ok := err.(*hookFailure)
	if !ok {
		t.Fatalf("err = %v (%T), want *hookFailure", err, err)
	}
	assertStreamLines(t, "capture", fail.output, "out")
	assertStreamLines(t, "capture", fail.output, "err")
	assertStreamLines(t, "stdout", stdout.String(), "out")
	assertNoStreamLines(t, "stdout", stdout.String(), "err")
	assertStreamLines(t, "stderr", stderr.String(), "err")
	assertNoStreamLines(t, "stderr", stderr.String(), "out")
}

// writerOnly hides a sink's concrete type so os/exec sees two distinct
// writers and opens two pipes rather than sharing one.
type writerOnly struct{ w io.Writer }

func (w writerOnly) Write(p []byte) (int, error) { return w.w.Write(p) }

// TestRunProjectHookScriptsSharedSink: one sink passed as both stdout
// and stderr receives every line from both streams, and the runner
// never writes it from two goroutines at once (the race detector
// enforces the latter under make test-race).
func TestRunProjectHookScriptsSharedSink(t *testing.T) {
	root, env := bothStreamsHookEnv(t)
	var sink bytes.Buffer
	err := runProjectHookScripts(root, hookEventPrePush, env, nil, writerOnly{&sink}, writerOnly{&sink})
	fail, ok := err.(*hookFailure)
	if !ok {
		t.Fatalf("err = %v (%T), want *hookFailure", err, err)
	}
	assertStreamLines(t, "sink", sink.String(), "out")
	assertStreamLines(t, "sink", sink.String(), "err")
	assertStreamLines(t, "capture", fail.output, "out")
	assertStreamLines(t, "capture", fail.output, "err")
}

// TestHookFirePrePushKeepsBothStreams: `moe hook fire pre-push` runs
// the same tee. A failing both-stream hook exits 1 and each buffer
// holds its own stream in full.
func TestHookFirePrePushKeepsBothStreams(t *testing.T) {
	root, sandboxPath, _, md, pj := prePushFireFixture(t, "#!/bin/sh\n", bothStreamsHook)
	var stdout, stderr bytes.Buffer
	if code := dispatchHookFire(root, sandboxPath, pj, md, "pre-push", &stdout, &stderr); code != 1 {
		t.Fatalf("exit=%d, want 1", code)
	}
	assertStreamLines(t, "stdout", stdout.String(), "out")
	assertNoStreamLines(t, "stdout", stdout.String(), "err")
	assertStreamLines(t, "stderr", stderr.String(), "err")
	assertNoStreamLines(t, "stderr", stderr.String(), "out")
}

// TestPushHookFailureKickoffCarriesBothStreams: through `moe sdlc
// push`, a hook that writes a distinct message to each stream reaches
// the recovery kickoff with both messages.
func TestPushHookFailureKickoffCarriesBothStreams(t *testing.T) {
	f := newPushFixture(t)
	f.writeReviewGate(blockedPushReview)
	writeHookScript(t, f.root, f.projectID, "pre-push", "10-fail.sh", `#!/bin/sh
echo 'lint: stdout finding'
echo 'lint: stderr finding' >&2
exit 7
`)

	var captured *hookFailure
	prev := openCodeSessionForHookFailure
	openCodeSessionForHookFailure = func(md *run.Metadata, fail *hookFailure, _ bool, _, _ io.Writer) (int, error) {
		captured = fail
		return 1, &PushDeferredError{Recovery: "hook-failure", Project: md.Project, Run: md.ID}
	}
	t.Cleanup(func() { openCodeSessionForHookFailure = prev })

	stdout, stderr, code := f.runInRoot("sdlc", "push", "--force", f.projectID+"/"+f.runID)
	if code == 0 {
		t.Fatalf("expected non-zero exit on hook failure; stdout=%s stderr=%s", stdout, stderr)
	}
	if captured == nil {
		t.Fatal("expected chain-back to be invoked with hook failure context")
	}
	kickoff := buildHookFailureKickoff("sdlc", captured)
	for _, want := range []string{"lint: stdout finding\n", "lint: stderr finding\n"} {
		if !strings.Contains(kickoff, want) {
			t.Fatalf("kickoff missing %q:\n%s", want, kickoff)
		}
	}
}
