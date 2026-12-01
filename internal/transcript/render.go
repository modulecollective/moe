package transcript

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// RenderOptions tune the renderer's output. Zero-value defaults are
// "show everything readable", which is what `moe <workflow> log` and the
// auto-tail both want. Future verbose modes (thinking, raw JSON) hook
// in here without touching the call site.
type RenderOptions struct {
	// MaxOutputLines controls when to elide the middle lines of tool output.
	// Each retained line also has a byte cap. Zero uses the default line
	// limit. Negative disables both forms of elision.
	MaxOutputLines int
}

const (
	// defaultMaxOutputLines is the "absurdly long" threshold from the
	// design. 40 keeps the most useful operator surface (the head and
	// tail of a Bash run, a small Read, an error message) intact
	// while collapsing the middle of a long file read or test-runner
	// dump that nobody scrolls through anyway.
	defaultMaxOutputLines = 40
	// 2 KiB leaves room for long compiler commands and errors while
	// keeping a single line of minified JSON from flooding the terminal.
	maxOutputLineBytes = 2 << 10
	// elisionHead / elisionTail are the per-side counts when elision
	// kicks in. 8/8 keeps both ends meaningful for shell output where
	// the early lines establish what was happening and the late lines
	// carry the error or summary.
	elisionHead = 8
	elisionTail = 8
)

// Render writes ev to w in operator-readable plain text. Each event
// gets a header line ("12:34:56 assistant") and a body indented by
// two spaces. ToolResult events fold directly under the preceding
// event (no blank separator, no header of their own) so a call and
// its result read as one tight block — both backends emit them in
// call-then-result order, so adjacency is the pairing.
//
// Before a header-bearing event whose Model differs from the last one
// announced, Render prints a "model: <id>" marker line so the operator
// sees which backend produced the turn. In the common case (one model
// per transcript) that is a single line at the first modelled event;
// on a genuine mid-transcript switch a second marker lands at the
// switch point. Empty-model events (user/system, synthetic
// placeholders) neither announce nor reset the tracker, so a transcript
// with no modelled events renders exactly as it did before.
//
// Returns the first write error (io errors abort the render rather
// than silently dropping later events). Zero events render to an
// empty writer — callers print their own "no transcript" notice.
func Render(w io.Writer, ev []Event, opts RenderOptions) error {
	max := opts.MaxOutputLines
	if max == 0 {
		max = defaultMaxOutputLines
	}
	lastModel := ""
	for i, e := range ev {
		if i > 0 && e.Kind != KindToolResult {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		// A tool result folds under its call and never carries its own
		// header, so a marker is only ever considered before a headered
		// event. The blank line above already separates this event from
		// the previous one; the marker slots into that gap with its own
		// trailing blank before the header.
		if e.Kind != KindToolResult && e.Model != "" && e.Model != lastModel {
			lastModel = e.Model
			if _, err := fmt.Fprintf(w, "model: %s\n\n", e.Model); err != nil {
				return err
			}
		}
		if err := renderEvent(w, e, max); err != nil {
			return err
		}
	}
	return nil
}

func renderEvent(w io.Writer, e Event, maxOut int) error {
	switch e.Kind {
	case KindUserText, KindAssistantText, KindSystem:
		if _, err := fmt.Fprintln(w, eventHeader(e)); err != nil {
			return err
		}
		return writeIndented(w, e.Text, "  ")
	case KindToolCall:
		// One-line tool call: "12:34:56 tool: Read(path/to/file)".
		// Args may be empty for tools we don't summarise; render
		// "Name()" rather than just "Name" so it's clear it's a
		// call.
		name := e.Tool
		if name == "" {
			name = "<tool>"
		}
		_, err := fmt.Fprintf(w, "%s %s(%s)\n", eventHeader(e), name, e.Args)
		return err
	case KindToolResult:
		// No header — the result folds under its preceding call.
		// Errored results get a single "  ✗ failed" marker line so
		// the operator sees the failure at a glance even when the
		// output is empty.
		if e.Error {
			if _, err := fmt.Fprintln(w, "  ✗ failed"); err != nil {
				return err
			}
		}
		return writeIndented(w, elide(e.Output, maxOut), "    ")
	}
	return nil
}

// eventHeader returns the per-event header line: "HH:MM:SS kind".
// Zero timestamps are rendered without the time prefix so the renderer
// still produces something useful on transcripts where an adapter
// couldn't recover one.
func eventHeader(e Event) string {
	label := kindLabel(e.Kind)
	if e.Time.IsZero() {
		return label
	}
	return e.Time.Local().Format("15:04:05") + " " + label
}

func kindLabel(k Kind) string {
	switch k {
	case KindUserText:
		return "user"
	case KindAssistantText:
		return "assistant"
	case KindToolCall:
		return "tool:"
	case KindSystem:
		return "system"
	}
	return "?"
}

// writeIndented prefixes every non-empty line of s with indent and
// writes it to w. An empty s writes nothing. Trailing whitespace per
// line is preserved (Bash output, for instance, sometimes ends in
// trailing spaces that matter to the operator scanning for stray
// characters).
func writeIndented(w io.Writer, s, indent string) error {
	if s == "" {
		return nil
	}
	// Trim a single trailing newline so the per-block separator
	// (the blank line Render writes between events) doesn't compound
	// with an output that already ends in \n.
	s = strings.TrimRight(s, "\n")
	for line := range strings.SplitSeq(s, "\n") {
		if _, err := fmt.Fprintf(w, "%s%s\n", indent, line); err != nil {
			return err
		}
	}
	return nil
}

// elide keeps the head and tail when the output exceeds maxLines and
// the excerpts would leave a gap. Each kept line is capped by bytes.
// Markers report omitted lines and bytes. A negative maxLines disables
// both caps.
func elide(s string, maxLines int) string {
	if s == "" || maxLines < 0 {
		return s
	}
	body := strings.TrimRight(s, "\n")
	lines := strings.Split(body, "\n")
	elided := 0
	if len(lines) > maxLines && len(lines) > elisionHead+elisionTail {
		elided = len(lines) - elisionHead - elisionTail
		lines = append(lines[:elisionHead], lines[len(lines)-elisionTail:]...)
	} else if len(body) <= maxOutputLineBytes {
		return s
	}
	for i, line := range lines {
		lines[i] = elideLine(line)
	}
	if elided > 0 {
		lines = slices.Insert(lines, elisionHead, fmt.Sprintf("[%d lines elided]", elided))
	}
	return strings.Join(lines, "\n")
}

func elideLine(line string) string {
	if len(line) <= maxOutputLineBytes {
		return line
	}
	head := maxOutputLineBytes / 2
	tail := len(line) - maxOutputLineBytes/2
	// Move inward to rune boundaries. Bound the search for malformed UTF-8.
	for i := 0; i < utf8.UTFMax && !utf8.RuneStart(line[head]); i++ {
		head--
	}
	for i := 0; i < utf8.UTFMax && !utf8.RuneStart(line[tail]); i++ {
		tail++
	}
	// Round up so a barely-over-cap line reports at least 1 KiB.
	kib := 1 + (tail-head-1)/1024
	return line[:head] + fmt.Sprintf("\n[%d KiB elided]\n", kib) + line[tail:]
}
