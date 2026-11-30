package ui

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/modulecollective/moe/internal/cliout"
)

const helpText = `Keys
  /              search board labels from any pane (see Search below)
  Up/Down, j/k   select the previous/next board item
  PgUp/PgDn      page the focused pane; Home/End jump to its ends
  Tab/Shift-Tab  cycle board, details and console
  n              write a note to the selected run or idea
  p              write a note to the next pulse (no selection needed)
  a              answer the selected run's open question
  e              edit the selected open idea, intent or chore
  g              set the selected open idea's SDLC licence
  d              set its design-only licence
  u              clear either idea licence
  t              reveal the selected run's Rex terminal
  o              open a run for the selected chore now (starts nothing)
  :              command line for the selected item
  ?              this help (Esc closes)
  q, Ctrl-C      quit (asks first when drafts are unsaved)

Search (/)
  Literal, case-insensitive project/run substring; surrounding spaces ignored
  All board rows, including off-screen items and kept drafts; no prose search
  Board order and groups stay; * marks matches, > marks the selected match
  Up/Down move among matching occurrences, stopping at either end
  Empty query selects among all items without match marks
  Enter accepts selection and returns to board navigation; starts no action
  Esc / Ctrl-C cancel and restore the previous selection and pane
  Refresh keeps the matching occurrence, then the same run, then first match
  No matches clears the preview; edit or cancel (Enter stays in search)
  Arrows, Home/End, Backspace/Delete and word keys edit the query
  Paste is literal; newlines become spaces; all printable shortcuts are text
  Tab, Shift-Tab, page and save/discard keys have no search action
  Ctrl-L redraws; Ctrl-Z suspends

Editor
  Ctrl-S save · Esc back (the draft is kept) · Ctrl-X discard
  Enter or Shift+Enter inserts a newline
  Arrows, Home/End, Backspace/Delete, paste edit the draft
  Alt-Backspace / Ctrl-W delete the previous whitespace-delimited word
  Alt-Left/Right or Alt-b/f move by a word

Commands (:)
  moe                                        shared conversation; Esc returns to board
  serve pause|unpause|status                 global 24h pause; admitted work may finish
  pulse-note                                  a note the next sweep reads; starts nothing
  agent [codex|claude|reset]                  global default for 24h; no argument shows status
  Tab / Shift-Tab complete command names, cycle forward / backward
  Type a space before arguments; Enter submits
  pause | handoff | park | finish | resume    the selected run
  new-idea <project>/<slug>                   opens a draft; creates on save
  new-intent <project>/<slug>
  Slugs use lowercase letters, digits and hyphens, e.g. :new-idea p/my-idea
  edit | close                                the selected idea or intent
  new-chore <project>/<name>                  opens a chore definition; adds it on save
  edit | open | delete                        the selected chore (delete asks first)
  tag-sdlc | tag-design | untag               the selected idea's licence
  terminal | help | quit

Pane headings use a heavy rule for the input recipient (also without color).
Board ranges count scrollable lines, including headings and blank rows.
The activity chart stays pinned when space permits; its star twinkles while a run is live.
Console: six message rows; arrows/page/Home scroll history; End follows newest.
Minimum terminal size: 40 columns by 20 rows.
Confirmations: y accepts, Esc cancels; arrows/page/Home/End scroll the question.

Notes reach the run's next prompt; they never pause, resume or start
work. finish ships the run (!!) from its next boundary. resume releases
a hold and starts nothing. Tagging licenses later pickup; it launches
nothing. A chore edits as a header of key: value lines, a --- line,
then its prompt; open writes its run and leaves starting it to you or
the heartbeat.`

// frame is one painted screen: exactly m.high rows, plus where the
// cursor goes when it shows.
type frame struct {
	rows           []string
	cursor         bool
	curRow, curCol int
}

func (m *model) view() frame {
	f := frame{rows: make([]string, m.high)}
	w := m.width - 1 // never write the last column: no autowrap
	if m.tooSmall() {
		for i, l := range []string{"too small", fmt.Sprintf("%dx%d, need 40x20", m.width, m.high), "nothing is lost"} {
			if i < len(f.rows) {
				f.rows[i] = plain(l, w)
			}
		}
		return f
	}
	if m.focus == paneMoE {
		return m.chatView()
	}
	if m.mode == modeConfirm {
		// A pending decision owns its screen: history position, arrivals and
		// the selected item's details cannot hide the action or its target.
		rows := m.confirmationRows()
		h := m.high - 3 // title, confirmation heading, footer
		top := min(m.confirm.top, max(len(rows)-h, 0))
		m.confirm.top = top
		f.rows[0] = m.titleRow(w)
		label := "Confirm" + m.statusLabel()
		label += fmt.Sprintf(" [%d–%d/%d]", top+1, min(top+h, len(rows)), len(rows))
		f.rows[1] = m.heading(label, true, w)
		copy(f.rows[2:m.high-1], rows[top:min(top+h, len(rows))])
		f.rows[m.high-1], _ = m.footerRow(w)
		return f
	}
	l := m.layout()
	bh, dh := l.board, l.detail
	f.rows[0] = m.titleRow(w)
	for i := range l.overview {
		line := m.overview[i]
		art := m.art
		if i >= art.Start && i < art.Start+art.Height && len(art.Frames) > 0 {
			line = art.Frames[m.animation%len(art.Frames)][i-art.Start]
		}
		f.rows[l.overviewRow+i] = boardLine(line, false, w)
	}
	f.rows[l.boardRule] = m.boardHeading(w)
	row := l.boardRow

	sel, hasSel := m.selected()
	matches := map[int]bool{}
	if m.mode == modeSearch && strings.TrimSpace(m.search.ed.String()) != "" {
		for _, i := range m.search.candidates {
			matches[m.board.Items[i].Line] = true
		}
	}
	for i := range bh {
		n := m.boardTop + i
		if n < len(m.board.Lines) {
			marker := byte(0)
			if matches[n] {
				marker = '*'
			}
			if hasSel && sel.Line == n {
				marker = '>'
			}
			f.rows[row] = markedBoardLine(m.board.Lines[n], marker, w)
		}
		row++
	}

	f.rows[l.detailRule] = m.dividerRow(sel, hasSel, w)
	row = l.detailRow

	lines, cur := m.detailLines(sel, hasSel, w, dh)
	for i := range dh {
		if i < len(lines) {
			f.rows[row+i] = lines[i]
		}
	}
	if cur != nil {
		f.cursor, f.curRow, f.curCol = true, row+cur.row, cur.col
	}

	label := "Console"
	if m.console.unread > 0 {
		label += fmt.Sprintf(" · %d new (End follows)", m.console.unread)
	}
	// Keep the full title/unread count and normal divider padding. Narrow
	// consoles still expose the full setting through :agent.
	extra := m.board.AgentLabel
	showDefault := extra != "" && textWidth(label+" · "+extra)+4 <= w
	if showDefault {
		label += " · " + extra
	}
	consoleHeading := m.heading(label, m.paneFocused(paneConsole), w)
	if showDefault && m.color {
		color := cliout.Dim
		if m.paneFocused(paneConsole) {
			color = cliout.Bright
		}
		consoleHeading = strings.Replace(consoleHeading, " · "+extra, " · "+cliout.Dim+extra+cliout.Reset+color, 1)
	}
	f.rows[l.consoleRule] = consoleHeading
	row = l.consoleRow
	for i, line := range m.consoleLines() {
		f.rows[row+i] = line
	}
	row += m.consoleHeight()
	footer, fcur := m.footerRow(w)
	f.rows[row] = footer
	if fcur >= 0 {
		f.cursor, f.curRow, f.curCol = true, row, fcur
	}
	return f
}

// titleRow is the banner bar with the clock ending on the last painted
// column. Too narrow for both, the gap floors at two spaces and the row
// clips like any other.
func (m *model) titleRow(w int) string {
	if m.board.Clock == "" {
		return boardLine(m.board.Banner, false, w)
	}
	gap := max(w-textWidth(m.board.Banner)-textWidth(m.board.Clock), 2)
	return boardLine(m.board.Banner+strings.Repeat(" ", gap)+m.board.Clock, false, w)
}

// paneFocused follows the actual input recipient, including modal input.
func (m *model) paneFocused(p pane) bool {
	switch m.mode {
	case modeEdit, modeSave, modeHelp:
		return p == paneDetail
	case modeCommand, modeChoice, modeConfirm, modeSearch:
		return false
	}
	return m.focus == p
}

func (m *model) heading(label string, focused bool, w int) string {
	rule, color := "─", cliout.Dim
	if focused {
		rule, color = "━", cliout.Bright
	}
	s := plain(strings.Repeat(rule, 2)+" "+label+" ", w)
	if pad := w - textWidth(s); pad > 0 {
		s += strings.Repeat(rule, pad)
	}
	if m.color {
		return color + s + cliout.Reset
	}
	return s
}

func (m *model) statusLabel() string {
	s := ""
	// Preserve both state cues even when a job's label or filters are long.
	if n := m.dirtyDrafts(); n > 0 {
		s += " · " + plural(n, "unsaved draft")
	}
	if m.busy != nil {
		s += " · working: " + m.busy.label
	}
	return s
}

func (m *model) boardHeading(w int) string {
	s := "Board" + m.statusLabel()
	if m.board.Header != "" {
		s += " · " + m.board.Header
	}
	if len(m.board.Lines) > m.boardHeight() {
		pos := fmt.Sprintf(" · lines %d–%d of %d", m.boardTop+1, min(m.boardTop+m.boardHeight(), len(m.board.Lines)), len(m.board.Lines))
		if textWidth(SafeText(s+pos))+4 <= w {
			s += pos
		}
	}
	return m.heading(s, m.paneFocused(paneBoard), w)
}

func (m *model) dividerRow(sel Item, ok bool, w int) string {
	label := "(nothing selected)"
	if ok {
		label = sel.Label()
	}
	if m.mode == modeEdit && m.active != nil {
		label = "editing " + draftWhat(m.active.key)
	}
	if m.mode == modeSave {
		label = draftWhat(m.saveDraft.key)
	}
	if m.mode == modeHelp {
		label = "Help"
	}
	return m.heading("Details · "+label, m.paneFocused(paneDetail), w)
}

// detailLines is the lower pane, already clipped, scrolled to detailTop
// (or to the editor's cursor), with the cursor's place when editing.
func (m *model) detailLines(sel Item, ok bool, w, h int) ([]string, *cell) {
	var src []string
	switch m.mode {
	case modeSearch:
		if !ok {
			src = []string{"No matches"}
		} else {
			src = m.itemDetail(sel, ok)
		}
	case modeHelp:
		src = strings.Split(helpText, "\n")
	case modeSave:
		if h < 3 {
			return []string{"g  save + tag sdlc", "d  save + tag design only"}, nil
		}
		return []string{"Enter/s  save only", "g  save + tag sdlc", "d  save + tag design only"}, nil
	case modeEdit:
		d := m.active
		var head []string
		for _, l := range m.draftWarnings(d) {
			head = append(head, wrapRows(l, w)...)
		}
		// At most half the pane: the text being edited keeps the rest,
		// and the details (Esc) carry every line.
		head = head[:min(len(head), max(h/2, 1))]
		rows, cr, cc := d.ed.layout(max(w, 1))
		visible := h - len(head)
		top := 0
		if visible > 0 && cr >= visible {
			top = cr - visible + 1
		}
		var out []string
		out = append(out, head...)
		for i := top; i < len(rows) && len(out) < h; i++ {
			out = append(out, rows[i]) // layout already made it safe and fit
		}
		if visible <= 0 {
			return out, nil
		}
		return out, &cell{row: len(head) + cr - top, col: cc}
	default:
		src = m.itemDetail(sel, ok)
	}
	// Wrapped, not clipped: every character of a long line is reachable
	// by scrolling.
	var rows []string
	for _, l := range src {
		rows = append(rows, wrapRows(l, w)...)
	}
	top := min(m.detailTop, max(len(rows)-h, 0))
	m.detailTop = top
	return rows[top:min(top+h, len(rows))], nil
}

// wrapRows makes s safe to paint and breaks it into rows of at most w
// cells.
func wrapRows(s string, w int) []string {
	p := []byte(sanitize(s))
	var rows []string
	start, cells := 0, 0
	for i := 0; i < len(p); {
		size, cw := cliout.TextUnit(p[i:])
		if cells+cw > w && i > start {
			rows = append(rows, string(p[start:i]))
			start, cells = i, 0
		}
		cells += cw
		i += size
	}
	return append(rows, string(p[start:]))
}

func (m *model) itemDetail(it Item, ok bool) []string {
	if !ok {
		return []string{"Nothing to show: the board is empty."}
	}
	out := append([]string(nil), it.Detail...)
	for _, d := range m.draftsFor(it) {
		if d.dirty() {
			out = append(out, "unsaved "+draftWhat(d.key)+" — "+reopenKey(d.key.purpose)+" to continue it")
		}
		out = append(out, m.draftWarnings(d)...)
	}
	if r := m.lastResult[it.Label()]; len(r) > 0 {
		out = append(out, "", "last action:")
		for _, l := range r {
			out = append(out, "  "+l)
		}
	}
	if it.Kind == ItemIdea || it.Kind == ItemIntent {
		out = append(out, "", "── canvas ──")
		out = append(out, strings.Split(strings.TrimRight(it.Body, "\n"), "\n")...)
	}
	if status := strings.TrimSpace(it.Status); status != "" {
		out = append(out, "", "── status ──")
		out = append(out, strings.Split(status, "\n")...)
	}
	return out
}

func reopenKey(purpose string) string {
	switch purpose {
	case "note":
		return "n"
	case "pulse-note":
		return "p"
	case "answer":
		return "a"
	case "body", "chore":
		return "e"
	}
	return ": new again"
}

func (m *model) draftsFor(it Item) []*draft {
	var out []*draft
	for _, d := range m.drafts {
		if draftFor(d.key, it) {
			out = append(out, d)
		}
	}
	return out
}

// footerRow is the key line, or the prompt with its cursor column.
func (m *model) footerRow(w int) (string, int) {
	switch m.mode {
	case modeSearch:
		return m.searchFooter(w)
	case modeCommand:
		hint := commandHint(m.cmd.String(), m.cmdTarget)
		line, cc := m.cmd.horizontal(max(w-4, 1))
		if textWidth(line)+3+textWidth(hint) < w-4 {
			line += "   " + hint
		}
		return m.heading(":"+line, true, w), 4 + cc
	case modeConfirm:
		if len(m.confirmationRows()) > m.high-3 {
			return plain("y confirm · Esc cancel · ↑↓/Pg scroll", w), -1
		}
		return plain("y confirm · n/Esc cancel", w), -1
	case modeSave:
		if m.detailHeight() >= 3 {
			return plain("Choose above · Esc back", w), -1
		}
		return plain("Enter/s  save only · Esc back", w), -1
	case modeChoice:
		var parts []string
		for i, c := range m.choices {
			parts = append(parts, fmt.Sprintf("%d %s", i+1, c.Label))
		}
		return m.heading("reveal in which Rex app? "+strings.Join(parts, " · ")+" · Esc cancel", true, w), -1
	case modeEdit:
		return plain("Ctrl-S save · Esc back · Ctrl-X discard · Ctrl-C quit", w), -1
	case modeHelp:
		return plain("Esc close help", w), -1
	}
	keys := []string{"/ search"}
	if it, ok := m.selected(); ok && it.Kind == ItemIdea && it.Editable {
		keys = append(keys, "g sdlc", "d design", "u untag")
	}
	keys = append(keys, "↑↓ select", "Tab pane")
	if it, ok := m.selected(); ok {
		if it.Notes {
			keys = append(keys, "n note")
		}
		if it.Question != nil || m.staleAnswer(it) != nil {
			keys = append(keys, "a answer")
		}
		if it.Editable {
			keys = append(keys, "e edit")
		}
		if it.Terminal {
			keys = append(keys, "t terminal")
		}
		if it.Kind == ItemChore && it.Editable {
			keys = append(keys, "o open now")
		}
	}
	keys = append(keys, ": command", "? help", "q quit")
	return plain(" "+strings.Join(keys, "  "), w), -1
}

// SafeText escapes external labels before a renderer adds trusted SGR.
// It also keeps a label on one physical line, preserving indexed row positions.
func SafeText(s string) string { return sanitize(s) }

// plain makes external text safe and clips it to w cells.
func plain(s string, w int) string {
	var b bytes.Buffer
	_ = cliout.ClipLine(&b, []byte(sanitize(s)), w)
	return b.String()
}

// boardLine paints one dashboard line: its colour (SGR) passes through,
// every other control byte shows as caret notation, and it clips to w.
// The selected line's leading space becomes a marker that needs no
// colour to read.
func boardLine(line string, selected bool, w int) string {
	marker := byte(0)
	if selected {
		marker = '>'
	}
	return markedBoardLine(line, marker, w)
}

func markedBoardLine(line string, marker byte, w int) string {
	var b bytes.Buffer
	p := []byte(line)
	for len(p) > 0 {
		if n := cliout.CSILen(p); n > 0 && p[n-1] == 'm' {
			b.Write(p[:n])
			p = p[n:]
			continue
		}
		c := p[0]
		if c < 0x20 || c == 0x7f {
			b.WriteString(visible(rune(c)))
			p = p[1:]
			continue
		}
		b.WriteByte(c)
		p = p[1:]
	}
	s := b.Bytes()
	if marker != 0 {
		if len(s) > 0 && s[0] == ' ' {
			s = append([]byte{marker}, s[1:]...)
		} else {
			s = append([]byte{marker, ' '}, s...)
		}
	}
	var out bytes.Buffer
	_ = cliout.ClipLine(&out, []byte(sanitizeC1(string(s))), w)
	return out.String()
}

// sanitizeC1 replaces C1 controls (U+0080–U+009F), which some terminals
// honour as escapes, keeping everything else byte for byte.
func sanitizeC1(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 0x80 && r < 0xa0 {
			return '�'
		}
		return r
	}, s)
}

func textWidth(s string) int {
	n := 0
	for p := []byte(s); len(p) > 0; {
		if size := cliout.CSILen(p); size > 0 {
			p = p[size:]
			continue
		}
		size, w := cliout.TextUnit(p)
		n += w
		p = p[size:]
	}
	return n
}

// paint writes a frame over the previous one in place: absolute row
// positions, erase-to-end-of-line, one synchronized-output block. No
// full-screen erase, so a refresh never flashes.
func (f frame) paint() []byte {
	var b bytes.Buffer
	b.WriteString("\x1b[?2026h\x1b[?25l")
	for i, r := range f.rows {
		fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[0m\x1b[K", i+1, r)
	}
	if f.cursor {
		fmt.Fprintf(&b, "\x1b[%d;%dH\x1b[?25h", f.curRow+1, f.curCol+1)
	}
	b.WriteString("\x1b[?2026l")
	return b.Bytes()
}

// draftWarnings explains closed targets and failed or uncertain saves
// above the editor and in the target's normal details.
func (m *model) draftWarnings(d *draft) []string {
	var out []string
	if m.answerClosed(d.key) {
		out = append(out, fmt.Sprintf("! question #%d is no longer open: saving will be refused; Ctrl-X discards this answer", d.key.question))
	}
	if m.targetClosed(d.key) {
		what := "notes"
		if d.key.purpose == "body" {
			what = "edits"
		}
		out = append(out, "! "+d.key.project+"/"+d.key.run+" no longer takes "+what+": saving will be refused; Ctrl-X discards it")
	}
	for _, l := range d.refused {
		out = append(out, "! "+l)
	}
	for _, l := range d.uncertain {
		out = append(out, "! "+l)
	}
	return out
}
