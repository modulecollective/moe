package md

import (
	"strings"
	"testing"
)

// A `mermaid` fence marks its <pre> and keeps its anchor on the same
// element; its body is escaped exactly as any fence's, so markup in a
// diagram's source stays inert text.
func TestMermaidFenceMarked(t *testing.T) {
	src := "intro\n\n```mermaid\nflowchart LR\n  A[\"</pre><script>alert(1)</script>\"] --> B\n```\n"
	got := RenderWith(src, Options{Anchored: true})
	want := `<pre data-lines="3-6" data-diagram="mermaid"><code>flowchart LR` + "\n" +
		`  A[&#34;&lt;/pre&gt;&lt;script&gt;alert(1)&lt;/script&gt;&#34;] --&gt; B</code></pre>`
	if !strings.Contains(got, want) {
		t.Fatalf("mermaid fence:\n got %q\nwant substring %q", got, want)
	}
	if strings.Contains(got, "<script>") || strings.Contains(got, "</pre><script") {
		t.Fatalf("diagram source escaped its fence: %q", got)
	}
	plain := RenderWith(src, Options{})
	if !strings.Contains(plain, `<pre data-diagram="mermaid"><code>`) {
		t.Fatalf("unanchored mermaid fence lost its marker: %q", plain)
	}
}

// Every fence that is not tagged exactly `mermaid` renders as it did
// before the tag was read: no marker, the tag dropped.
func TestOtherFencesUnmarked(t *testing.T) {
	for _, open := range []string{"```", "```go", "```Mermaid", "```mermaidx", "``` text", "```mermaid-js"} {
		src := open + "\nflowchart LR\n```\n"
		got := RenderWith(src, Options{Anchored: true})
		want := "<pre data-lines=\"1-3\"><code>flowchart LR</code></pre>\n"
		if got != want {
			t.Errorf("fence %q:\n got %q\nwant %q", open, got, want)
		}
	}
	// Trailing attributes after the tag still mark it.
	if got := RenderWith("```mermaid title\nx\n```", Options{}); !strings.Contains(got, `data-diagram="mermaid"`) {
		t.Errorf("tag with trailing words lost its marker: %q", got)
	}
}

func TestImageType(t *testing.T) {
	ok := map[string]string{
		"a.png": "image/png", "Shot-1.PNG": "image/png", "x.jpg": "image/jpeg",
		"x.jpeg": "image/jpeg", "x.gif": "image/gif", "x.webp": "image/webp",
		"flow_v2.svg": "image/svg+xml",
	}
	for name, want := range ok {
		if got := ImageType(name); got != want {
			t.Errorf("ImageType(%q) = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{
		"", "png", ".png", "..png", "a.md", "content.md", "a.png.md", "a.bmp", "a.avif",
		"dir/a.png", "../a.png", "a\\b.png", "https://x.test/a.png", "//x.test/a.png",
		"data:image/png;base64,AAAA", "a b.png", "a%2fb.png", "/a.png", "a.png?x=1", "a.png#f",
	} {
		if got := ImageType(name); got != "" {
			t.Errorf("ImageType(%q) = %q, want refusal", name, got)
		}
	}
}

// An image renders as <img> only through the hook and only for a bare
// name ImageType accepts; otherwise the output is byte-for-byte what the
// renderer produced before images existed (a literal '!' before a link).
func TestImageHook(t *testing.T) {
	hook := func(name string) string { return "/img/" + name }

	got := RenderWith("See ![the flow](flow.png) here.", Options{Image: hook})
	want := `<p>See <img src="/img/flow.png" alt="the flow" loading="lazy"> here.</p>` + "\n"
	if got != want {
		t.Fatalf("image:\n got %q\nwant %q", got, want)
	}

	// alt text is escaped, never parsed.
	got = RenderWith(`![<b onmouseover="x">**b**](a.svg)`, Options{Image: hook})
	if !strings.Contains(got, `alt="&lt;b onmouseover=&#34;x&#34;&gt;**b**"`) || strings.Contains(got, "<b ") {
		t.Fatalf("alt not escaped: %q", got)
	}

	for _, src := range []string{
		"![x](https://evil.test/a.png)",
		"![x](//evil.test/a.png)",
		"![x](../a.png)",
		"![x](sub/a.png)",
		"![x](/abs.png)",
		"![x](a.md)",
		"![x](javascript:alert(1).png)",
		"![x](data:image/png;base64,AA.png)",
		"![x](notes.txt)",
	} {
		before := RenderWith(src, Options{})
		if got := RenderWith(src, Options{Image: hook}); got != before {
			t.Errorf("%s with hook:\n got %q\nwant today's %q", src, got, before)
		}
		if strings.Contains(before, "<img") {
			t.Errorf("%s rendered an image without a hook: %q", src, before)
		}
	}

	// No hook: an allowed name is today's literal text too.
	if got := RenderWith("![x](flow.png)", Options{}); got != "<p>!<a href=\"flow.png\">x</a></p>\n" {
		t.Fatalf("no hook: %q", got)
	}
	// A hook that declines leaves the literal text.
	decline := func(string) string { return "" }
	if got, before := RenderWith("![x](flow.png)", Options{Image: decline}), RenderWith("![x](flow.png)", Options{}); got != before {
		t.Fatalf("declining hook: %q, want %q", got, before)
	}
	// A hook that answers with an unsafe URL is refused.
	unsafe := func(string) string { return "javascript:alert(1)" }
	if got := RenderWith("![x](flow.png)", Options{Image: unsafe}); strings.Contains(got, "<img") {
		t.Fatalf("unsafe hook URL emitted: %q", got)
	}
	// An image inside inline code stays code.
	if got := RenderWith("`![x](flow.png)`", Options{Image: hook}); strings.Contains(got, "<img") {
		t.Fatalf("image inside code span rendered: %q", got)
	}
	// Anchored canvas output: the paragraph keeps its anchor.
	if got := RenderWith("![x](flow.png)", Options{Image: hook, Anchored: true}); got != `<p data-lines="1-1"><img src="/img/flow.png" alt="x" loading="lazy"></p>`+"\n" {
		t.Fatalf("anchored image: %q", got)
	}
}
