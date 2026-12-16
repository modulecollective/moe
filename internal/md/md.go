// Package md is a tiny, stdlib-only Markdown→HTML renderer. It is
// deliberately *not* a CommonMark implementation: it targets the subset
// the bureaucracy corpus actually uses (ATX headings, paragraphs,
// one-level lists, fenced code, horizontal rules, pipe tables; inline code, bold,
// italic, links, bare-URL autolinks, and `[[wikilinks]]`). Markup it
// doesn't understand — nested lists past one level, an image the caller
// gives no hook for — renders as its literal escaped text rather than
// as broken HTML.
//
// Two constructs are only marked for the page: a fence tagged `mermaid`
// carries data-diagram="mermaid" on its <pre> with its source escaped
// like any other fence, and the board's diagram script draws it. An
// image link `![alt](name.png)` becomes an <img> only through
// Options.Image and only for a bare file name ImageType accepts.
//
// Every text node is HTML-escaped and the result is returned as
// template.HTML. The content is the operator's own markdown, but
// escaping is non-negotiable: a stray `<script>` in a doc must never
// execute.
//
// links.go carries the package's other half: the link-topology and
// stub-detection helpers the bureaucracy's structural scans share.
package md

import (
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// headingRe matches an ATX heading: 1–6 leading '#' then at least one
// space then the heading text.
var headingRe = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)

// listItemRe matches a single list item line: optional indentation, a
// bullet (`-`/`*`) or ordered (`1.`) marker, a space, then the content.
var listItemRe = regexp.MustCompile(`^\s*([-*]|\d{1,9}\.)\s+(.*)$`)

var tableDelimiterRe = regexp.MustCompile(`^:?-+:?$`)

// wikilinkSlugRe is the conservative wikilink target: a bare slug of
// word chars, dots, slashes, and hyphens — no spaces, quotes, or
// operators. This keeps bash test syntax (`[[ -n "$v" ]]`) and regex
// character classes (`[[:space:]]`) from being mistaken for wikilinks.
var wikilinkSlugRe = regexp.MustCompile(`^[\w./-]+$`)

// referenceKind identifies a canvas reference that the caller may resolve.
type referenceKind uint8

const (
	ReferenceCommit referenceKind = iota + 1
	ReferenceRun
)

// Reference is a recognized commit SHA or run id. Text is the exact source
// text: run ids are either qualified project/slug ids or bare slugs from a
// whole inline-code span.
type Reference struct {
	Kind referenceKind
	Text string
}

// Options are the caller's hooks. The zero value renders with none: no
// link rewriting, no reference links, image syntax as literal text, no
// line anchors.
type Options struct {
	// Resolve, when non-nil, rewrites a relative link target (e.g.
	// "topics/claude-code.md") to the route that serves it; it receives
	// the raw target and returns the replacement href (return "" to
	// leave the target unchanged). Absolute links (scheme://…, mailto:,
	// root-relative "/…", and "#anchors") bypass it untouched.
	Resolve func(target string) string
	// Reference links recognized commit SHAs and run ids. Returning an
	// empty or unsafe href leaves the escaped source text inert.
	Reference func(Reference) string
	// Image maps the bare file name of an image link to the URL that
	// serves it; it is called only for a name ImageType accepts.
	// Returning "" (or a nil hook) leaves the image syntax as the text
	// it renders today.
	Image func(name string) string
	// Anchored gives each top-level block — heading, paragraph, list
	// item, table row, code block — its 1-based inclusive source line
	// range as data-lines="start-end", so a reader can address a
	// rendered block back to the lines that made it. Without it the
	// output is otherwise identical.
	Anchored bool
	// HeadingIDs gives each heading GitHub's automatic anchor, an id of
	// headingIDPrefix plus its slug (see slugger), and writes every
	// in-page link `[text](#fragment)` as `#` + headingIDPrefix + the
	// fragment lowercased, so the link reaches the heading. Set it only
	// where one Markdown file is the page: two renders on one page would
	// repeat ids. Without it the output is otherwise identical.
	HeadingIDs bool
	// Origin is the page's own origin, scheme://host[:port], as the
	// request reached it. An http(s) or network-path ("//host/…") link
	// whose destination is not this origin opens in a new tab (see
	// LinkAttrs). Empty, every http(s) and network-path link counts as
	// external.
	Origin string
}

// headingIDPrefix starts every heading id HeadingIDs writes, as GitHub's
// do, so a heading can never take an id the page around it uses.
const headingIDPrefix = "user-content-"

// slugger turns heading text into GitHub's heading anchors, one document
// at a time: the text lowercased, every character that is not a letter,
// digit, mark, underscore, hyphen or space deleted, then each space a
// hyphen. Hyphens are neither collapsed nor trimmed, so "A & B" is
// "a--b". A slug already given out in the document gets "-1", "-2" and
// so on, skipping any suffix form that is itself taken. The zero value
// is ready to use.
type slugger struct {
	seen map[string]int
}

// Slug returns text's anchor, or "" when nothing of it survives; an
// empty slug is not recorded.
func (s *slugger) Slug(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r):
			b.WriteRune(r)
		}
	}
	base := b.String()
	if base == "" {
		return ""
	}
	if s.seen == nil {
		s.seen = make(map[string]int)
	}
	slug := base
	for {
		if _, taken := s.seen[slug]; !taken {
			break
		}
		s.seen[base]++
		slug = fmt.Sprintf("%s-%d", base, s.seen[base])
	}
	s.seen[slug] = 0
	return slug
}

// tagRe matches one tag of the renderer's own output, whose text and
// attribute values are always escaped, so a '>' never sits inside one.
var tagRe = regexp.MustCompile(`<[^>]*>`)

// plainText is rendered inline HTML as the text a reader sees: tags
// dropped, entities decoded.
func plainText(rendered string) string {
	return html.UnescapeString(tagRe.ReplaceAllString(rendered, ""))
}

// RenderWithReferences converts src to safe HTML with a link resolver
// and a reference hook (see Options.Resolve, Options.Reference).
func RenderWithReferences(src string, resolve func(target string) string, resolveReference func(Reference) string) string {
	return RenderWith(src, Options{Resolve: resolve, Reference: resolveReference})
}

// diagramMermaid is the fence tag the board draws as a diagram, and the
// value of the data-diagram attribute its <pre> carries.
const diagramMermaid = "mermaid"

// imageTypes are the picture formats an image link may name, by
// lowercased extension, with the content type each is served as.
var imageTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml",
}

// imageNameRe is a bare file name: one path component of plain
// characters, not starting with a dot, so no scheme, separator,
// traversal or hidden file gets through.
var imageNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ImageType is the content type of name when an image link may name it —
// a bare file name ending in .png, .jpg, .jpeg, .gif, .webp or .svg —
// and "" otherwise. It is the one rule the renderer and the board's
// image handler share.
func ImageType(name string) string {
	if !imageNameRe.MatchString(name) {
		return ""
	}
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 {
		return ""
	}
	return imageTypes[strings.ToLower(name[dot:])]
}

// RenderWith converts src to safe HTML through the given hooks.
func RenderWith(src string, o Options) string {
	h := hooks{resolve: o.Resolve, reference: o.Reference, image: o.Image, fragments: o.HeadingIDs, origin: o.Origin}
	var slugs slugger
	lines := strings.Split(src, "\n")
	var b strings.Builder
	// at renders the line-range attribute for source lines [from, to),
	// zero-based, or nothing when the caller did not ask for anchors.
	at := func(from, to int) string {
		if !o.Anchored {
			return ""
		}
		return fmt.Sprintf(` data-lines="%d-%d"`, from+1, to)
	}
	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if trimmed == "" {
			i++
			continue
		}

		// Fenced code block — collect verbatim until the closing fence
		// (or EOF). Content is escaped but never inline-parsed, so an
		// ASCII diagram inside a fence survives intact. A `mermaid` tag
		// only marks the <pre>; every other tag is dropped.
		if strings.HasPrefix(trimmed, "```") {
			start := i
			diagram := ""
			if tag, _, _ := strings.Cut(strings.TrimSpace(trimmed[3:]), " "); tag == diagramMermaid {
				diagram = ` data-diagram="` + diagramMermaid + `"`
			}
			i++
			var code []string
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				code = append(code, lines[i])
				i++
			}
			if i < len(lines) {
				i++ // consume closing fence
			}
			fmt.Fprintf(&b, "<pre%s%s><code>", at(start, i), diagram)
			b.WriteString(html.EscapeString(strings.Join(code, "\n")))
			b.WriteString("</code></pre>\n")
			continue
		}

		// ATX heading.
		if m := headingRe.FindStringSubmatch(line); m != nil {
			level := len(m[1])
			text := renderInline(stripATXClosing(strings.TrimSpace(m[2])), h)
			id := ""
			if o.HeadingIDs {
				if slug := slugs.Slug(plainText(text)); slug != "" {
					id = ` id="` + html.EscapeString(headingIDPrefix+slug) + `"`
				}
			}
			fmt.Fprintf(&b, "<h%d%s%s>%s</h%d>\n", level, at(i, i+1), id, text, level)
			i++
			continue
		}

		// Horizontal rule.
		if isHR(trimmed) {
			b.WriteString("<hr>\n")
			i++
			continue
		}

		// List block — a run of consecutive item lines. The first
		// item's marker decides ordered vs unordered; nesting collapses
		// to one level (the documented degrade).
		if m := listItemRe.FindStringSubmatch(line); m != nil {
			tag := "ul"
			if isOrderedMarker(m[1]) {
				tag = "ol"
			}
			// An ordered list that begins past 1 (e.g. a blank-line-
			// preceded "3. …" line) gets an explicit start so the first
			// number survives; later items' markers are discarded either
			// way, one-level lists being the documented degrade.
			if start := strings.TrimSuffix(m[1], "."); tag == "ol" && start != "1" {
				fmt.Fprintf(&b, "<ol start=%q>\n", start)
			} else {
				fmt.Fprintf(&b, "<%s>\n", tag)
			}
			for i < len(lines) {
				im := listItemRe.FindStringSubmatch(lines[i])
				if im == nil {
					break
				}
				var content strings.Builder
				content.WriteString(im[2])
				itemStart := i
				i++
				// Lazy continuation: an indented, non-blank line that
				// can't itself interrupt a paragraph belongs to this item
				// (wrapped prose, common in the corpus). A nested "- sub"
				// or "1. sub" line can interrupt, so it falls through to
				// the outer loop as a sibling — the documented one-level
				// collapse. A wrapped line starting "2024. " can't
				// interrupt (non-1 ordered marker), so it folds in and
				// keeps its number rather than being torn off.
				for i < len(lines) {
					cl := lines[i]
					if strings.TrimSpace(cl) == "" || canInterruptParagraph(cl) {
						break
					}
					if !strings.HasPrefix(cl, " ") && !strings.HasPrefix(cl, "\t") {
						break
					}
					content.WriteString("\n")
					content.WriteString(strings.TrimSpace(cl))
					i++
				}
				fmt.Fprintf(&b, "<li%s>", at(itemStart, i))
				b.WriteString(renderInline(content.String(), h))
				b.WriteString("</li>\n")
			}
			fmt.Fprintf(&b, "</%s>\n", tag)
			continue
		}

		if header, align := tableHeader(lines, i); header != nil {
			// The header row's lines take in the delimiter row, which renders
			// as nothing of its own.
			fmt.Fprintf(&b, "<div class=\"table-scroll\"><table>\n<thead><tr%s>", at(i, i+2))
			for col, cell := range header {
				fmt.Fprintf(&b, `<th scope="col" class="align-%s">%s</th>`, align[col], renderInline(cell, h))
			}
			b.WriteString("</tr></thead>\n<tbody>\n")
			i += 2 // header and delimiter
			for i < len(lines) {
				if isBlockStart(lines[i]) || listItemRe.MatchString(lines[i]) {
					break
				}
				cells, ok := tableRow(lines[i])
				if !ok {
					break
				}
				fmt.Fprintf(&b, "<tr%s>", at(i, i+1))
				for col := range header {
					cell := ""
					if col < len(cells) {
						cell = cells[col]
					}
					fmt.Fprintf(&b, `<td class="align-%s">%s</td>`, align[col], renderInline(cell, h))
				}
				b.WriteString("</tr>\n")
				i++
			}
			b.WriteString("</tbody>\n</table></div>\n")
			continue
		}

		// Paragraph — gather lines until a blank line or the next block
		// start. Joined with newlines; HTML collapses them to spaces, so
		// unfenced multi-line ASCII reflows (a known, authoring-fixable
		// casualty).
		var para []string
		paraStart := i
		for i < len(lines) {
			if strings.TrimSpace(lines[i]) == "" || isBlockStart(lines[i]) {
				break
			}
			if header, _ := tableHeader(lines, i); header != nil {
				break
			}
			para = append(para, lines[i])
			i++
		}
		fmt.Fprintf(&b, "<p%s>", at(paraStart, i))
		b.WriteString(renderInline(strings.Join(para, "\n"), h))
		b.WriteString("</p>\n")
	}
	return b.String()
}

// tableHeader is a non-consuming lookahead shared with paragraph gathering.
// Existing blocks take precedence, including ordered markers past 1, which
// must retain their existing paragraph-interruption behaviour.
func tableHeader(lines []string, i int) (header, align []string) {
	if i+1 >= len(lines) || isBlockStart(lines[i]) || listItemRe.MatchString(lines[i]) {
		return nil, nil
	}
	header, ok := tableRow(lines[i])
	if !ok || len(header) == 0 {
		return nil, nil
	}
	delimiters, ok := tableRow(lines[i+1])
	if !ok || len(header) != len(delimiters) {
		return nil, nil
	}
	for _, cell := range delimiters {
		if !tableDelimiterRe.MatchString(cell) {
			return nil, nil
		}
		a := "left"
		if strings.HasSuffix(cell, ":") {
			a = "right"
			if strings.HasPrefix(cell, ":") {
				a = "center"
			}
		}
		align = append(align, a)
	}
	return header, align
}

// tableRow splits only on unescaped pipes. An odd backslash run escapes a
// pipe even inside code; remove just that escaping backslash. Outer pipes
// are structural, while interior empty cells are retained.
func tableRow(line string) ([]string, bool) {
	line = strings.TrimSpace(line)
	var cells []string
	var cell []byte
	backslashes, lastPipe := 0, -1
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '|' {
			if backslashes%2 == 1 {
				cell = cell[:len(cell)-1]
				cell = append(cell, c)
			} else {
				cells = append(cells, strings.TrimSpace(string(cell)))
				cell = nil
				lastPipe = i
			}
		} else {
			cell = append(cell, c)
		}
		if c == '\\' {
			backslashes++
		} else {
			backslashes = 0
		}
	}
	if lastPipe < 0 {
		return nil, false
	}
	cells = append(cells, strings.TrimSpace(string(cell)))
	if line[0] == '|' {
		cells = cells[1:]
	}
	if lastPipe == len(line)-1 {
		cells = cells[:len(cells)-1]
	}
	return cells, true
}

// isBlockStart reports whether line opens a block-level construct, used
// to terminate paragraph gathering.
func isBlockStart(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "```") {
		return true
	}
	if headingRe.MatchString(line) {
		return true
	}
	if isHR(trimmed) {
		return true
	}
	if canInterruptParagraph(line) {
		return true
	}
	return false
}

// canInterruptParagraph reports whether line starts a list item that may
// interrupt a paragraph: it must have non-empty content, and an ordered
// marker's number must be exactly 1. This is CommonMark's rule, and it
// exists precisely so hard-wrapped prose ending "…released in\n2024. It
// shipped." isn't torn into a paragraph plus a bogus one-item <ol> with
// the number dropped. Bullets always qualify — in this corpus a wrapped
// line starting "- " is essentially always an intended list.
func canInterruptParagraph(line string) bool {
	m := listItemRe.FindStringSubmatch(line)
	if m == nil {
		return false
	}
	if strings.TrimSpace(m[2]) == "" {
		return false
	}
	if isOrderedMarker(m[1]) {
		return m[1] == "1."
	}
	return true
}

// stripATXClosing removes an ATX heading's optional closing '#' sequence.
// CommonMark treats a trailing run of '#' as a closer only when it's
// preceded by a space or tab, or is the whole text — so "# What is F#"
// keeps its trailing '#' while "# Title ##" strips and "# #" empties.
// The argument is expected already space-trimmed on both ends.
func stripATXClosing(text string) string {
	end := len(text)
	for end > 0 && text[end-1] == '#' {
		end--
	}
	if end == len(text) {
		return text // no trailing '#' run
	}
	if end == 0 || text[end-1] == ' ' || text[end-1] == '\t' {
		return strings.TrimRight(text[:end], " \t")
	}
	return text // '#' run is glued to a word (e.g. "F#"): keep it
}

// isHR reports whether a trimmed line is a horizontal rule: three or
// more of a single '-', '*', or '_' and nothing else.
func isHR(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	c := trimmed[0]
	if c != '-' && c != '*' && c != '_' {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != c {
			return false
		}
	}
	return true
}

func isOrderedMarker(marker string) bool {
	return marker != "-" && marker != "*"
}

// renderInline renders inline markup within a single text run and
// returns escaped HTML. It scans left to right, handling the highest-
// priority construct at each position and escaping anything else.
func renderInline(s string, h hooks) string {
	return renderInlineOpts(s, h, false, false)
}

// hooks are Options' inline hooks, carried through the inline scanner.
type hooks struct {
	resolve   func(string) string
	reference func(Reference) string
	image     func(string) string
	// fragments writes an in-page link to the heading id HeadingIDs gives.
	fragments bool
	// origin is Options.Origin, which decides an anchor's LinkAttrs.
	origin string
}

// renderInlineOpts is renderInline with suppression flags used inside authored
// link text, where emitting another anchor would produce invalid HTML.
func renderInlineOpts(s string, h hooks, noAutolink, noReferences bool) string {
	resolve, resolveReference := h.resolve, h.reference
	var b strings.Builder
	i := 0
	for i < len(s) {
		// Inline code span.
		if s[i] == '`' {
			if j := strings.IndexByte(s[i+1:], '`'); j >= 0 {
				code := s[i+1 : i+1+j]
				b.WriteString("<code>")
				if noReferences {
					b.WriteString(html.EscapeString(code))
				} else {
					b.WriteString(renderCodeReferences(code, h))
				}
				b.WriteString("</code>")
				i += 1 + j + 1
				continue
			}
		}

		// Wikilink — render as a styled span; resolution to a target
		// route is a follow-up. Detected conservatively (bare slug only).
		if strings.HasPrefix(s[i:], "[[") {
			if slug, n, ok := matchWikilink(s[i:]); ok {
				b.WriteString(`<span class="wikilink">`)
				b.WriteString(html.EscapeString(slug))
				b.WriteString("</span>")
				i += n
				continue
			}
		}

		// Image ![alt](name.png): only through the hook, only for a bare
		// name ImageType accepts. Anything else falls through and renders
		// as it always has — a literal '!' before a link.
		if h.image != nil && strings.HasPrefix(s[i:], "![") {
			if alt, name, n, ok := matchLink(s[i+1:]); ok && ImageType(name) != "" {
				if src := h.image(name); src != "" && safeHref(src) {
					b.WriteString(`<img src="`)
					b.WriteString(html.EscapeString(src))
					b.WriteString(`" alt="`)
					b.WriteString(html.EscapeString(alt))
					b.WriteString(`" loading="lazy">`)
					i += 1 + n
					continue
				}
			}
		}

		// Link [text](url).
		if s[i] == '[' {
			if text, url, n, ok := matchLink(s[i:]); ok {
				href := url
				if h.fragments && len(url) > 1 && url[0] == '#' {
					href = "#" + headingIDPrefix + strings.ToLower(url[1:])
				}
				if resolve != nil && isRelativeLink(url) {
					if h := resolve(url); h != "" {
						href = h
					}
				}
				if !safeHref(href) {
					// Disallowed scheme (javascript:, data:, …): drop the
					// anchor, keep the visible label as inert inline text —
					// the renderer's usual "degrade to text" behaviour.
					// No enclosing <a> here, so autolinks stay live.
					b.WriteString(renderInlineOpts(text, h, noAutolink, true))
					i += n
					continue
				}
				writeAnchorOpen(&b, href, h.origin)
				// Suppress autolinks in the label: a bare URL here would
				// otherwise emit an <a> nested inside this one.
				b.WriteString(renderInlineOpts(text, h, true, true))
				b.WriteString("</a>")
				i += n
				continue
			}
		}

		// Bold (checked before italic so `**` isn't consumed as two `*`).
		if strings.HasPrefix(s[i:], "**") {
			if inner, n, ok := matchDelim(s[i:], "**"); ok {
				b.WriteString("<strong>")
				b.WriteString(renderInlineOpts(inner, h, noAutolink, noReferences))
				b.WriteString("</strong>")
				i += n
				continue
			}
		}

		// Italic.
		if s[i] == '*' {
			if inner, n, ok := matchDelim(s[i:], "*"); ok {
				b.WriteString("<em>")
				b.WriteString(renderInlineOpts(inner, h, noAutolink, noReferences))
				b.WriteString("</em>")
				i += n
				continue
			}
		}

		// Bare-URL autolink (suppressed inside anchor link text).
		if !noAutolink && hasURLPrefix(s[i:]) {
			url, n := scanURL(s[i:])
			writeAnchorOpen(&b, url, h.origin)
			b.WriteString(html.EscapeString(url))
			b.WriteString("</a>")
			i += n
			continue
		}

		if !noReferences && resolveReference != nil {
			if ref, n, ok := matchReference(s, i); ok {
				writeReference(&b, ref, h)
				i += n
				continue
			}
		}

		// Default: escape one byte. UTF-8 continuation bytes (>=0x80)
		// are never the special ASCII chars, so writing them raw is safe.
		writeEscapedByte(&b, s[i])
		i++
	}
	return b.String()
}

func renderCodeReferences(s string, h hooks) string {
	resolve := h.reference
	if resolve == nil {
		return html.EscapeString(s)
	}
	var b strings.Builder
	if ref, n, ok := matchCommit(s, 0); ok && n == len(s) {
		writeReference(&b, ref, h)
		return b.String()
	}
	if isSlug(s) {
		ref := Reference{Kind: ReferenceRun, Text: s}
		if href := resolve(ref); safeHref(href) && href != "" {
			writeResolvedReference(&b, ref.Text, href, h.origin)
			return b.String()
		}
	}
	for i := 0; i < len(s); {
		if ref, n, ok := matchReference(s, i); ok {
			writeReference(&b, ref, h)
			i += n
			continue
		}
		writeEscapedByte(&b, s[i])
		i++
	}
	return b.String()
}

func writeReference(b *strings.Builder, ref Reference, h hooks) {
	href := h.reference(ref)
	if href == "" || !safeHref(href) {
		b.WriteString(html.EscapeString(ref.Text))
		return
	}
	writeResolvedReference(b, ref.Text, href, h.origin)
}

func writeResolvedReference(b *strings.Builder, text, href, origin string) {
	writeAnchorOpen(b, href, origin)
	b.WriteString(html.EscapeString(text))
	b.WriteString("</a>")
}

// writeAnchorOpen writes the opening tag of every anchor the renderer
// emits: href, already resolved and safeHref-checked, escaped, then the
// attributes LinkAttrs gives it against the page's origin.
func writeAnchorOpen(b *strings.Builder, href, origin string) {
	b.WriteString(`<a href="`)
	b.WriteString(html.EscapeString(href))
	b.WriteByte('"')
	b.WriteString(LinkAttrs(href, origin))
	b.WriteByte('>')
}

func writeEscapedByte(b *strings.Builder, c byte) {
	switch c {
	case '<':
		b.WriteString("&lt;")
	case '>':
		b.WriteString("&gt;")
	case '&':
		b.WriteString("&amp;")
	case '"':
		b.WriteString("&#34;")
	case '\'':
		b.WriteString("&#39;")
	default:
		b.WriteByte(c)
	}
}

func matchReference(s string, i int) (Reference, int, bool) {
	if ref, n, ok := matchQualifiedRun(s, i); ok {
		return ref, n, true
	}
	return matchCommit(s, i)
}

func matchCommit(s string, i int) (Reference, int, bool) {
	if i > 0 && isTokenByte(s[i-1]) {
		return Reference{}, 0, false
	}
	end := i
	hasLetter := false
	for end < len(s) && isLowerHex(s[end]) {
		if s[end] >= 'a' && s[end] <= 'f' {
			hasLetter = true
		}
		end++
	}
	if n := end - i; n < 7 || n > 40 || !hasLetter {
		return Reference{}, 0, false
	}
	if end < len(s) && isTokenByte(s[end]) {
		return Reference{}, 0, false
	}
	return Reference{Kind: ReferenceCommit, Text: s[i:end]}, end - i, true
}

func matchQualifiedRun(s string, i int) (Reference, int, bool) {
	if i > 0 && (isSlugByte(s[i-1]) || s[i-1] == '/') {
		return Reference{}, 0, false
	}
	projectEnd := i
	for projectEnd < len(s) && isSlugByte(s[projectEnd]) {
		projectEnd++
	}
	if projectEnd == i || projectEnd >= len(s) || s[projectEnd] != '/' || !isSlug(s[i:projectEnd]) {
		return Reference{}, 0, false
	}
	slugEnd := projectEnd + 1
	for slugEnd < len(s) && isSlugByte(s[slugEnd]) {
		slugEnd++
	}
	if slugEnd == projectEnd+1 || !isSlug(s[projectEnd+1:slugEnd]) {
		return Reference{}, 0, false
	}
	if slugEnd < len(s) && (isSlugByte(s[slugEnd]) || s[slugEnd] == '/') {
		return Reference{}, 0, false
	}
	return Reference{Kind: ReferenceRun, Text: s[i:slugEnd]}, slugEnd - i, true
}

func isSlug(s string) bool {
	if s == "" || !isLowerAlphaNumeric(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isSlugByte(s[i]) {
			return false
		}
	}
	return true
}

func isSlugByte(c byte) bool {
	return isLowerAlphaNumeric(c) || c == '-'
}

func isLowerAlphaNumeric(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

func isLowerHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f'
}

func isTokenByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

// matchWikilink expects s to start with "[[". On a conservative match
// it returns the slug, the byte length consumed (including the "]]"),
// and true.
func matchWikilink(s string) (slug string, n int, ok bool) {
	end := strings.Index(s, "]]")
	if end < 0 {
		return "", 0, false
	}
	inner := s[2:end]
	if !wikilinkSlugRe.MatchString(inner) {
		return "", 0, false
	}
	return inner, end + 2, true
}

// matchLink expects s to start with '['. It matches a `[text](url)`
// link with no nested brackets in the text and returns the text, the
// url, the bytes consumed, and true.
func matchLink(s string) (text, url string, n int, ok bool) {
	closeText := strings.IndexByte(s, ']')
	if closeText < 0 || closeText+1 >= len(s) || s[closeText+1] != '(' {
		return "", "", 0, false
	}
	closeURL := strings.IndexByte(s[closeText+2:], ')')
	if closeURL < 0 {
		return "", "", 0, false
	}
	text = s[1:closeText]
	url = s[closeText+2 : closeText+2+closeURL]
	return text, url, closeText + 2 + closeURL + 1, true
}

// matchDelim expects s to start with delim and returns the content up
// to the next unescaped delim, the bytes consumed, and true. A space
// immediately after the opening delim disqualifies the match (so
// "2 * 3 * 4" isn't italicised), as does empty content.
func matchDelim(s, delim string) (inner string, n int, ok bool) {
	if len(s) <= len(delim) || s[len(delim)] == ' ' {
		return "", 0, false
	}
	rest := s[len(delim):]
	close := strings.Index(rest, delim)
	if close <= 0 {
		return "", 0, false
	}
	return rest[:close], len(delim) + close + len(delim), true
}

// isRelativeLink reports whether url is a relative target the resolve
// hook should get a crack at — i.e. not a scheme URL, mailto, root-
// relative path, or in-page anchor.
func isRelativeLink(url string) bool {
	if url == "" {
		return false
	}
	if strings.HasPrefix(url, "/") || strings.HasPrefix(url, "#") {
		return false
	}
	if strings.HasPrefix(url, "mailto:") {
		return false
	}
	return !strings.Contains(url, "://")
}

// safeHref reports whether href is safe to emit as an <a href>. Targets
// with no scheme (relative, root-relative, or #anchor) pass; scheme
// targets pass only for http/https/mailto. This drops javascript:,
// data:, vbscript:, file:, etc.
func safeHref(href string) bool {
	switch schemeOf(href) {
	case "", "http", "https", "mailto":
		return true
	default:
		return false
	}
}

// ExternalAttrs is the attribute pair every external web link carries,
// leading space included: a fresh tab for each activation, with no handle
// back to the board's page and no referrer sent.
const ExternalAttrs = ` target="_blank" rel="noopener noreferrer"`

// LinkAttrs is the one rule for whether an anchor leaves the board: the
// extra attributes for an anchor to href, a final destination that has
// already been resolved and safety-checked. An http(s) or network-path
// ("//host/…") destination gets ExternalAttrs unless it is origin, the
// page's own scheme://host[:port] (host case and default ports aside);
// an empty origin matches nothing. Every other destination — relative,
// root-relative, a fragment or query, mailto: — gets none and opens in
// place.
func LinkAttrs(href, origin string) string {
	// Browsers drop tabs and newlines anywhere in a URL, trim C0 controls
	// and spaces at its ends, and read '\' as '/' in an http(s) URL.
	clean := strings.Map(func(r rune) rune {
		switch r {
		case '\t', '\n', '\r':
			return -1
		case '\\':
			return '/'
		}
		return r
	}, href)
	clean = strings.TrimFunc(clean, func(r rune) bool { return r <= ' ' })
	switch scheme := schemeOf(clean); {
	case scheme == "http" || scheme == "https":
	case scheme == "" && strings.HasPrefix(clean, "//"):
	default:
		return ""
	}
	if sameOrigin(clean, origin) {
		return ""
	}
	return ExternalAttrs
}

// sameOrigin reports whether the http(s) or network-path URL href names
// the origin scheme://host[:port]. A network-path URL takes the origin's
// scheme, as the browser resolves it. Anything that fails to parse is not
// the same origin.
func sameOrigin(href, origin string) bool {
	if origin == "" {
		return false
	}
	o, err := url.Parse(origin)
	if err != nil || o.Host == "" {
		return false
	}
	u, err := url.Parse(href)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "" {
		scheme = strings.ToLower(o.Scheme)
	}
	if scheme != strings.ToLower(o.Scheme) {
		return false
	}
	return strings.EqualFold(u.Hostname(), o.Hostname()) && effectivePort(u, scheme) == effectivePort(o, scheme)
}

// effectivePort is u's port, or scheme's default when u names none.
func effectivePort(u *url.URL, scheme string) string {
	if p := u.Port(); p != "" {
		return strings.TrimLeft(p, "0")
	}
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// schemeOf returns the lowercased URL scheme of href (without the ':'),
// or "" if href is relative. A scheme is an ASCII letter followed by
// letters/digits/'+'/'-'/'.' up to a ':'. ASCII control chars and spaces
// are skipped while scanning so a browser-stripped `java\tscript:` or a
// leading-space ` javascript:` can't smuggle a scheme past the check.
func schemeOf(href string) string {
	var sb strings.Builder
	for i := 0; i < len(href); i++ {
		c := href[i]
		if c <= ' ' { // C0 controls + space: browsers strip/trim these
			continue
		}
		if c == ':' {
			if sb.Len() == 0 {
				return ""
			}
			return strings.ToLower(sb.String())
		}
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isCont := isLetter || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
		if sb.Len() == 0 && !isLetter {
			return "" // first scheme char must be a letter; else relative
		}
		if !isCont {
			return "" // hit '/', '?', '#', or a path char before ':'
		}
		sb.WriteByte(c)
	}
	return ""
}

func hasURLPrefix(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// scanURL reads a bare URL from the front of s, stopping at whitespace
// or a delimiter, and trims trailing sentence punctuation.
func scanURL(s string) (url string, n int) {
	end := strings.IndexAny(s, " \t\n<>()[]\"'")
	if end < 0 {
		end = len(s)
	}
	url = s[:end]
	for len(url) > 0 && strings.ContainsRune(".,;:!?", rune(url[len(url)-1])) {
		url = url[:len(url)-1]
	}
	return url, len(url)
}
