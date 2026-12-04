// Package banner renders the small set of one-line marks that frame
// moe-originated output in the operator's terminal — stage entry, stage
// exit, the board header, and the dev-env / project-hook walker section
// headers. Content shapes live here; the styled-output primitives
// (TTY-aware Printf, NO_COLOR suppression) stay in cliout.
//
// One visual shape carries the run identity: the gradient one-liner
//
//	▓▒░ MINISTRY OF EVERYTHING ░▒▓  <suffix>
//
// rendered at every stage-session entry. The stage-exit
// footer mirrors the same gradient blocks (flipped) as a closing bookend
// so the top/bottom pair frames the stage block in scrollback without
// spending an extra line.
package banner

import (
	"bytes"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/modulecollective/moe/internal/cliout"
)

// bar is the entry/dash mark: gradient block, label, gradient block.
// barOpen / barClose are the closing-bookend gradients used by the
// stage exit footer — same blocks, no inner label.
const (
	bar      = "▓▒░ MINISTRY OF EVERYTHING ░▒▓"
	barOpen  = "░▒▓"
	barClose = "▓▒░"
)

// StageEntry prints the top-of-stage banner: gradient mark, agent,
// workflow · stage, project + run. Fired once at the start of every
// stage session — the one place every stage-using verb funnels through.
func StageEntry(w io.Writer, agent, workflow, stage, project, run string) {
	SetTitle(w, StageTitle(project, run, workflow, stage))
	cliout.Printf(w, "%s  [%s] %s · %s  ·  %s/%s\n", bar, agent, workflow, stage, project, run)
}

// StageExit prints the stage-bottom footer. Flipped gradient blocks
// bookend a `complete` status plus the same project + run anchor as
// the entry. Skipped on error exits — pairing every error with a
// "complete" footer would be worse than the asymmetry. A turn that
// committed nothing is narrated by the "no document changes; nothing
// committed" stdout line the caller prints just above.
func StageExit(w io.Writer, stage, project, runID string) {
	SetTitle(w, "✓ "+StageTitle(project, runID, "", ""))
	cliout.Printf(w, "%s %s complete  ·  %s/%s %s\n", barOpen, stage, project, runID, barClose)
}

// SetTitle writes a sanitized OSC 2 title to a terminal. Title updates
// are best effort and independent of color settings.
func SetTitle(w io.Writer, title string) {
	if cliout.IsTTY(w) {
		_, _ = io.WriteString(w, titleSeq(title))
	}
}

// StageTitle is the one name a stage goes by outside MoE's own
// scrollback: `<project>/<run> <workflow>:<stage>`, or `<project>/<run>`
// when there is no stage. The banner's OSC 2 pane title, the Rex OSC 7501
// status record, and the interactive agent launch (Claude's `--name`)
// all use it, so whichever writer last set the pane title, the pane
// reads the same. The run slug follows the project and leads the stage
// so the part that tells panes apart survives a truncating header.
func StageTitle(project, run, workflow, stage string) string {
	title := project + "/" + run
	switch {
	case stage == "":
	case workflow == "":
		title += " " + stage
	default:
		title += " " + workflow + ":" + stage
	}
	return sanitizeTitle(title)
}

// titleSeq builds the OSC 2 pane/window title sequence for title.
func titleSeq(title string) string {
	return "\x1b]2;" + sanitizeTitle(title) + "\x07"
}

// sanitizeTitle drops malformed UTF-8 and control characters: a title is
// a terminal-control payload (MoE's OSC 2, the agent's own title write),
// and a control could terminate or replace the sequence carrying it.
func sanitizeTitle(title string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(title, ""))
}

// HookSection prints the section header for a hook-walker pass:
//
//	▸ <label>: <n> scripts in <dirRel>
//
// Called once per walker (dev-env setup, dev-env teardown, pre-push)
// before any script runs. Walkers that find no scripts skip this entry
// — empty walkers stay silent.
func HookSection(w io.Writer, label string, scriptCount int, dirRel string) {
	noun := "scripts"
	if scriptCount == 1 {
		noun = "script"
	}
	cliout.Printf(w, "▸ %s: %d %s in %s\n", label, scriptCount, noun, dirRel)
}

// HookCacheHit prints the dev-env "cache was reused, no setup ran" line.
// Replaces today's silent short-circuit so the operator can tell a fast
// stage open apart from one that re-ran the scripts.
func HookCacheHit(w io.Writer, label, cacheRel string) {
	cliout.Printf(w, "▸ %s cached (%s)\n", label, cacheRel)
}

// HookStart prints the per-script header that opens one script's
// output block.
func HookStart(w io.Writer, script string) {
	cliout.Printf(w, "→ %s\n", script)
}

// HookDone prints the per-script footer with wall-clock elapsed. One
// decimal place of seconds is enough resolution for setup scripts.
func HookDone(w io.Writer, script string, elapsed time.Duration) {
	cliout.Printf(w, "← %s (%.1fs)\n", script, elapsed.Seconds())
}

// IndentStderr wraps w so each line of script output is prefixed by
// two spaces — visually nesting the script's stderr under its HookStart
// header. Non-TTY destinations (test buffers, CI pipes) pass through
// unchanged so assertions on raw script output don't break.
func IndentStderr(w io.Writer) io.Writer {
	if !cliout.IsTTY(w) {
		return w
	}
	return &indenter{w: w, atStart: true}
}

// indenter prefixes each new line written through it with "  ". The
// atStart flag tracks whether the next byte begins a fresh line; bytes
// that immediately follow a `\n` get the prefix.
type indenter struct {
	w       io.Writer
	atStart bool
}

func (i *indenter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var buf bytes.Buffer
	for _, b := range p {
		if i.atStart && b != '\n' {
			buf.WriteString("  ")
			i.atStart = false
		}
		buf.WriteByte(b)
		if b == '\n' {
			i.atStart = true
		}
	}
	if _, err := i.w.Write(buf.Bytes()); err != nil {
		return 0, err
	}
	return len(p), nil
}

var _ io.Writer = (*indenter)(nil)
