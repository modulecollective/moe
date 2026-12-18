package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/backlog"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/trailers"
)

// The Backlog's layout (internal/backlog) is the operator's arrangement of
// the runs dash.Place puts in the Backlog: groups, subgroups, a note per
// heading and an order. These verbs read and write it. Organizing the
// Backlog never admits work: only `moe backlog docket` and the docket's
// own verbs change the docket, through the docket writer.

func init() {
	g := newCommandGroup("backlog", "the Backlog's layout — groups and order for runs off the docket")
	g.Default = "list"
	g.Register(&command{Shared: []sharedOperation{backlogListOperation}, Name: "list", Summary: "print the visible Backlog as Markdown", Run: runBacklogList})
	g.Register(&command{Shared: []sharedOperation{backlogEditOperation}, Name: "edit", Summary: "edit the Backlog's layout in $EDITOR and apply it as one write", Run: runBacklogEdit})
	g.Register(&command{Shared: []sharedOperation{backlogDocketOperation}, Name: "docket", Summary: "add a group's visible runs to the docket in one write (docket <group> [--subgroup <name>] [--before <ref>])", Run: runBacklogDocket})
	registerGroup(g)
}

// backlogShown is whether key would be a Backlog row now: an open run of a
// staged workflow that dash.Place puts in the Backlog, given whether it is
// on the docket, read fresh. A run the journal does not know, or a
// terminal one, is not shown. An owner probe or input record that cannot
// be read is uncertain, and refuses.
func backlogShown(root string, onDocket map[string]bool, key string) (bool, error) {
	p, s, err := docket.SplitRef(key)
	if err != nil {
		return false, refusal.Mark(err)
	}
	md, err := run.Load(root, p, s)
	if errors.Is(err, run.ErrRunNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if md.Status != run.StatusInProgress && md.Status != run.StatusPushed || dash.IsCapture(md.Workflow) || md.Workflow == dash.IdeaWorkflow {
		return false, nil
	}
	rank := 0
	if onDocket[key] {
		rank = 1
	}
	busy, err := runowner.Busy(root, p, s)
	if err != nil {
		return false, fmt.Errorf("%s: owner unknown: %w", key, err)
	}
	f, err := input.Load(root, p, s)
	if err != nil {
		return false, fmt.Errorf("%s: input unreadable: %w", key, err)
	}
	_, asking := f.OpenPing()
	return dash.Place(rank, busy, asking) == dash.BucketBacklog, nil
}

func docketKeys(entries []docket.Entry) map[string]bool {
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		out[e.Key()] = true
	}
	return out
}

// tidyLayout is every layout write's last step. A key new to the layout
// must name a known, open run; a saved key whose committed status is
// terminal is discarded (a close whose optional cleanup was skipped); a
// key whose status is unknown stays.
func tidyLayout(root string, before, next *backlog.Layout) error {
	had := map[string]bool{}
	if before != nil {
		for _, k := range before.Keys() {
			had[k] = true
		}
	}
	var errs []error
	next.Retain(func(key string) bool {
		p, s, err := docket.SplitRef(key)
		if err != nil {
			errs = append(errs, refusal.Mark(err))
			return true
		}
		md, err := run.Load(root, p, s)
		switch {
		case errors.Is(err, run.ErrRunNotFound):
			if !had[key] {
				errs = append(errs, refusal.Mark(fmt.Errorf("backlog: %s names no run", key)))
			}
			return true
		case err != nil:
			if !had[key] {
				errs = append(errs, err)
			}
			return true
		case md.Status == run.StatusMerged || md.Status == run.StatusClosed:
			if !had[key] {
				errs = append(errs, refusal.Mark(fmt.Errorf("backlog: %s is a %s run", key, md.Status)))
			}
			return false
		}
		return true
	})
	return errors.Join(errs...)
}

// layoutEdit is one change to the layout. cur is nil when the committed
// file does not parse (parseErr): only a whole-file replacement may then
// proceed.
type layoutEdit func(cur *backlog.Layout, parseErr error, onDocket map[string]bool) (*backlog.Layout, error)

// backlogWriteResult reports a layout write.
type backlogWriteResult struct {
	Hash    string
	Changed bool
	Commit  string
}

// backlogWrite is the one layout writer: CLI, web and conversation. Under
// one short repository lock it reads the committed backlog.md, refuses a
// stale revision, applies edit, tidies, proves the round trip and commits
// only backlog.md, when the bytes change. bound is the conversation
// origin's trailers, empty for the CLI and web; the commit carries no run
// or consent trailer.
func backlogWrite(root, expect, subject string, bound trailers.Block, edit layoutEdit) (backlogWriteResult, error) {
	var res backlogWriteResult
	err := repolock.With(root, repolock.Options{Purpose: "backlog"}, func() error {
		if _, found, err := actionorigin.Find(root, bound); err != nil || found {
			return err
		}
		d, err := backlog.ReadLocked(root)
		if err != nil {
			return err
		}
		res.Hash = d.Hash
		if expect != "" && expect != d.Hash {
			return refusal.Mark(backlog.ErrStale)
		}
		doc, err := docket.ReadLocked(root)
		if err != nil {
			return err
		}
		var cur *backlog.Layout
		if d.Err == nil {
			cur = d.Layout.Clone()
		}
		next, err := edit(cur, d.Err, docketKeys(doc.Entries))
		if err != nil {
			return err
		}
		if err := tidyLayout(root, d.Layout, next); err != nil {
			return err
		}
		out, err := next.Checked()
		if err != nil {
			return err
		}
		if string(out) == string(d.Body) {
			return nil
		}
		committed, err := journal.Commit(root, journal.Change{
			Message: subject + "\n\n" + bound.String(),
			Files:   map[string][]byte{backlog.FileName: out},
		})
		if err != nil {
			return err
		}
		res = backlogWriteResult{Hash: backlog.Hash(out), Changed: committed.Changed, Commit: committed.Commit}
		return nil
	})
	return res, err
}

// layoutRequired refuses a layout-dependent edit while the file is
// malformed: only a whole-file edit repairs it.
func layoutRequired(cur *backlog.Layout, parseErr error) error {
	if cur == nil {
		return refusal.Mark(fmt.Errorf("%w (repair it with `moe backlog edit`)", parseErr))
	}
	return nil
}

// BacklogOp is one structured change to the layout or, for docket-group
// and return, one docket write it drives. Web posts and the CLI's verbs
// build it; editBacklog applies it.
type backlogOp struct {
	Action string
	// At names the heading acted on (Group, optional Subgroup).
	At backlog.Place
	// Name and Note are a new or edited heading's name and note.
	Name, Note string
	// DropNote confirms removing a heading that has a note.
	DropNote bool
	// Ref is the run a move-run or return acts on.
	Ref string
	// To is a move's destination list or, for move-heading, To.Group is
	// a subgroup's new parent. Before is the run key (or, for headings,
	// the sibling name) to land before; "" is the end.
	To     backlog.Place
	Before string
	// Ungrouped is the digest of the Ungrouped list as displayed, the
	// expectation a move landing between unlisted rows carries.
	Ungrouped string
	// LayoutHash and DocketHash are the revisions the gesture read.
	LayoutHash, DocketHash string
	// Members is the digest of the exact visible keys under the heading a
	// docket-group admits, in reading order.
	Members string
}

// unlistedFor reads the Backlog as displayed when a move lands between
// unlisted rows, which must first be saved as root bullets in the order
// shown. It returns nil when the move needs no materialization.
func unlistedFor(root string, op backlogOp) ([]string, error) {
	if !op.To.IsRoot() || op.Before == "" {
		return nil, nil
	}
	if d := backlog.Read(root); d.Err == nil && d.Layout.Has(op.Before) {
		return nil, nil
	}
	snap, err := gatherDashSnapshot(root, time.Now(), dashFilter{})
	if err != nil {
		return nil, err
	}
	if op.Ungrouped != "" && op.Ungrouped != backlog.Digest(snap.Backlog.View.Ungrouped()) {
		return nil, refusal.Mark(backlog.ErrStale)
	}
	return snap.Backlog.View.Unlisted, nil
}

// placeRun applies a run move to l: materialize unlisted rows when needed,
// then move.
func placeRun(l *backlog.Layout, key string, to backlog.Place, before string, unlisted []string) error {
	if before != "" && !l.Has(before) {
		if !slices.Contains(unlisted, before) {
			return refusal.Mark(fmt.Errorf("backlog: %s is not in %s", before, to))
		}
		l.MaterializeUngrouped(unlisted)
	}
	return l.MoveRun(key, to, before)
}

// editBacklog applies one web or CLI layout gesture.
func editBacklog(root string, op backlogOp, bound trailers.Block) error {
	switch op.Action {
	case "docket-group":
		_, err := admitBacklogGroup(root, op, bound)
		return err
	case "return":
		return returnToBacklog(root, op, bound)
	}
	var unlisted []string
	if op.Action == "move-run" {
		var err error
		if unlisted, err = unlistedFor(root, op); err != nil {
			return err
		}
	}
	subject, edit, err := layoutOp(op, unlisted, root)
	if err != nil {
		return err
	}
	if op.LayoutHash == "" {
		return refusal.Mark(errors.New("backlog: the gesture carries no layout revision; refresh and try again"))
	}
	_, err = backlogWrite(root, op.LayoutHash, subject, bound, edit)
	return err
}

// layoutOp is a structured gesture's commit subject and edit.
func layoutOp(op backlogOp, unlisted []string, root string) (string, layoutEdit, error) {
	at := op.At.String()
	with := func(fn func(l *backlog.Layout, onDocket map[string]bool) error) layoutEdit {
		return func(cur *backlog.Layout, parseErr error, onDocket map[string]bool) (*backlog.Layout, error) {
			if err := layoutRequired(cur, parseErr); err != nil {
				return nil, err
			}
			return cur, fn(cur, onDocket)
		}
	}
	switch op.Action {
	case "new-group":
		return "Backlog: new group " + op.Name, with(func(l *backlog.Layout, _ map[string]bool) error { return l.AddGroup(op.Name, op.Note) }), nil
	case "new-subgroup":
		return "Backlog: new subgroup " + op.Name + " under " + op.At.Group, with(func(l *backlog.Layout, _ map[string]bool) error {
			return l.AddSubgroup(op.At.Group, op.Name, op.Note)
		}), nil
	case "edit-heading":
		return "Backlog: edit heading " + at, with(func(l *backlog.Layout, _ map[string]bool) error { return l.EditHeading(op.At, op.Name, op.Note) }), nil
	case "remove-heading":
		return "Backlog: remove heading " + at, with(func(l *backlog.Layout, _ map[string]bool) error { return l.RemoveHeading(op.At, op.DropNote) }), nil
	case "move-heading":
		return "Backlog: move heading " + at, with(func(l *backlog.Layout, _ map[string]bool) error { return l.MoveHeading(op.At, op.To.Group, op.Before) }), nil
	case "move-run":
		if _, _, err := docket.SplitRef(op.Ref); err != nil {
			return "", nil, refusal.Mark(err)
		}
		return "Backlog: move " + op.Ref + " to " + op.To.String(), with(func(l *backlog.Layout, onDocket map[string]bool) error {
			shown, err := backlogShown(root, onDocket, op.Ref)
			if err != nil {
				return err
			}
			if !shown {
				return refusal.Mark(fmt.Errorf("backlog: %s is not in the Backlog now", op.Ref))
			}
			return placeRun(l, op.Ref, op.To, op.Before, unlisted)
		}), nil
	}
	return "", nil, refusal.Mark(fmt.Errorf("backlog: unknown action %q", op.Action))
}

// visibleMembers is the heading's keys the Backlog would show now, in
// reading order, read fresh under the caller's lock.
func visibleMembers(root string, h *backlog.Group, onDocket map[string]bool) ([]string, error) {
	var out []string
	for _, key := range h.Keys() {
		shown, err := backlogShown(root, onDocket, key)
		if err != nil {
			return nil, err
		}
		if shown {
			out = append(out, key)
		}
	}
	return out, nil
}

// admitBacklogGroup adds a heading's visible runs to the docket as one
// contiguous slice, before op.Before or at the end, in one docket commit
// with one MoE-Docket-Added per key. Under the docket writer's lock it
// resolves the saved heading again against the current docket, run
// status, owners and questions, and refuses unless that exact sequence
// matches the digest the gesture saw. The server derives the keys.
func admitBacklogGroup(root string, op backlogOp, bound trailers.Block) ([]string, error) {
	if op.At.IsRoot() {
		return nil, refusal.Mark(fmt.Errorf("backlog: %s is not a group; docket its runs one at a time", backlog.Ungrouped))
	}
	if op.Members == "" || op.DocketHash == "" || op.LayoutHash == "" {
		return nil, refusal.Mark(errors.New("backlog: a group admission needs the docket and layout revisions and the members it saw; refresh and try again"))
	}
	var added []string
	err := repolock.With(root, repolock.Options{Purpose: "docket"}, func() error {
		if _, found, err := actionorigin.Find(root, bound); err != nil || found {
			return err
		}
		d, err := backlog.ReadLocked(root)
		if err != nil {
			return err
		}
		if d.Hash != op.LayoutHash {
			return refusal.Mark(backlog.ErrStale)
		}
		if err := layoutRequired(d.Layout, d.Err); err != nil {
			return err
		}
		h, err := d.Layout.Heading(op.At)
		if err != nil {
			return err
		}
		doc, err := docket.ReadLocked(root)
		if err != nil {
			return err
		}
		keys, err := visibleMembers(root, h, docketKeys(doc.Entries))
		if err != nil {
			return err
		}
		if backlog.Digest(keys) != op.Members {
			return refusal.Mark(fmt.Errorf("backlog: %s changed since it was shown; refresh and try again", op.At))
		}
		if len(keys) == 0 {
			return refusal.Mark(fmt.Errorf("backlog: %s has no visible runs to docket", op.At))
		}
		add := make([]docket.Entry, 0, len(keys))
		for _, k := range keys {
			p, s, _ := docket.SplitRef(k)
			add = append(add, docket.Entry{Project: p, Slug: s})
		}
		_, err = docket.UpdateLocked(root, docket.Change{
			Expect: op.DocketHash,
			Edit: func(cur []docket.Entry) ([]docket.Entry, error) {
				at := len(cur)
				if op.Before != "" {
					if at = docket.IndexOf(cur, op.Before); at < 0 {
						return nil, refusal.Mark(fmt.Errorf("docket: --before %s names no entry", op.Before))
					}
				}
				return slices.Insert(cur, at, add...), nil
			},
			Check:    checkDocketEntry(root),
			Subject:  fmt.Sprintf("Docket: add %s (%d)", op.At, len(add)),
			Trailers: bound,
		})
		if err == nil {
			added = keys
		}
		return err
	})
	return added, err
}

// returnToBacklog undockets op.Ref and gives it a chosen Backlog position
// in one docket commit carrying one MoE-Docket-Removed and, when the
// position changes, backlog.md. Under the docket writer's lock it checks
// both revisions (when the gesture carries them), that the entry is still
// there, and that the run would land in the Backlog with its rank removed.
func returnToBacklog(root string, op backlogOp, bound trailers.Block) error {
	p, s, err := docket.SplitRef(op.Ref)
	if err != nil {
		return refusal.Mark(err)
	}
	key := p + "/" + s
	unlisted, err := unlistedFor(root, op)
	if err != nil {
		return err
	}
	return repolock.With(root, repolock.Options{Purpose: "docket"}, func() error {
		if _, found, err := actionorigin.Find(root, bound); err != nil || found {
			return err
		}
		d, err := backlog.ReadLocked(root)
		if err != nil {
			return err
		}
		if op.LayoutHash != "" && d.Hash != op.LayoutHash {
			return refusal.Mark(backlog.ErrStale)
		}
		if err := layoutRequired(d.Layout, d.Err); err != nil {
			return err
		}
		doc, err := docket.ReadLocked(root)
		if err != nil {
			return err
		}
		if doc.Index(key) < 0 {
			return refusal.Mark(fmt.Errorf("docket: %s is not on the docket", key))
		}
		onDocket := docketKeys(doc.Entries)
		delete(onDocket, key)
		shown, err := backlogShown(root, onDocket, key)
		if err != nil {
			return err
		}
		if !shown {
			return refusal.Mark(fmt.Errorf("docket: %s would not land in the Backlog (it is running, asking or not open); undocket it with ×", key))
		}
		next := d.Layout.Clone()
		if err := placeRun(next, key, op.To, op.Before, unlisted); err != nil {
			return err
		}
		if err := tidyLayout(root, d.Layout, next); err != nil {
			return err
		}
		out, err := next.Checked()
		if err != nil {
			return err
		}
		var files map[string][]byte
		if string(out) != string(d.Body) {
			files = map[string][]byte{backlog.FileName: out}
		}
		_, err = docket.UpdateLocked(root, docket.Change{
			Expect:   op.DocketHash,
			Edit:     func(cur []docket.Entry) ([]docket.Entry, error) { return docketRemove(cur, key) },
			Subject:  "Docket: remove " + key + " to " + op.To.String(),
			Trailers: bound,
			Files:    files,
		})
		return err
	})
}

// backlogView is the shared read: the visible Backlog as Markdown, the
// committed layout for editing, and the revisions a mutation carries.
type backlogView struct {
	Hash     string `json:"hash"`
	Docket   string `json:"docket_hash,omitempty"`
	Error    string `json:"error,omitempty"`
	Visible  string `json:"visible"`
	Unlisted string `json:"unlisted"`
	Layout   string `json:"layout"`
}

func readBacklogView(root string) (backlogView, backlog.View, error) {
	// Which runs the Backlog shows depends on the docket: an unmigrated
	// docket.txt refuses rather than reading as an empty docket.
	if _, err := docket.Read(root); errors.Is(err, docket.ErrLegacy) {
		return backlogView{}, backlog.View{}, err
	}
	snap, err := gatherDashSnapshot(root, time.Now(), dashFilter{})
	if err != nil {
		return backlogView{}, backlog.View{}, err
	}
	d := backlog.Read(root)
	v := backlogView{Hash: snap.Backlog.Hash, Visible: snap.Backlog.View.Markdown(), Layout: string(d.Body)}
	if snap.Backlog.Err != nil {
		v.Error = snap.Backlog.Err.Error()
	}
	var unlisted strings.Builder
	for _, k := range snap.Backlog.View.Unlisted {
		unlisted.WriteString("- " + k + "\n")
	}
	v.Unlisted = unlisted.String()
	if doc, err := docket.Read(root); err == nil {
		v.Docket = doc.Hash
	}
	return v, snap.Backlog.View, nil
}

var backlogListOperation = sharedRead("", "Read the Backlog: visible is what the Board shows (unlisted runs, then saved root bullets, then each # group and ## subgroup with its > note and visible runs). layout is the saved backlog.md, including slots of runs that are docketed, running or asking; unlisted are Backlog runs with no saved slot; hash is the revision backlog_edit needs.",
	properties{}, nil, func(_ context.Context, root string, _ struct{}) (backlogView, error) {
		v, _, err := readBacklogView(root)
		return v, err
	})

type backlogEditRequest struct {
	Markdown string `json:"markdown"`
	Expect   string `json:"expect"`
}

var backlogEditOperation = sharedMutation("", "Replace the Backlog's saved layout with edited Markdown on an explicit request. Read backlog_list first and pass its hash as expect. Grammar: - <project>/<slug> bullets, # group and ## subgroup headings, one > note line directly under a heading. Leaving a saved run out releases its position. Changes no docket membership and starts nothing.",
	properties{"markdown": textProperty, "expect": textProperty}, []string{"markdown", "expect"},
	func(backlogEditRequest) (string, error) { return "backlog", nil },
	func(_ context.Context, root string, q backlogEditRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		bound, err := origin.Bind(struct {
			Kind   string
			Target backlogEditRequest
		}{"backlog-edit", q})
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if origin != nil {
			bound.ConversationTarget = "backlog-edit/" + a.Target
		}
		if recovering {
			return recoverOrigin(root, "backlog", bound, a.Target)
		}
		if _, err := writeBacklogMarkdown(root, q.Expect, q.Markdown, bound); err != nil {
			return conversation.ActionResult{}, err
		}
		return conversation.ActionResult{State: "recorded", Reference: a.Target, Detail: "Backlog layout updated; nothing was docketed or started."}, nil
	})

// recoverOrigin answers a recovering conversation action from its receipt.
func recoverOrigin(root, purpose string, bound trailers.Block, target string) (conversation.ActionResult, error) {
	var found bool
	err := repolock.With(root, repolock.Options{Purpose: purpose}, func() error {
		var err error
		_, found, err = actionorigin.Find(root, bound)
		return err
	})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if !found {
		return interruptedJournalOperation, nil
	}
	return conversation.ActionResult{State: "recorded", Reference: target}, nil
}

// writeBacklogMarkdown replaces the layout with an edited buffer, comments
// stripped, checked against expect.
func writeBacklogMarkdown(root, expect, body string, bound trailers.Block) (backlogWriteResult, error) {
	if expect == "" {
		return backlogWriteResult{}, refusal.Mark(errors.New("backlog: expect the hash backlog list read"))
	}
	next, err := backlog.Parse([]byte(docket.StripEditorComments(body)))
	if err != nil {
		return backlogWriteResult{}, err
	}
	return backlogWrite(root, expect, "Backlog: edit", bound, func(*backlog.Layout, error, map[string]bool) (*backlog.Layout, error) {
		return next, nil
	})
}

type backlogDocketRequest struct {
	Group    string `json:"group"`
	Subgroup string `json:"subgroup,omitempty"`
	Before   string `json:"before,omitempty"`
}

var backlogDocketOperation = sharedMutation("", "Add the visible runs under one Backlog group (or one subgroup) to the docket in reading order, as one write, on an explicit request: before places them ahead of that docket entry, else at the end. Only runs the Backlog shows now are added; starts nothing.",
	properties{"group": textProperty, "subgroup": textProperty, "before": {Type: "string", Description: runAddressDescription}}, []string{"group"},
	func(q backlogDocketRequest) (string, error) {
		if strings.TrimSpace(q.Group) == "" {
			return "", errors.New("group is required")
		}
		if q.Before != "" {
			if _, _, err := parseRunAddress("before", q.Before); err != nil {
				return "", err
			}
		}
		return "backlog-group/" + backlog.Place{Group: q.Group, Subgroup: q.Subgroup}.String(), nil
	},
	func(_ context.Context, root string, q backlogDocketRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		bound, err := origin.Bind(struct {
			Kind   string
			Target backlogDocketRequest
		}{"backlog-docket", q})
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if origin != nil {
			bound.ConversationTarget = "backlog-docket/" + a.Target
		}
		if recovering {
			return recoverOrigin(root, "docket", bound, a.Target)
		}
		added, err := docketBacklogGroup(root, q, bound)
		if err != nil {
			return conversation.ActionResult{}, err
		}
		return conversation.ActionResult{State: "recorded", Reference: a.Target, Detail: fmt.Sprintf("Docketed %s; nothing was started.", strings.Join(added, ", "))}, nil
	})

// docketBacklogGroup is the CLI's and conversation's admission: the
// snapshot at invocation is what the operator saw.
func docketBacklogGroup(root string, q backlogDocketRequest, bound trailers.Block) ([]string, error) {
	at := backlog.Place{Group: strings.TrimSpace(q.Group), Subgroup: strings.TrimSpace(q.Subgroup)}
	if at.IsRoot() {
		return nil, refusal.Mark(fmt.Errorf("backlog: %s is not a group; docket its runs one at a time", backlog.Ungrouped))
	}
	snap, err := gatherDashSnapshot(root, time.Now(), dashFilter{})
	if err != nil {
		return nil, err
	}
	if snap.Backlog.Err != nil {
		return nil, refusal.Mark(fmt.Errorf("%w (repair it with `moe backlog edit`)", snap.Backlog.Err))
	}
	h, ok := snap.Backlog.View.Heading(at)
	if !ok {
		return nil, refusal.Mark(fmt.Errorf("backlog: no heading %s", at))
	}
	doc, err := docket.Read(root)
	if err != nil {
		return nil, err
	}
	return admitBacklogGroup(root, backlogOp{
		At: at, Before: strings.TrimSpace(q.Before), LayoutHash: snap.Backlog.Hash, DocketHash: doc.Hash,
		Members: backlog.Digest(h.Keys()),
	}, bound)
}

func runBacklogList(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		moePrintln(stderr, "usage: moe backlog [list]")
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	v, _, err := readBacklogView(root)
	if err != nil {
		moePrintf(stderr, "backlog: %v\n", err)
		return 1
	}
	if v.Error != "" {
		moePrintf(stderr, "%s — showing recency order; repair it with `moe backlog edit`\n", v.Error)
	}
	if strings.TrimSpace(v.Visible) == "" {
		moePrintln(stdout, "(the Backlog is empty)")
		return 0
	}
	moePrint(stdout, v.Visible)
	return 0
}

const backlogEditStub = `// The Backlog's layout: - <project>/<slug> bullets, # groups, ## subgroups,
// and one optional > note line directly under a heading.
// Runs with no saved position come first, as the Board shows them; save
// to keep them where you leave them. Removing a bullet releases its
// position. Lines starting with // are dropped before the layout is written.
`

// backlogEditBuffer is what `moe backlog edit` opens: the stub, the
// Backlog's unlisted rows, then the saved layout as committed (malformed
// text included, so it can be repaired).
func backlogEditBuffer(unlisted string, body []byte) string {
	var b strings.Builder
	b.WriteString(backlogEditStub)
	b.WriteString("\n")
	b.WriteString(unlisted)
	if unlisted != "" && len(body) > 0 {
		b.WriteString("\n")
	}
	b.Write(body)
	return b.String()
}

func runBacklogEdit(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		moePrintln(stderr, "usage: moe backlog edit")
		return 2
	}
	if os.Getenv("VISUAL") == "" && os.Getenv("EDITOR") == "" {
		moePrintln(stderr, "backlog edit: set $EDITOR or $VISUAL")
		return 1
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	v, _, err := readBacklogView(root)
	if err != nil {
		moePrintf(stderr, "backlog edit: %v\n", err)
		return 1
	}
	if v.Error != "" {
		moePrintf(stderr, "backlog edit: %s — opening it for repair\n", v.Error)
	}
	opened := backlogEditBuffer(v.Unlisted, []byte(v.Layout))
	body, tmp, code := captureEditorBody("moe-backlog-", opened, stderr)
	if code != 0 {
		if tmp != "" {
			moePrintf(stderr, "backlog edit: your edit is kept at %s\n", tmp)
		}
		return code
	}
	if body == opened {
		_ = os.RemoveAll(filepath.Dir(tmp))
		moePrintln(stdout, "backlog: unchanged")
		return 0
	}
	if _, err := writeBacklogMarkdown(root, v.Hash, body, trailers.Block{}); err != nil {
		moePrintf(stderr, "backlog edit: %v\n", err)
		moePrintf(stderr, "backlog edit: nothing written; your edit is kept at %s\n", tmp)
		return 1
	}
	_ = os.RemoveAll(filepath.Dir(tmp))
	moePrintln(stdout, "backlog: written")
	return 0
}

func runBacklogDocket(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backlog docket", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sub := fs.String("subgroup", "", "admit only this subgroup of the group")
	before := fs.String("before", "", "place the runs ahead of this docket entry")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe backlog docket <group> [--subgroup <name>] [--before <project>/<slug>]")
		moePrintln(stderr, "")
		moePrintln(stderr, "Adds the runs the Backlog shows under a group (subgroups included), or")
		moePrintln(stderr, "under one subgroup, to the docket in reading order, in one write.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	if *before != "" {
		if _, _, err := docket.SplitRef(*before); err != nil {
			moePrintf(stderr, "backlog docket: --before: %v\n", err)
			return 2
		}
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	added, err := docketBacklogGroup(root, backlogDocketRequest{Group: fs.Arg(0), Subgroup: *sub, Before: *before}, trailers.Block{})
	if err != nil {
		moePrintf(stderr, "backlog docket: %v\n", err)
		return 1
	}
	moePrintf(stdout, "docket: added %s\n", strings.Join(added, ", "))
	return 0
}
