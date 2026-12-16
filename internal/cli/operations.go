package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/refusal"
)

func commandCatalog(root string) (conversation.Catalog, error) {
	var catalog conversation.Catalog
	add := func(path string, c *command) error {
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
				if refusal.Is(err) {
					return refusedOperation(err), nil
				}
				return result, err
			}
		}
		return conversation.Tool{
			Definition: conversation.NewToolDefinition(name, description, props, required, true),
			Target: func(raw json.RawMessage) (string, json.RawMessage, error) {
				var q Q
				if err := decodeConversationAction(raw, &q); err != nil {
					return "", nil, err
				}
				ref, err := target(q)
				return ref, raw, err
			},
			Apply: handle(false), Recover: conversation.ActionResolver(handle(true)),
		}
	}
}

func refusedOperation(err error) conversation.ActionResult {
	return conversation.ActionResult{State: "refused", Detail: err.Error()}
}

// runArgument is an operation's opt-in to the tools' one run grammar: a
// single `run` argument holding an exact `<project>/<run>`, whose parts
// fill the request fields the operation already decodes. The operation
// declares its other properties; runOperation adds `run` to the closed
// schema and converts every call before its read or target sees it.
type runArgument struct {
	// fields are the request fields taking the project and run parts.
	// Zero keeps the checked address whole in a request field `run`.
	fields [2]string
	// optional makes `run` a filter: omitted, the read is unfiltered.
	optional bool
	// exclusive names a declared filter `run` may not accompany.
	exclusive string
	// also names further declared arguments that, when supplied, must be
	// exact addresses too. They pass through whole.
	also []string
}

// runRef fills a request's project and run; newRunRef its project and
// slug, for an operation that creates or hands off the run it names.
var (
	runRef    = runArgument{fields: [2]string{"project", "run"}}
	newRunRef = runArgument{fields: [2]string{"project", "slug"}}
)

const runAddressDescription = "Exact run as <project>/<run>."

// parseRunAddress admits only an exact address. The CLI splitter also
// takes tokens like `@latest`; the ID checks after it refuse them.
func parseRunAddress(name, address string) (string, string, error) {
	projectID, runID, err := splitProjectRun(address)
	if err == nil {
		_, err = qualifiedTarget(projectID, runID)
	}
	if err != nil {
		return "", "", fmt.Errorf("%s must be an exact <project>/<run>, got %q", name, address)
	}
	return projectID, runID, nil
}

// operation converts public arguments to the request's fields. It refuses
// a key the address would fill, and checks every address, before any of
// them is expanded.
func (r runArgument) operation(raw json.RawMessage) (json.RawMessage, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return nil, errors.New("arguments must be an object")
	}
	value, supplied := args["run"]
	for _, field := range r.fields {
		if _, found := args[field]; !found || field == "" || field == "run" {
			continue
		}
		if field != r.exclusive {
			return nil, fmt.Errorf("%s is not an argument; run takes <project>/<run>", field)
		}
		if supplied {
			return nil, fmt.Errorf("%s and run cannot be combined; run alone is one exact <project>/<run>", field)
		}
	}
	for _, name := range r.also {
		if raw, found := args[name]; found {
			var address string
			if err := json.Unmarshal(raw, &address); err != nil {
				return nil, fmt.Errorf("%s must be an exact <project>/<run>", name)
			}
			if _, _, err := parseRunAddress(name, address); err != nil {
				return nil, err
			}
		}
	}
	if !supplied {
		if r.optional {
			return raw, nil
		}
		return nil, errors.New("missing run, an exact <project>/<run>")
	}
	var address string
	if err := json.Unmarshal(value, &address); err != nil {
		return nil, errors.New("run must be an exact <project>/<run>")
	}
	projectID, runID, err := parseRunAddress("run", address)
	if err != nil {
		return nil, err
	}
	if r.fields != [2]string{} {
		delete(args, "run")
		args[r.fields[0]], _ = json.Marshal(projectID)
		args[r.fields[1]], _ = json.Marshal(runID)
	}
	return json.Marshal(args)
}

// runOperation declares op's run argument. Its read and target receive
// the request fields; the coordinator records the target's converted
// arguments, so stored actions keep the grammar their handlers decode.
func runOperation(r runArgument, op sharedOperation) sharedOperation {
	return func(root string) conversation.Tool {
		tool := op(root)
		schema := &tool.Definition.InputSchema
		schema.Properties = maps.Clone(schema.Properties)
		description := runAddressDescription
		if r.optional {
			description = "Only this exact run, as <project>/<run>."
		}
		schema.Properties["run"] = conversation.ToolProperty{Type: "string", Description: description}
		for _, name := range r.also {
			property := schema.Properties[name]
			property.Description = strings.TrimSpace(property.Description + " " + runAddressDescription)
			schema.Properties[name] = property
		}
		if !r.optional {
			schema.Required = append([]string{"run"}, schema.Required...)
		}
		if read := tool.Read; read != nil {
			tool.Read = func(ctx context.Context, scope conversation.ReadScope, raw json.RawMessage) (any, error) {
				operation, err := r.operation(raw)
				if err != nil {
					return nil, err
				}
				return read(ctx, scope, operation)
			}
		}
		if target := tool.Target; target != nil {
			tool.Target = func(raw json.RawMessage) (string, json.RawMessage, error) {
				operation, err := r.operation(raw)
				if err != nil {
					return "", nil, err
				}
				ref, _, err := target(operation)
				return ref, operation, err
			}
		}
		return tool
	}
}
