package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers"
)

func conversationActions(root string) (map[string]conversation.ActionHandler, map[string]conversation.ActionResolver) {
	actions := map[string]conversation.ActionHandler{}
	resolvers := map[string]conversation.ActionResolver{}
	for _, name := range []string{"open_idea", "note_run", "answer_run"} {
		actions[name] = func(ctx context.Context, action conversation.Action, origin *actionorigin.Origin) (conversation.ActionResult, error) {
			return conversationJournalAction(ctx, root, action, origin, false)
		}
		resolvers[name] = func(ctx context.Context, action conversation.Action, origin *actionorigin.Origin) (conversation.ActionResult, error) {
			return conversationJournalAction(ctx, root, action, origin, true)
		}
	}
	actions["start_run"] = func(ctx context.Context, action conversation.Action, origin *actionorigin.Origin) (conversation.ActionResult, error) {
		return conversationStartRun(ctx, root, action, origin, false)
	}
	resolvers["start_run"] = func(ctx context.Context, action conversation.Action, origin *actionorigin.Origin) (conversation.ActionResult, error) {
		return conversationStartRun(ctx, root, action, origin, true)
	}
	return actions, resolvers
}

func decodeConversationAction(raw json.RawMessage, target any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("expected one action argument object")
	}
	return nil
}

func conversationTarget(action conversation.Action, projectID, slug string) error {
	if !project.ValidID(projectID) || !run.ValidID(slug) || action.Target != projectID+"/"+slug {
		return errors.New("conversation: exact valid project and run/idea identity required")
	}
	return nil
}

func conversationJournalAction(ctx context.Context, root string, action conversation.Action, origin *actionorigin.Origin, reconcile bool) (conversation.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return conversation.ActionResult{}, err
	}
	refused := func(err error) (conversation.ActionResult, error) {
		return conversation.ActionResult{State: "refused", Detail: err.Error()}, nil
	}
	absent := conversation.ActionResult{State: "interrupted before effect", Detail: "No matching ordinary journal receipt; no mutation was replayed."}
	switch action.Kind {
	case "open_idea":
		var q struct {
			Project   string `json:"project"`
			Slug      string `json:"slug"`
			Body      string `json:"body"`
			Automatic string `json:"automatic"`
		}
		if err := decodeConversationAction(action.Arguments, &q); err != nil {
			return refused(err)
		}
		if err := conversationTarget(action, q.Project, q.Slug); err != nil {
			return refused(err)
		}
		if strings.TrimSpace(q.Body) == "" {
			return refused(errors.New("idea body is empty"))
		}
		opts := run.Options{IDBase: q.Slug, Workflow: dash.IdeaWorkflow, SeedDocs: map[string]string{dash.IdeaDocID: q.Body}, Trailers: trailers.Block{Workflow: dash.IdeaWorkflow}}
		switch q.Automatic {
		case "", "none":
		case "sdlc":
			opts.PromoteTo = "sdlc"
		case "design":
			opts.PromoteTo, opts.DesignOnly = "sdlc", true
		default:
			return refused(errors.New("invalid automatic idea scope"))
		}
		md, found, err := runopen.FindOpenOrigin(root, q.Project, opts, origin)
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if !found {
			if reconcile {
				return absent, nil
			}
			if _, err := project.Load(root, q.Project); err != nil {
				return refused(err)
			}
			md, err = runopen.OpenWithOrigin(root, q.Project, opts, origin)
			if err != nil {
				return conversation.ActionResult{}, err
			}
		}
		return conversation.ActionResult{State: "created", Reference: md.Project + "/" + md.ID, Detail: "Idea creation recorded; no agent was started."}, nil
	case "note_run", "answer_run":
		var q struct {
			Project    string `json:"project"`
			Run        string `json:"run"`
			Text       string `json:"text"`
			QuestionID string `json:"question_id,omitempty"`
		}
		if err := decodeConversationAction(action.Arguments, &q); err != nil {
			return refused(err)
		}
		if err := conversationTarget(action, q.Project, q.Run); err != nil {
			return refused(err)
		}
		if strings.TrimSpace(q.Text) == "" {
			return refused(input.ErrEmpty)
		}
		var entry input.Entry
		var found bool
		var err error
		id := 0
		if action.Kind == "answer_run" {
			id, err = strconv.Atoi(q.QuestionID)
			if err != nil || id <= 0 || strconv.Itoa(id) != q.QuestionID {
				return refused(input.ErrStalePing)
			}
			entry, found, err = input.FindAnswerOrigin(root, q.Project, q.Run, id, q.Text, origin)
		} else {
			if q.QuestionID != "" {
				return refused(errors.New("a run note has no question ID"))
			}
			entry, found, err = input.FindNoteOrigin(root, q.Project, q.Run, q.Text, origin)
		}
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if !found {
			if reconcile {
				return absent, nil
			}
			if _, err := project.Load(root, q.Project); err != nil {
				return refused(err)
			}
			if action.Kind == "answer_run" {
				entry, err = input.AnswerWithOrigin(root, q.Project, q.Run, id, q.Text, origin)
			} else {
				entry, err = input.AddWithOrigin(root, q.Project, q.Run, q.Text, origin)
			}
			if err != nil {
				if errors.Is(err, input.ErrNotLive) || errors.Is(err, input.ErrStalePing) || errors.Is(err, input.ErrNoOpenPing) || errors.Is(err, run.ErrRunNotFound) {
					return refused(err)
				}
				return conversation.ActionResult{}, err
			}
		}
		state := "pending delivery"
		if entry.Delivered() {
			state = "delivered"
		}
		return conversation.ActionResult{State: state, Reference: fmt.Sprintf("%s/%s#%d", q.Project, q.Run, entry.ID)}, nil
	default:
		return conversation.ActionResult{}, errors.New("conversation: unsupported journal action")
	}
}
