package serve

import (
	"regexp"
	"strings"
	"testing"
)

// cssScopes reads an embedded stylesheet as rules grouped by where they
// sit: "" for the top level, else the @media condition ("(min-width:
// 64rem)"). Two blocks with one condition share a key. An assertion then
// names the block a rule must live in, not just the selector.
func cssScopes(t *testing.T, name string) map[string][]cssRule {
	t.Helper()
	b, err := assets.ReadFile("static/" + name)
	if err != nil {
		t.Fatal(err)
	}
	src := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(b), "")
	parse := func(text string) []cssRule {
		var out []cssRule
		for _, m := range cssRuleRE.FindAllStringSubmatch(text, -1) {
			var sels []string
			for s := range strings.SplitSeq(m[1], ",") {
				sels = append(sels, strings.Join(strings.Fields(s), " "))
			}
			out = append(out, cssRule{Selectors: sels, Body: m[2]})
		}
		return out
	}
	scopes := map[string][]cssRule{}
	var top strings.Builder
	for {
		i := strings.Index(src, "@media")
		if i < 0 {
			top.WriteString(src)
			break
		}
		top.WriteString(src[:i])
		open := strings.Index(src[i:], "{") + i
		cond := strings.TrimSpace(strings.TrimPrefix(src[i:open], "@media"))
		depth, end := 0, -1
		for j := open; j < len(src); j++ {
			switch src[j] {
			case '{':
				depth++
			case '}':
				depth--
			}
			if depth == 0 {
				end = j
				break
			}
		}
		if end < 0 {
			t.Fatalf("unclosed @media %s in %s", cond, name)
		}
		scopes[cond] = append(scopes[cond], parse(src[open+1:end])...)
		src = src[end+1:]
	}
	scopes[""] = parse(top.String())
	return scopes
}

const (
	wideMedia   = "(min-width: 64rem)"
	narrowMedia = "(max-width: 63.99rem)"
)

// cssRuleRE matches one innermost rule: its selector list and body. An
// @media header never matches, because its body holds braces; the rules
// inside it do.
var cssRuleRE = regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`)

type cssRule struct {
	Selectors []string
	Body      string
}

// cssRules reads an embedded stylesheet as rules, so assertions name a
// selector exactly rather than a substring of some other rule.
func cssRules(t *testing.T, name string) []cssRule {
	t.Helper()
	b, err := assets.ReadFile("static/" + name)
	if err != nil {
		t.Fatal(err)
	}
	src := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(b), "")
	var out []cssRule
	for _, m := range cssRuleRE.FindAllStringSubmatch(src, -1) {
		var sels []string
		for _, s := range strings.Split(m[1], ",") {
			sels = append(sels, strings.Join(strings.Fields(s), " "))
		}
		out = append(out, cssRule{Selectors: sels, Body: m[2]})
	}
	if len(out) == 0 {
		t.Fatalf("no rules read from %s", name)
	}
	return out
}

// cssDecls reads a rule body as property → value, whitespace collapsed.
func cssDecls(body string) map[string]string {
	out := map[string]string{}
	for d := range strings.SplitSeq(body, ";") {
		if k, v, ok := strings.Cut(d, ":"); ok {
			out[strings.TrimSpace(k)] = strings.Join(strings.Fields(v), " ")
		}
	}
	return out
}

func hasSelector(rules []cssRule, sel string) (cssRule, bool) {
	for _, r := range rules {
		for _, s := range r.Selectors {
			if s == sel {
				return r, true
			}
		}
	}
	return cssRule{}, false
}
