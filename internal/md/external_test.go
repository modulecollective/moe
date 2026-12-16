package md

import (
	"strings"
	"testing"
)

// LinkAttrs gives an http(s) or network-path destination off the page's
// origin the new-tab pair, and every other destination nothing.
func TestLinkAttrs(t *testing.T) {
	const origin = "http://moe.box:8080"
	cases := []struct {
		href, origin string
		external     bool
	}{
		{"https://github.com/o/r/pull/7", origin, true},
		{"http://example.com/x", origin, true},
		{"//cdn.example.com/x", origin, true},
		{"HTTPS://Example.com", origin, true},
		{"http://moe.box:9090/run/a/b", origin, true},       // another port
		{"https://moe.box:8080/run/a/b", origin, true},      // another scheme
		{"\\\\evil.example/x", origin, true},                // browsers read '\' as '/'
		{" ht\ttps://example.com", origin, true},            // tab and space stripped
		{"https://example.com", "", true},                   // no origin matches nothing
		{"http://moe.box:8080/run/a/b", origin, false},      // same origin
		{"http://MOE.Box:8080/run/a/b", origin, false},      // host case
		{"//moe.box:8080/run/a/b", origin, false},           // network path takes the scheme
		{"http://moe.box/x", "http://moe.box:80", false},    // effective port
		{"https://moe.box:443/x", "https://moe.box", false}, // effective port
		{"/run/a/b", origin, false},
		{"topics/x.md", origin, false},
		{"#user-content-x", origin, false},
		{"?q=1", origin, false},
		{"mailto:a@b.com", origin, false},
		{"javascript:alert(1)", origin, false},
		{"", origin, false},
	}
	for _, tc := range cases {
		got := LinkAttrs(tc.href, tc.origin)
		want := ""
		if tc.external {
			want = ExternalAttrs
		}
		if got != want {
			t.Errorf("LinkAttrs(%q, %q) = %q, want %q", tc.href, tc.origin, got, want)
		}
	}
}

// Every anchor emitter — authored links, bare URLs and resolved
// references, in prose and in code spans — opens through the one helper,
// against Options.Origin, after resolution and the safety check.
func TestRenderExternalLinks(t *testing.T) {
	const origin = "http://moe.box:8080"
	const sha = "abc1234"
	src := strings.Join([]string{
		"[docs](https://docs.example.org/a?b=1&c=2)",
		"[cdn](//cdn.example.com/lib.js)",
		"see https://example.net/page.",
		"`" + sha + "` and " + sha,
		"`alpha/fix-it` alpha/fix-it",
		"[self](http://MOE.box:8080/run/alpha/fix-it)",
		"[topic](topics/t.md) [here](#decision) [q](?x=1) [mail](mailto:a@b.com)",
		"[bad](javascript:alert(1)) [quote](https://e.com/\"onmouseover=x)",
		"## Decision",
	}, "\n\n")
	out := RenderWith(src, Options{
		Origin:     origin,
		HeadingIDs: true,
		Resolve: func(target string) string {
			if target == "topics/t.md" {
				return "/projects/moe/knowledge/t"
			}
			return ""
		},
		Reference: func(ref Reference) string {
			if ref.Kind == ReferenceCommit {
				return "https://github.com/o/r/commit/" + ref.Text
			}
			return "/run/" + ref.Text
		},
	})
	for _, want := range []string{
		`<a href="https://docs.example.org/a?b=1&amp;c=2"` + ExternalAttrs + `>docs</a>`,
		`<a href="//cdn.example.com/lib.js"` + ExternalAttrs + `>cdn</a>`,
		`<a href="https://example.net/page"` + ExternalAttrs + `>https://example.net/page</a>.`,
		`<code><a href="https://github.com/o/r/commit/` + sha + `"` + ExternalAttrs + `>` + sha + `</a></code>`,
		`and <a href="https://github.com/o/r/commit/` + sha + `"` + ExternalAttrs + `>` + sha + `</a>`,
		`<code><a href="/run/alpha/fix-it">alpha/fix-it</a></code> <a href="/run/alpha/fix-it">alpha/fix-it</a>`,
		`<a href="http://MOE.box:8080/run/alpha/fix-it">self</a>`,
		`<a href="/projects/moe/knowledge/t">topic</a>`,
		`<a href="#user-content-decision">here</a>`,
		`<a href="?x=1">q</a>`,
		`<a href="mailto:a@b.com">mail</a>`,
		`<a href="https://e.com/&#34;onmouseover=x"` + ExternalAttrs + `>quote</a>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\n%s", want, out)
		}
	}
	if strings.Contains(out, "javascript") {
		t.Errorf("unsafe scheme became a link:\n%s", out)
	}
	// Six external anchors, one pair each.
	if n := strings.Count(out, ExternalAttrs); n != 6 {
		t.Errorf("%d external anchors, want 6:\n%s", n, out)
	}
	if n := strings.Count(out, `target=`); n != 6 {
		t.Errorf("%d target attributes, want 6:\n%s", n, out)
	}
}

// Without an origin, as in the CLI's renders, every http(s) link is
// external and local links stay as they were.
func TestRenderExternalLinksWithoutOrigin(t *testing.T) {
	out := RenderWith("[a](http://localhost:8080/x) [b](/x)", Options{})
	if !strings.Contains(out, `<a href="http://localhost:8080/x"`+ExternalAttrs+`>a</a>`) || !strings.Contains(out, `<a href="/x">b</a>`) {
		t.Errorf("got\n%s", out)
	}
}
