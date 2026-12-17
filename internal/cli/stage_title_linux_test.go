package cli

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent/agenttest"
)

func TestStageExitTitle(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("MOE_FORCE_AGENT", "claude")
	t.Setenv("MOE_SERVE_AGENT", "")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	stubEditor(t)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
set -eu
for arg do
  if [ "$arg" = --append-system-prompt ]; then break; fi
  shift
done
prompt=$2
canvas=$(printf '%s\n' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; print $1; exit}')
if [ -n "$canvas" ]; then
  sed -i 's/"blocked"/"ready"/' "$canvas"
  printf 'Design from terminal test.\n' >> "$canvas"
  code=$MOE_TEST_DESIGN_EXIT
else
`+fakeBuildCanvasesSnippet("Build from terminal test.")+`
  code=3
fi
printf '\033]0;\007'
exit "$code"
`)

	var output bytes.Buffer
	if code := Run([]string{"sdlc", "new", "--seed", "--park", "tele/fix-it"}, &output, &output); code != 0 {
		t.Fatalf("new exited %d: %s", code, &output)
	}

	const (
		design   = "\x1b]2;tele/fix-it sdlc:design\x07"
		build    = "\x1b]2;tele/fix-it sdlc:build\x07"
		clear    = "\x1b]0;\x07"
		complete = "\x1b]2;✓ tele/fix-it\x07"
	)
	titleWrites := regexp.MustCompile("\x1b\\][02];[^\x07]*\x07")
	for _, tc := range []struct {
		name, agentExit, answer string
		code, designFooters     int
		titles                  []string
	}{
		{"agent failure", "3", "", 1, 0, []string{design, clear, design}},
		{"successful retry", "0", "n\n", 0, 1, []string{design, clear, complete}},
		{"later stage failure", "0", "y\n", 1, 1, []string{design, clear, complete, build, clear, build}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MOE_TEST_DESIGN_EXIT", tc.agentExit)
			master, terminal := cooldownPTY(t)
			oldIn, oldOut := os.Stdin, os.Stdout
			os.Stdin, os.Stdout = terminal, terminal
			t.Cleanup(func() { os.Stdin, os.Stdout = oldIn, oldOut })
			if _, err := io.WriteString(master, tc.answer); err != nil {
				t.Fatal(err)
			}
			var screen bytes.Buffer
			drained := make(chan struct{})
			go func() {
				_, _ = io.Copy(&screen, master)
				close(drained)
			}()

			code := Run([]string{"sdlc", "design", "tele/fix-it"}, terminal, terminal)
			terminal.Close()
			<-drained
			got := screen.String()
			if code != tc.code || !slices.Equal(titleWrites.FindAllString(got, -1), tc.titles) {
				t.Fatalf("exit %d, want %d with titles %q; terminal got %q", code, tc.code, tc.titles, got)
			}
			if strings.Count(got, "design complete") != tc.designFooters || strings.Contains(got, "build complete") {
				t.Fatalf("unexpected completion footers: %q", got)
			}
			if tc.code != 0 && !strings.Contains(got, "claude exited: exit status 3") {
				t.Fatalf("missing agent exit diagnostic: %q", got)
			}
		})
	}
}
