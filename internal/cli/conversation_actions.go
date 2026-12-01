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
	Project   string `json:"project"`
	Slug      string `json:"slug"`
	Body      string `json:"body"`
	Automatic string `json:"automatic"`
}

var openIdeaOperation = sharedMutation("open_idea",
	"Open an ordinary idea on an explicit request. Leave automatic unset unless requested. sdlc licenses normal automatic work and design limits it to design.",
	properties{"project": textProperty, "slug": textProperty, "body": textProperty, "automatic": enumProperty("none", "sdlc", "design")},
	[]string{"project", "slug", "body"}, func(q openIdeaRequest) (string, error) { return qualifiedTarget(q.Project, q.Slug) },
	conversationOpenIdea)

func conversationOpenIdea(ctx context.Context, root string, q openIdeaRequest, _ conversation.Action, origin *actionorigin.Origin, reconcile bool) (conversation.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return conversation.ActionResult{}, err
	}
	if strings.TrimSpace(q.Body) == "" {
		return refusedOperation(errors.New("idea body is empty")), nil
	}
	opts := run.Options{IDBase: q.Slug, Workflow: dash.IdeaWorkflow, SeedDocs: map[string]string{dash.IdeaDocID: q.Body}, Trailers: trailers.Block{Workflow: dash.IdeaWorkflow}}
	switch q.Automatic {
	case "", "none":
	case "sdlc":
		opts.PromoteTo = "sdlc"
	case "design":
		opts.PromoteTo, opts.DesignOnly = "sdlc", true
	default:
		return refusedOperation(errors.New("invalid automatic idea scope")), nil
	}
	md, found, err := runopen.FindOpenOrigin(root, q.Project, opts, origin)
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if !found {
		if reconcile {
			return interruptedJournalOperation, nil
		}
		if _, err := project.Load(root, q.Project); err != nil {
			return refusedOperation(err), nil
		}
		md, err = runopen.OpenWithOrigin(root, q.Project, opts, origin)
		if errors.Is(err, run.ErrDirtyWorkingTree) {
			return refusedOperation(err), nil
		}
		if err != nil {
			return conversation.ActionResult{}, err
		}
	}
	return conversation.ActionResult{State: "created", Reference: md.Project + "/" + md.ID, Detail: "Idea creation recorded; no agent was started."}, nil
}

type runInputRequest struct {
	Project    string `json:"project"`
	Run        string `json:"run"`
	Text       string `json:"text"`
	QuestionID string `json:"question_id,omitempty"`
}

func sharedRunInput(name, description string, answer bool) sharedOperation {
	props := properties{"project": textProperty, "run": textProperty, "text": textProperty}
	required := []string{"project", "run", "text"}
	if answer {
		props["question_id"] = textProperty
		required = append(required, "question_id")
	}
	return sharedMutation(name, description, props, required, func(q runInputRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(ctx context.Context, root string, q runInputRequest, _ conversation.Action, origin *actionorigin.Origin, reconcile bool) (conversation.ActionResult, error) {
			return conversationRunInput(ctx, root, q, origin, answer, reconcile)
		})
}

func conversationRunInput(ctx context.Context, root string, q runInputRequest, origin *actionorigin.Origin, answer, reconcile bool) (conversation.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return conversation.ActionResult{}, err
	}
	if strings.TrimSpace(q.Text) == "" {
		return refusedOperation(input.ErrEmpty), nil
	}
	var entry input.Entry
	var found bool
	var err error
	id := 0
	if answer {
		id, err = strconv.Atoi(q.QuestionID)
		if err != nil || id <= 0 || strconv.Itoa(id) != q.QuestionID {
			return refusedOperation(input.ErrStalePing), nil
		}
		entry, found, err = input.FindAnswerOrigin(root, q.Project, q.Run, id, q.Text, origin)
	} else {
		if q.QuestionID != "" {
			return refusedOperation(errors.New("a run note has no question ID")), nil
		}
		entry, found, err = input.FindNoteOrigin(root, q.Project, q.Run, q.Text, origin)
	}
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if !found {
		if reconcile {
			return interruptedJournalOperation, nil
		}
		if _, err := project.Load(root, q.Project); err != nil {
			return refusedOperation(err), nil
		}
		if answer {
			entry, err = input.AnswerWithOrigin(root, q.Project, q.Run, id, q.Text, origin)
		} else {
			entry, err = input.AddWithOrigin(root, q.Project, q.Run, q.Text, origin)
		}
		if err != nil {
			if errors.Is(err, input.ErrNotLive) || errors.Is(err, input.ErrStalePing) || errors.Is(err, input.ErrNoOpenPing) || errors.Is(err, run.ErrRunNotFound) {
				return refusedOperation(err), nil
			}
			return conversation.ActionResult{}, err
		}
	}
	state := "pending delivery"
	if entry.Delivered() {
		state = "delivered"
	}
	return conversation.ActionResult{State: state, Reference: fmt.Sprintf("%s/%s#%d", q.Project, q.Run, entry.ID)}, nil
}
