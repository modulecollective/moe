package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/journal"
)

func commandCatalog(root string) (conversation.Catalog, error) {
	var catalog conversation.Catalog
	add := func(path string, c *Command) error {
		if c.Hidden {
			return nil
		}
		if c.Run == nil {
			return fmt.Errorf("cli: %s has no CLI handler", path)
		}
		if c.CLIOnly == (len(c.Shared) != 0) {
			return fmt.Errorf("cli: %s must declare CLI-only or shared operations", path)
		}
		for _, operation := range c.Shared {
			tool := operation(root)
			if tool.Definition.Name == "" {
				tool.Definition.Name = strings.NewReplacer(" ", "_", "-", "_").Replace(path)
			}
			catalog = append(catalog, tool)
		}
		return nil
	}
	for name, cmd := range commands {
		if group, ok := groups[name]; ok {
			for leaf, sub := range group.commands {
				if err := add(name+" "+leaf, sub); err != nil {
					return nil, err
				}
			}
		} else if err := add(name, cmd); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(catalog, func(a, b conversation.Tool) int {
		return strings.Compare(a.Definition.Name, b.Definition.Name)
	})
	return catalog, catalog.Validate()
}

func mustCommandCatalog(root string) conversation.Catalog {
	catalog, err := commandCatalog(root)
	if err != nil {
		panic(err)
	}
	return catalog
}

type sharedOperation func(root string) conversation.Tool
type properties = map[string]conversation.ToolProperty

var textProperty = conversation.ToolProperty{Type: "string"}
var offsetProperty = conversation.ToolProperty{Type: "integer"}

func limitProperty(maximum int64) conversation.ToolProperty {
	return conversation.ToolProperty{Type: "integer", Minimum: 1, Maximum: maximum}
}

func enumProperty(values ...string) conversation.ToolProperty {
	return conversation.ToolProperty{Type: "string", Enum: values}
}

func sharedRead[Q, R any](name, description string, props properties, required []string,
	read func(context.Context, string, Q) (R, error),
) sharedOperation {
	return scopedRead(name, description, props, required, func(ctx context.Context, root string, _ conversation.ReadScope, q Q) (R, error) {
		return read(ctx, root, q)
	})
}

func scopedRead[Q, R any](name, description string, props properties, required []string,
	read func(context.Context, string, conversation.ReadScope, Q) (R, error),
) sharedOperation {
	return func(root string) conversation.Tool {
		return conversation.Tool{
			Definition: conversation.NewToolDefinition(name, description, props, required, false),
			Read: func(ctx context.Context, scope conversation.ReadScope, raw json.RawMessage) (any, error) {
				var q Q
				if err := decodeConversationAction(raw, &q); err != nil {
					return nil, err
				}
				return read(ctx, root, scope, q)
			},
		}
	}
}

func sharedMutation[Q any](name, description string, props properties, required []string,
	target func(Q) (string, error),
	run func(context.Context, string, Q, conversation.Action, *actionorigin.Origin, bool) (conversation.ActionResult, error),
) sharedOperation {
	return func(root string) conversation.Tool {
		handle := func(recovering bool) conversation.ActionHandler {
			return func(ctx context.Context, a conversation.Action, origin *actionorigin.Origin) (conversation.ActionResult, error) {
				var q Q
				if err := decodeConversationAction(a.Arguments, &q); err != nil {
					return refusedOperation(err), nil
				}
				ref, err := target(q)
				if err != nil {
					return refusedOperation(err), nil
				}
				if ref != a.Target {
					return refusedOperation(errors.New("action target does not match the requested identity")), nil
				}
				result, err := run(ctx, root, q, a, origin, recovering)
				// A journal target the writer cannot settle is the operator's
				// state, so chat hears a refusal rather than an error.
				var refusal *journal.Refusal
				if errors.As(err, &refusal) {
					return refusedOperation(refusal), nil
				}
				return result, err
			}
		}
		return conversation.Tool{
			Definition: conversation.NewToolDefinition(name, description, props, required, true),
			Target: func(raw json.RawMessage) (string, error) {
				var q Q
				if err := decodeConversationAction(raw, &q); err != nil {
					return "", err
				}
				return target(q)
			},
			Apply: handle(false), Recover: conversation.ActionResolver(handle(true)),
		}
	}
}

func refusedOperation(err error) conversation.ActionResult {
	return conversation.ActionResult{State: "refused", Detail: err.Error()}
}
