//go:build linux

package cliout

import (
	"bytes"
	"io"
	"os"
	"testing"
)

func TestRexStatusOutputGate(t *testing.T) {
	f, err := os.Open("/dev/ptmx")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	base := map[string]string{"REX_BLOCK": "b", "REX_SESSION": "s", "TERM": "xterm-256color", "TMUX": "", "STY": "", "MOE_SERVE_AGENT": "", "MOE_LAUNCH_HOST": "", "NO_COLOR": "1"}
	for k, v := range base {
		t.Setenv(k, v)
	}
	if !RexStatusEnabled(unwrapWriter{w: f}) {
		t.Fatal("Rex terminal disabled")
	}
	if RexStatusEnabled(&bytes.Buffer{}) || RexStatusEnabled(io.Discard) {
		t.Fatal("redirect enabled")
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	if RexStatusEnabled(null) {
		t.Fatal("null enabled")
	}
	for _, tc := range []struct{ key, value string }{{"REX_BLOCK", ""}, {"REX_SESSION", ""}, {"TMUX", "nested"}, {"STY", "nested"}, {"TERM", "screen-256color"}, {"TERM", "tmux-256color"}, {"MOE_SERVE_AGENT", "1"}} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if RexStatusEnabled(f) {
				t.Fatal("unexpectedly enabled")
			}
		})
	}
	// A serve child reports only when serve hosted it in a Rex pane.
	for _, tc := range []struct {
		host string
		want bool
	}{{"", false}, {"local-pty", false}, {"rex", true}} {
		t.Run("serve child host="+tc.host, func(t *testing.T) {
			t.Setenv("MOE_SERVE_AGENT", "1")
			t.Setenv("MOE_LAUNCH_HOST", tc.host)
			if got := RexStatusEnabled(f); got != tc.want {
				t.Fatalf("enabled = %v, want %v", got, tc.want)
			}
		})
	}
	// MOE_LAUNCH_HOST alone changes nothing for a hand-started run.
	t.Run("hand-started host=local-pty", func(t *testing.T) {
		t.Setenv("MOE_LAUNCH_HOST", "local-pty")
		if !RexStatusEnabled(f) {
			t.Fatal("hand-started run disabled by a stray launch host")
		}
	})
}
