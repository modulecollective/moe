package md

import (
	"regexp"
	"strings"
	"testing"
)

// Options.Anchored tags every block with its 1-based inclusive source
// line range, for each block kind and after constructs that consume lines
// unevenly (fences, lists, tables); with the anchors removed it is the
// plain render byte for byte.
func TestRenderAnchored(t *testing.T) {
	src := strings.Join([]string{
		"# Title",         // 1
		"",                // 2
		"A paragraph",     // 3
		"over two lines.", // 4
		"",                // 5
		"```go",           // 6
		"x := 1",          // 7
		"",                // 8
		"y := 2",          // 9
		"```",             // 10
		"",                // 11
		"- one",           // 12
		"- two",           // 13
		"  continued",     // 14
		"",                // 15
		"| A | B |",       // 16
		"| --- | --- |",   // 17
		"| 1 | 2 |",       // 18
		"| 3 | 4 |",       // 19
		"",                // 20
		"## After",        // 21
		"",                // 22
		"1. first",        // 23
		"2. second",       // 24
		"",                // 25
		"Tail paragraph.", // 26
	}, "\n") + "\n"
	out := RenderWith(src, Options{Anchored: true})
	for _, want := range []string{
		`<h1 data-lines="1-1">Title</h1>`,
		`<p data-lines="3-4">A paragraph`,
		`<pre data-lines="6-10">`,
		`<li data-lines="12-12">one</li>`,
		`<li data-lines="13-14">two`,
		`<tr data-lines="16-17"><th`,
		`<tr data-lines="18-18"><td`,
		`<tr data-lines="19-19"><td`,
		`<h2 data-lines="21-21">After</h2>`,
		`<li data-lines="23-23">first</li>`,
		`<li data-lines="24-24">second</li>`,
		`<p data-lines="26-26">Tail paragraph.</p>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("anchored output missing %q\n%s", want, out)
		}
	}
	strip := regexp.MustCompile(` data-lines="[0-9]+-[0-9]+"`)
	if plain := RenderWith(src, Options{}); strip.ReplaceAllString(out, "") != plain {
		t.Errorf("anchored output differs from Render beyond its anchors\nanchored: %s\nplain:    %s", out, plain)
	}
	if strings.Contains(RenderWith(src, Options{}), "data-lines") {
		t.Error("Render carries anchors")
	}
}
