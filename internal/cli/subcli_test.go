package cli

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// TestSDLCRegistered verifies the init() in sdlc.go actually wired the
// sdlc workflow into both registries and exposed it as the top-level
// `moe sdlc` command. Guards against a future refactor silently
// dropping either half of the group + workflow pair.
func TestSDLCRegistered(t *testing.T) {
	if _, err := lookupWorkflow("sdlc"); err != nil {
		t.Fatal(err)
	}
	g, err := lookupGroup("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	if g.Summary == "" {
		t.Fatal("sdlc group summary should not be empty")
	}
	var out, errb bytes.Buffer
	// `moe sdlc` (no subcommand) should print sub-usage and exit 0.
	code := Run([]string{"sdlc"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	// Match the subcommand column, not a bare substring: "code" once
	// passed here long after the verb was retired because the word
	// occurred elsewhere in the usage text.
	for _, want := range []string{"new", "design", "build", "review", "push", "shell", "reopen"} {
		if !strings.Contains(out.String(), "\n  "+want+" ") {
			t.Fatalf("sdlc usage missing subcommand %q: %q", want, out.String())
		}
	}
	for _, retired := range []string{"code", "test"} {
		if strings.Contains(out.String(), "\n  "+retired+" ") {
			t.Fatalf("sdlc usage lists retired subcommand %q: %q", retired, out.String())
		}
	}
}

// TestHelpOneLinersListRegisteredVerbs pins the composed top-level
// summary at the real registry: `moe help`'s sdlc line must carry verbs
// the old hand-written string omitted (shell, reopen). Guards the
// generated-from-dispatch-table contract end to end.
func TestHelpOneLinersListRegisteredVerbs(t *testing.T) {
	var out, errb bytes.Buffer
	if code := Run([]string{"help"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	var sdlcLine string
	for line := range strings.SplitSeq(out.String(), "\n") {
		if strings.HasPrefix(line, "  sdlc ") {
			sdlcLine = line
			break
		}
	}
	if sdlcLine == "" {
		t.Fatalf("no sdlc line in help output: %q", out.String())
	}
	for _, want := range []string{"shell", "reopen"} {
		if !strings.Contains(sdlcLine, want) {
			t.Fatalf("sdlc one-liner missing %q: %q", want, sdlcLine)
		}
	}
}

// TestStageWorkflowsRegisteredAsTopLevel guards the dual-registration
// contract: every commandGroup that paired with a workflowDef installs a
// top-level `moe <name>` command via registerGroup. A regression here
// would break the only way operators invoke these workflows.
func TestStageWorkflowsRegisteredAsTopLevel(t *testing.T) {
	for _, name := range []string{"sdlc", "chat"} {
		if _, ok := commands[name]; !ok {
			t.Fatalf("expected top-level command %q to be registered", name)
		}
	}
}

// TestWorkflowRegisterStagePanicsOnDuplicate pins the duplicate-name
// panic on the new RegisterStage method — the only invariant left on
// workflowDef itself after the split.
func TestWorkflowRegisterStagePanicsOnDuplicate(t *testing.T) {
	w := newWorkflow("test-dup-stages")
	w.RegisterStage("alpha")
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on duplicate stage registration")
		}
	}()
	w.RegisterStage("alpha")
}

func nopRun(args []string, stdout, stderr io.Writer) int { return 0 }
