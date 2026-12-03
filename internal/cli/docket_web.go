package cli

import (
	"errors"
	"fmt"
	"slices"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
)

// readServeDocket is the board's Docket section. It walks without PR
// evidence — a page render does not call GitHub — so a pushed entry reads
// as awaiting merge.
func readServeDocket(root string) (serve.DocketView, error) {
	doc, err := docket.Read(root)
	if err != nil {
		return serve.DocketView{}, err
	}
	sc, ok := newBoardScan(root)
	if !ok {
		return serve.DocketView{}, errors.New("could not read the board")
	}
	v := docketViewOf(doc, walkDocket(sc, doc.Entries, nil))
	out := serve.DocketView{Hash: v.Hash, Summary: v.Summary}
	for _, e := range v.Entries {
		out.Entries = append(out.Entries, serve.DocketEntryView{Ref: e.Ref, To: e.To, Blocks: e.Blocks, State: e.State, Reason: e.Reason})
	}
	return out, nil
}

// editServeDocket applies one web post as one docket write, checked against
// the hash the page was rendered with.
func editServeDocket(root, expect string, op serve.DocketOp) error {
	p, s, err := docket.SplitRef(op.Ref)
	if err != nil {
		return refusal.Mark(err)
	}
	key := p + "/" + s
	edit, subject, err := docketWebEdit(op, docket.Entry{Project: p, Slug: s, To: op.To, Blocks: op.Blocks})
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
		return func(cur []docket.Entry) ([]docket.Entry, error) { return docketPlace(cur, e, "") }, "Docket: add " + e.String(), nil
	case "rm":
		return func(cur []docket.Entry) ([]docket.Entry, error) { return docketRemove(cur, key) }, "Docket: remove " + key, nil
	case "up", "down":
		return func(cur []docket.Entry) ([]docket.Entry, error) {
			i := docket.IndexOf(cur, key)
			j := i - 1
			if op.Action == "down" {
				j = i + 1
			}
			if j < 0 || j >= len(cur) {
				return nil, refusal.Mark(fmt.Errorf("docket: %s is already %s", key, map[string]string{"up": "first", "down": "last"}[op.Action]))
			}
			cur[i], cur[j] = cur[j], cur[i]
			return cur, nil
		}, "Docket: move " + key + " " + op.Action, nil
	case "move":
		return func(cur []docket.Entry) ([]docket.Entry, error) {
			i := docket.IndexOf(cur, key)
			moved := cur[i]
			if op.Before == "" {
				return append(slices.Delete(cur, i, i+1), moved), nil
			}
			return docketPlace(cur, moved, op.Before)
		}, "Docket: move " + key, nil
	case "set":
		return func(cur []docket.Entry) ([]docket.Entry, error) {
			i := docket.IndexOf(cur, key)
			cur[i].To, cur[i].Blocks = e.To, e.Blocks
			return cur, nil
		}, "Docket: set " + e.String(), nil
	}
	return nil, "", refusal.Mark(fmt.Errorf("docket: unknown action %q", op.Action))
}
