package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/ui"
)

func uiConversation(root, device string) *ui.ConversationIO {
	io := &ui.ConversationIO{Call: func(context.Context, ui.ConversationRequest) ui.ConversationResult {
		return ui.ConversationResult{Error: "Conversation connection unavailable"}
	}}
	live, err := conversation.LiveRoot(root)
	if err != nil {
		io.Error = err.Error()
		return io
	}
	root = live
	dir, err := repolock.EnsureDir(root)
	if err != nil {
		io.Error = err.Error()
		return io
	}
	dir = filepath.Join(dir, "ui-drafts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		io.Error = err.Error()
		return io
	}
	file := filepath.Join(dir, "moe-"+device+".json")
	body, err := os.ReadFile(file)
	if err == nil {
		if err := json.Unmarshal(body, &io.Draft); err != nil {
			io.Draft.Text = string(body)
			io.Error = "Saved draft was unreadable; stored text retained for recovery"
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		io.Error = err.Error()
	}
	io.Save = func(d ui.ConversationDraft) error {
		body, err := json.Marshal(d)
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(dir, ".draft-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err = f.Write(body); err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if err = os.Rename(f.Name(), file); err != nil {
			return err
		}
		dfile, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer dfile.Close()
		return dfile.Sync()
	}
	io.Call = func(ctx context.Context, q ui.ConversationRequest) ui.ConversationResult {
		return uiConversationCall(ctx, root, q)
	}
	return io
}

func uiConversationCall(ctx context.Context, root string, q ui.ConversationRequest) ui.ConversationResult {
	result := ui.ConversationResult{Request: q, Current: map[string]string{}}
	client := conversation.Client{Root: root}
	store := conversation.Store{Root: root}
	fail := func(err error) ui.ConversationResult { result.Error = err.Error(); return result }
	switch q.Kind {
	case "send":
		var ref conversation.Reference
		if err := client.Call(ctx, "submit", q.Send, &ref); err != nil {
			return fail(err)
		}
		result.Accepted = &ref
		return result
	case "stop":
		if err := client.Call(ctx, "cancel", conversation.TurnRequest{TurnID: q.TurnID}, nil); err != nil {
			return fail(err)
		}
		return result
	case "original":
		request := conversation.EventRequest{TurnID: q.TurnID, Sequence: q.Event, Offset: q.Offset, Limit: 64 << 10}
		var page conversation.EventPage
		if err := client.Call(ctx, "event", request, &page); err != nil {
			if !errors.Is(err, conversation.ErrUnavailable) {
				return fail(err)
			}
			var readErr error
			page, readErr = store.EventChunk(request)
			if readErr != nil {
				return fail(readErr)
			}
		}
		result.Original = &page
		return result
	case "read":
	default:
		return fail(fmt.Errorf("unknown conversation operation %q", q.Kind))
	}
	live := true
	if err := client.Call(ctx, "status", struct{}{}, &result.Status); err != nil {
		if !errors.Is(err, conversation.ErrUnavailable) {
			return fail(err)
		}
		live = false
		result.Status.State = "unavailable"
	}
	refs, err := store.Index(q.Before, 10)
	if err != nil {
		return fail(err)
	}
	result.References = refs
	cursors := map[string]uint64{}
	for id, cursor := range q.Cursors {
		if !cursor.Sealed {
			cursors[id] = cursor.After
		}
	}
	for _, ref := range refs {
		if _, ok := q.Cursors[ref.ID]; !ok {
			cursors[ref.ID] = 0
		}
	}
	// Bound each refresh, then continue from the returned cursor on the next.
	// Earlier pages are explicit; the terminal never expands the entire archive.
	for id, after := range cursors {
		request := conversation.EventsRequest{TurnID: id, After: after, Limit: 24}
		var page conversation.ViewPage
		if live {
			err = client.Call(ctx, "view", request, &page)
		} else {
			page, err = store.View(request)
		}
		if err != nil {
			return fail(err)
		}
		result.Pages = append(result.Pages, page)
	}
	var mds []*run.Metadata
	seen := map[string]bool{}
	targets := append([]string(nil), q.Targets...)
	for _, page := range result.Pages {
		for _, e := range page.Events {
			targets = append(targets, e.Reference)
		}
	}
	for _, target := range targets {
		ref := strings.Split(target, "#")[0]
		if seen[ref] {
			continue
		}
		p, r, ok := strings.Cut(ref, "/")
		if !ok || !project.ValidID(p) || !run.ValidID(r) {
			continue
		}
		seen[ref] = true
		md, err := run.Load(root, p, r)
		if err != nil {
			result.Current[ref] = "status unavailable"
			continue
		}
		mds = append(mds, md)
	}
	for key, o := range ObserveRuns(root, mds, time.Now()) {
		result.Current[key] = o.Status
		if summary := o.Summary(time.Now()); summary != "" {
			result.Current[key] += " · " + summary
		}
	}
	return result
}
