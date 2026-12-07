package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers"
)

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

func qualifiedTarget(projectID, slug string) (string, error) {
	if !project.ValidID(projectID) || !run.ValidID(slug) {
		return "", errors.New("exact valid project and run identity required")
	}
	return projectID + "/" + slug, nil
}

var interruptedJournalOperation = conversation.ActionResult{
	State: "interrupted before effect", Detail: "No matching ordinary journal receipt; no mutation was replayed.",
}

type openIdeaRequest struct {
	Project string `json:"project"`
	Slug    string `json:"slug"`
	Body    string `json:"body"`
}

var openIdeaOperation = sharedMutation("open_idea",
	"Open an ordinary idea on an explicit request. An idea starts nothing; docket_add puts it in the machine's order.",
	properties{"project": textProperty, "slug": textProperty, "body": textProperty},
	[]string{"project", "slug", "body"}, func(q openIdeaRequest) (string, error) { return qualifiedTarget(q.Project, q.Slug) },
	conversationOpenIdea)

func conversationOpenIdea(ctx context.Context, root string, q openIdeaRequest, _ conversation.Action, origin *actionorigin.Origin, reconcile bool) (conversation.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return conversation.ActionResult{}, err
	}
	if strings.TrimSpace(q.Body) == "" {
		return conversation.ActionResult{}, refusal.Mark(errors.New("idea body is empty"))
	}
	opts := run.Options{IDBase: q.Slug, Workflow: dash.IdeaWorkflow, SeedDocs: map[string]string{dash.IdeaDocID: q.Body}, Trailers: trailers.Block{Workflow: dash.IdeaWorkflow}}
	md, found, err := runopen.FindOpenOrigin(root, q.Project, opts, origin)
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if !found {
		if reconcile {
			return interruptedJournalOperation, nil
		}
		if _, err := project.LoadTarget(root, q.Project); err != nil {
			return conversation.ActionResult{}, err
		}
		md, err = runopen.OpenWithOrigin(root, q.Project, opts, origin)
		if err != nil {
			return conversation.ActionResult{}, err
		}
	}
	return conversation.ActionResult{State: "created", Reference: md.Project + "/" + md.ID, Detail: "Idea creation recorded; no agent was started."}, nil
}

type runInputRequest struct {
	Project string `json:"project"`
	Run     string `json:"run"`
	Text    string `json:"text"`
	// At makes the note a held comment on canvas or code lines, in
	// `--at`'s grammar.
	At string `json:"at,omitempty"`
}

// sharedRunInput is the conversation's note on a run, which answers its
// open question when it has one: the same rule as `moe input add`, and
// like it a held canvas comment when At is set.
func sharedRunInput(name, description string) sharedOperation {
	props := properties{"project": textProperty, "run": textProperty, "text": textProperty, "at": textProperty}
	return sharedMutation(name, description, props, []string{"project", "run", "text"}, func(q runInputRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(ctx context.Context, root string, q runInputRequest, _ conversation.Action, origin *actionorigin.Origin, reconcile bool) (conversation.ActionResult, error) {
			return conversationRunInput(ctx, root, q, origin, reconcile)
		})
}

func conversationRunInput(ctx context.Context, root string, q runInputRequest, origin *actionorigin.Origin, reconcile bool) (conversation.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return conversation.ActionResult{}, err
	}
	if strings.TrimSpace(q.Text) == "" {
		return conversation.ActionResult{}, refusal.Mark(input.ErrEmpty)
	}
	var at *input.At
	if q.At != "" {
		parsed, err := canvasCommentAt(root, q.Project, q.Run, q.At)
		if err != nil {
			return conversation.ActionResult{}, err
		}
		at = parsed
	}
	entry, found, err := input.FindNoteOrigin(root, q.Project, q.Run, q.Text, origin, at)
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if !found {
		if reconcile {
			return interruptedJournalOperation, nil
		}
		if _, err := project.LoadTarget(root, q.Project); err != nil {
			return conversation.ActionResult{}, err
		}
		if entry, err = input.AddWithOrigin(root, q.Project, q.Run, q.Text, origin, at); err != nil {
			return conversation.ActionResult{}, err
		}
	}
	state := "pending delivery"
	switch {
	case entry.Delivered():
		state = "delivered"
	case entry.Held:
		state = "held; send_comments sends it"
		if at != nil && at.PinErr != nil {
			state += fmt.Sprintf("; the diff it was made on is not pinned (%v), its stored hunk keeps the context", at.PinErr)
		}
	case entry.Withdrawn:
		state = "withdrawn"
	}
	return conversation.ActionResult{State: state, Reference: fmt.Sprintf("%s/%s#%d", q.Project, q.Run, entry.ID)}, nil
}
