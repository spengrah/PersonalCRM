package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
)

const (
	batchName     = "batch"
	maxOperations = 50
)

const batchDescription = "Apply several writes in one call, all or nothing. Use it when one job writes to many named targets, such as the same change for ten contacts; for one or two writes, call the tools directly. " +
	"Each operation names a write tool you can call and that tool's arguments, without intent and request_id, which the batch supplies. " +
	"Operations run in order, and each sees what earlier ones wrote, but none can refer to a row an earlier one creates. " +
	"If any operation fails, nothing is applied and the error names its index. Results come back in operation order."

type batchInput struct {
	WriteCall
	Operations []batchOperation `json:"operations" jsonschema:"The writes, 1 to 50, run in order."`
}

type batchOperation struct {
	Tool      string          `json:"tool" jsonschema:"The write tool's name as this server lists it, without any prefix your client adds: log_interaction, not mcp__crm__log_interaction. Any write tool you can call except batch, send_feedback, revert_call and mark_all_cards_sent."`
	Arguments json.RawMessage `json:"arguments" jsonschema:"That tool's arguments as a JSON object, without intent and request_id."`
}

type batchResult struct {
	Results []json.RawMessage `json:"results"`
}

// batchableFor lists, sorted and comma-separated, the tools a batch from the
// caller may hold, so a refused operation names what it may name instead.
func batchableFor(operations map[string]Tool, caller Caller) string {
	var names []string
	for name, t := range operations {
		if t.policy.admits(caller.Permissions) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// served is the registry NewHandler serves and Declarations declares: the
// given tools, and batch when any of them is batchable. batch's policy admits
// a caller holding the permission of any tool a batch may hold.
func served(tools []Tool) []Tool {
	operations := map[string]Tool{}
	var anyOf []Permission
	for _, t := range tools {
		if !t.batchable() {
			continue
		}
		operations[t.name] = t
		if p := t.policy.permissions[0]; !slices.Contains(anyOf, p) {
			anyOf = append(anyOf, p)
		}
	}
	if len(anyOf) == 0 {
		return tools
	}
	slices.SortFunc(anyOf, func(a, b Permission) int {
		return slices.Index(permissions, a) - slices.Index(permissions, b)
	})
	return append(slices.Clone(tools), newBatch(operations, Policy{kind: requiresAnyOf, permissions: anyOf}))
}

// newBatch builds batch over the tools a batch may hold, through newWrite as
// every write tool is built.
func newBatch(operations map[string]Tool, policy Policy) Tool {
	// batch's own schema admits any arguments value: each operation's tool's
	// schema checks its arguments after every operation's tool is checked.
	operation, err := jsonschema.For[batchOperation](&jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[json.RawMessage](): {}},
	})
	if err != nil {
		panic(fmt.Sprintf("mcp: batch operation schema: %v", err))
	}
	b := newWrite(batchName, batchDescription, policy, true, map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[[]batchOperation](): {
			Type:     "array",
			Items:    operation,
			MinItems: jsonschema.Ptr(1),
			MaxItems: jsonschema.Ptr(maxOperations),
		},
	}, func(ctx context.Context, w *writeScope, callID uuid.UUID, in batchInput) (any, error) {
		out := batchResult{Results: make([]json.RawMessage, 0, len(in.Operations))}
		for i, op := range in.Operations {
			child := newCall(w.caller, op.Tool, op.Arguments)
			opArgs, err := withCallFields(op.Arguments, in.WriteCall)
			if err != nil {
				return nil, &operationError{index: i, tool: op.Tool, err: err}
			}
			opOut, err := operations[op.Tool].write(ctx, w, child.id, opArgs)
			var result json.RawMessage
			if err == nil {
				result, err = json.Marshal(opOut)
			}
			if err != nil {
				return nil, &operationError{index: i, tool: op.Tool, err: err}
			}
			row := child.row(OutcomeOK, "")
			row.Intent, row.RequestID = &in.Intent, &in.RequestID
			row.ParentCallID = &callID
			row.Result = result
			w.children = append(w.children, row)
			out.Results = append(out.Results, row.Result)
		}
		return out, nil
	})

	// Every operation's tool is checked before any operation's arguments, as
	// a single call checks permission before schema, and one error form
	// answers every refused tool, so a forbidden tool reads as a nonexistent
	// one.
	b.check = func(ctx context.Context, caller Caller, args json.RawMessage) *rejection {
		var in batchInput
		if err := decodeInput(args, &in); err != nil {
			return malformed(fmt.Sprintf("invalid arguments for batch: %v", err))
		}
		for i, op := range in.Operations {
			if t, ok := operations[op.Tool]; !ok || !t.policy.admits(caller.Permissions) {
				return denied(fmt.Sprintf("operations[%d]: %q is not a write tool you can batch. Name it as this server lists it, without any prefix your client adds. You can batch %s. Nothing was applied.", i, op.Tool, batchableFor(operations, caller)))
			}
		}
		for i, op := range in.Operations {
			if err := validateArguments(operations[op.Tool].operation, op.Arguments); err != nil {
				return malformed(fmt.Sprintf("operations[%d]: invalid arguments for %s: %v. Give the tool's arguments as a JSON object, without intent and request_id. Nothing was applied.", i, op.Tool, err))
			}
			where := fmt.Sprintf("operations[%d]: invalid arguments for %s", i, op.Tool)
			if r := operations[op.Tool].shapeRejection(ctx, op.Arguments, where, " Nothing was applied."); r != nil {
				return r
			}
		}
		return nil
	}
	return b
}

// withCallFields adds the batch's intent and request id to an operation's
// arguments, which its tool's input requires.
func withCallFields(args json.RawMessage, wc WriteCall) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return nil, err
	}
	fields["intent"] = mustJSON(wc.Intent)
	fields["request_id"] = mustJSON(wc.RequestID)
	return json.Marshal(fields)
}
