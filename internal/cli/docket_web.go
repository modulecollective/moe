package cli

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/modulecollective/moe/internal/backlog"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
)

// readServeDocket is the board's Docket section. It walks without PR
// evidence — a page render does not call GitHub — so a pushed head reads
// as waiting for merge, and then takes the heartbeat's last verdict on it
// (refinePushedHead).
func readServeDocket(root string) (serve.DocketView, error) {
	doc, err := docket.Read(root)
	if err != nil {
		return serve.DocketView{}, err
	}
	sc, ok := newBoardScan(root)
	if !ok {
		return serve.DocketView{}, errors.New("could not read the board")
	}
	w := walkDocket(sc, doc.Entries, nil)
	prs := freshPRStates(root, sc.idx, time.Now())
	out := serve.DocketView{Hash: doc.Hash}
	others := docketKeys(doc.Entries)
	for _, it := range w.Items {
		key := it.Entry.Key()
		delete(others, key)
		returnable, err := backlogShown(root, others, key)
		others[key] = true
		if it.Repair && it.State == docketWaiting {
			it = refinePushedHead(it, prs)
		}
		out.Entries = append(out.Entries, serve.DocketEntryView{
			Ref: it.Entry.Key(), State: it.State, Reason: it.Reason, Wait: it.Wait,
			// For pushed runs the journal's pre-claim retry is the evidence
			// available to the Board, which walks without live PR checks.
			ShowQuotaWait: it.State == docketWaiting && (it.Wait == waitQuota || it.Repair),
			Returnable:    returnable && err == nil,
		})
	}
	return out, nil
}

// refinePushedHead reads a pushed head through the heartbeat's last fresh
// tick: held with the tick walk's reason when it published a Hold, else
// waiting on what its CI verdict says. With no fresh state the head stays
// waiting for merge, the honest reading of a pushed run nobody is
// watching. The verdict lags at most one tick.
func refinePushedHead(it docketItem, prs map[string]serve.PRState) docketItem {
	st, ok := prs[it.Entry.Key()]
	switch {
	case !ok:
	case st.Hold != "":
		it.State, it.Wait, it.Reason = docketHeld, "", st.Hold
	case st.CI == serve.PRCIPending:
		it.Wait, it.Reason = waitCI, "is pushed; awaits CI on "+st.PR
	case st.CI == serve.PRCIFailed:
		it.Wait, it.Reason = waitCIRepair, "is pushed; CI failed on "+st.PR+"; a CI repair follows"
	}
	return it
}

// editServeDocket applies one web post as one docket write, checked against
// the hash the page was rendered with.
func editServeDocket(root, expect string, op serve.DocketOp) error {
	p, s, err := docket.SplitRef(op.Ref)
	if err != nil {
		return refusal.Mark(err)
	}
	key := p + "/" + s
	edit, subject, err := docketWebEdit(op, docket.Entry{Project: p, Slug: s})
	if err != nil {
		return err
	}
	_, err = docketWrite(root, expect, subject, trailers.Block{}, func(cur []docket.Entry) ([]docket.Entry, error) {
		if op.Action != "add" && docket.IndexOf(cur, key) < 0 {
			return nil, refusal.Mark(fmt.Errorf("docket: %s is not on the docket", key))
		}
		return edit(cur)
	})
	return err
}

// docketWebEdit is the edit and the commit subject for one web post.
func docketWebEdit(op serve.DocketOp, e docket.Entry) (func([]docket.Entry) ([]docket.Entry, error), string, error) {
	key := e.Key()
	switch op.Action {
	case "add":
		return func(cur []docket.Entry) ([]docket.Entry, error) { return docketPlace(cur, e, op.Before) }, "Docket: add " + e.String(), nil
	case "rm":
		return func(cur []docket.Entry) ([]docket.Entry, error) { return docketRemove(cur, key) }, "Docket: remove " + key, nil
	case "move":
		return func(cur []docket.Entry) ([]docket.Entry, error) {
			i := docket.IndexOf(cur, key)
			moved := cur[i]
			if op.Before == "" {
				return append(slices.Delete(cur, i, i+1), moved), nil
			}
			return docketPlace(cur, moved, op.Before)
		}, "Docket: move " + key, nil
	}
	return nil, "", refusal.Mark(fmt.Errorf("docket: unknown action %q", op.Action))
}

// serveBacklogLayout joins the saved layout to a board gather's rows, for
// the Board's Backlog section.
func serveBacklogLayout(root string, rows []dash.Row) serve.BacklogLayout {
	snap := arrangeBacklog(slices.Clone(rows), backlog.Read(root))
	out := serve.BacklogLayout{Hash: snap.Hash, View: snap.View}
	if snap.Err != nil {
		out.Error = snap.Err.Error()
	}
	return out
}

// editServeBacklog applies one web post to the Backlog. The Board's forms
// carry every revision the gesture read, so a post missing one is refused
// here, where the CLI's lenient defaults would otherwise proceed unchecked:
// the layout revision on every post, the docket revision on a return
// (admissions check theirs in admitBacklogGroup), and the Ungrouped digest
// on any post that places a run.
func editServeBacklog(root string, op serve.BacklogOp) error {
	missing := ""
	switch {
	case op.Layout == "":
		missing = "layout revision"
	case op.Action == "return" && op.Docket == "":
		missing = "docket revision"
	case (op.Action == "move-run" || op.Action == "return") && op.Ungrouped == "":
		missing = "Ungrouped order"
	}
	if missing != "" {
		return refusal.Mark(fmt.Errorf("backlog: the gesture carries no %s; refresh and try again", missing))
	}
	return editBacklog(root, backlogOp{
		Action: op.Action,
		At:     backlog.Place{Group: op.Group, Subgroup: op.Subgroup},
		Name:   op.Name, Note: op.Note, DropNote: op.DropNote,
		Ref:    op.Ref,
		To:     backlog.Place{Group: op.ToGroup, Subgroup: op.ToSubgroup},
		Before: op.Before, Ungrouped: op.Ungrouped,
		LayoutHash: op.Layout, DocketHash: op.Docket, Members: op.Members,
	}, trailers.Block{})
}
