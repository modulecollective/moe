package serve

import (
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/input"
)

// A card's lede is the canvas's opening prose: past the title, the gate,
// code, tables, image-only lines and placeholders, one paragraph or list item, plain text.
func TestCanvasLede(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"paragraph after gate", "# T\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n\n## Problem\n\nThe cache\nexpires **hourly**.\n\nMore.\n", "The cache expires hourly."},
		{"placeholder skipped", "# T\n\n## What\n\n(agent fills: a thing)\n\n## Why\n\n`moe` reads it.\n", "moe reads it."},
		{"one list item", "# T\n\n- first point\n- second point\n", "first point"},
		{"table skipped", "| a | b |\n|---|---|\n\nAfter the table.\n", "After the table."},
		{"nothing", "# Only a title\n", ""},
		{"image line skipped", "# T\n\n![the flow](flow.png)\n\nThe flow runs left to right.\n", "The flow runs left to right."},
		{"image inside prose kept", "# T\n\nSee ![x](a.png) here.\n", "See ![x](a.png) here."},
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

// A card counts the comments the canvas page's rail counts: withdrawn
// ones too, so the two pages agree; held and unread exclude them.
func TestStageCommentsMatchTheRail(t *testing.T) {
	f := input.File{Notes: []input.Entry{
		{ID: 1, Anchor: &input.Anchor{Stage: "design"}, Held: true},
		{ID: 2, Anchor: &input.Anchor{Stage: "design"}, Text: "sent"},
		{ID: 3, Anchor: &input.Anchor{Stage: "design"}, Withdrawn: true, Held: true},
		{ID: 4, Anchor: &input.Anchor{Stage: "build"}},
		{ID: 5},
	}}
	got := stageComments(f)
	if want := (commentCounts{Total: 3, Held: 1, Waiting: 1}); got["design"] != want {
		t.Errorf("design = %+v, want %+v", got["design"], want)
	}
	if got["build"].Total != 1 || len(got) != 2 {
		t.Errorf("counts = %+v", got)
	}
}
