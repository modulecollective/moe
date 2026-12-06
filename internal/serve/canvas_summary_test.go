package serve

import (
	"strings"
	"testing"
)

// A card's lede is the canvas's opening prose: past the title, the gate,
// code, tables and placeholders, one paragraph or list item, plain text.
func TestCanvasLede(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"paragraph after gate", "# T\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n\n## Problem\n\nThe cache\nexpires **hourly**.\n\nMore.\n", "The cache expires hourly."},
		{"placeholder skipped", "# T\n\n## What\n\n(agent fills: a thing)\n\n## Why\n\n`moe` reads it.\n", "moe reads it."},
		{"one list item", "# T\n\n- first point\n- second point\n", "first point"},
		{"table skipped", "| a | b |\n|---|---|\n\nAfter the table.\n", "After the table."},
		{"nothing", "# Only a title\n", ""},
	} {
		if got := canvasLede(tc.body); got != tc.want {
			t.Errorf("%s: lede = %q, want %q", tc.name, got, tc.want)
		}
	}
	long := canvasLede(strings.Repeat("word ", 200))
	if !strings.HasSuffix(long, "…") || len([]rune(long)) > maxLede+1 {
		t.Errorf("long lede = %d runes, %q…", len([]rune(long)), long[:20])
	}
}
