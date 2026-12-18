package serve

import "strconv"

// runCardVM is one run as a card: the shared "runcard" partial every full
// run listing renders (the Board's Docket, Backlog and Closed, a project
// hub's run sections, Search and an intent's Work). The card leads with
// the linked project/slug, its Copy and actions and any Docket PR, with
// the age at the far edge; the note and a compact status line follow.
// Pos is a Docket rank (or a dash for an unranked run); Undocket puts the
// × after the card's body.
type runCardVM struct {
	Name, URL string
	// Class names the card's place on the Board (docket-other, docket-row,
	// bl-row), which board.css and docket.js select on.
	Class string
	// Row is the run's board row: note, status parts and age. Nil for a
	// docket entry the board has no row for.
	Row *dashRowVM
	// Copy puts the slug's copy button on pages that load copy.js.
	Copy bool
	PR   *prLink
	// Pos and PosTitle are the Docket's rank column.
	Pos, PosTitle string
	// ID is the card's element id: a Backlog card's (rowID), which a
	// committed move lands on.
	ID string
	// Drag makes the card a drag source; Add is the ref a drop on the
	// Docket adds (data-docket-add), BlRef a Backlog card's ref, Ref a
	// ranked entry's, and Returnable an entry that can be dropped back
	// into the Backlog.
	Drag            bool
	Add, BlRef, Ref string
	Returnable      bool
	// Menu shows the card's ⋯ actions (Move to…, Add to Docket); only the
	// Board offers them.
	Menu bool
	// Undocket puts the × that removes a ranked entry, posting against
	// the docket revision Hash.
	Undocket bool
	Hash     string
	// HeadingBreak is a hub Backlog card's group label, shown above it.
	HeadingBreak string
}

// runCard is a run listing's card for row: linked, with its note and
// status line, and nothing to act on.
func runCard(r dashRowVM) runCardVM {
	return runCardVM{Name: r.Project + "/" + r.Run, URL: r.URL, Row: &r, Copy: r.Copy, HeadingBreak: r.HeadingBreak}
}

// Other is an unranked Docket card: a running or asking run off the
// docket, which a drag or Add to Docket ranks.
func (c runCardVM) Other() runCardVM {
	c.Class, c.Copy, c.PR = "docket-other", true, c.Row.PR
	c.Pos, c.PosTitle = "–", "Not on the docket: drag it onto the list, or use ⋯ Add to Docket"
	if c.Row.DocketHash != "" {
		c.Drag, c.Add, c.Menu = true, c.Name, true
	}
	return c
}

// InBacklog is a Board Backlog card. editable is the layout revision a
// move carries; empty, the card neither moves nor offers Move to….
func (c runCardVM) InBacklog(editable string) runCardVM {
	c.Class, c.ID, c.BlRef = "bl-row", rowID(c.Name), c.Name
	if c.Row.DocketHash != "" {
		c.Add = c.Name
	}
	c.Drag = editable != "" || c.Add != ""
	c.Menu = c.Drag
	return c
}

// rankCard is a ranked Docket entry's card, its × posting against hash.
func rankCard(e docketEntryVM, hash string) runCardVM {
	c := runCardVM{Class: "docket-row", Name: e.Ref, URL: e.URL, Row: e.Row, Copy: true, Pos: strconv.Itoa(e.Pos), Drag: true, Ref: e.Ref, Returnable: e.Returnable, Undocket: true, Hash: hash}
	if e.Row != nil {
		c.PR = e.Row.PR
	}
	return c
}

// HasLine reports whether the card's status line prints anything: a dot
// or word, who runs it, a badge or a stage. The age sits in the card's
// head instead.
func (p statusPartsVM) HasLine() bool {
	return p.Status != (statusVM{}) || p.Who != "" || p.Blocked || len(p.Marks) > 0 || p.Stage != ""
}
