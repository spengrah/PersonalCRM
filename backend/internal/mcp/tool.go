package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"

	"personal-crm/backend/internal/logger"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Call is the part of every tool input the registry requires: a read input
// embeds it, and a write input embeds WriteCall, which embeds it.
type Call struct {
	Intent string `json:"intent" jsonschema:"The job you are doing for Spencer, in a few words. Spencer reads it in the call log."`
}

// WriteCall is the part of every write tool input the registry requires.
type WriteCall struct {
	Call
	RequestID string `json:"request_id" jsonschema:"Your id for this write, new for each write. Resending the same write with it returns the first result instead of writing twice."`
}

func (Call) callInput()       {}
func (WriteCall) writeInput() {}

// readInput is satisfied only by a struct embedding Call.
type readInput interface{ callInput() }

// writeInput is satisfied only by a struct embedding WriteCall.
type writeInput interface{ writeInput() }

// UnknownDay is the tool text every tool taking a date gives for a date
// whose day the agent does not know: one convention, stated once.
const UnknownDay = "If you know only the week, month or year of a date, give its first day: the Monday, the 1st, or January 1. Never guess a birthday's day; put a partial birthday in a note."

// The bounds on intent and request_id (spec "Common input").
const (
	maxIntent    = 500
	maxRequestID = 100
)

// Policy decides which callers a tool admits.
type Policy struct {
	kind        policyKind
	permissions []Permission
}

type policyKind int

const (
	requiresPermission policyKind = iota + 1
	requiresAnyOf
	anyAgent
)

// RequiresPermission admits a caller holding p.
func RequiresPermission(p Permission) Policy {
	return Policy{kind: requiresPermission, permissions: []Permission{p}}
}

// RequiresAnyOf admits a caller holding any one of perms. It panics when
// perms is empty.
func RequiresAnyOf(perms ...Permission) Policy {
	if len(perms) == 0 {
		panic("mcp: RequiresAnyOf needs at least one permission")
	}
	return Policy{kind: requiresAnyOf, permissions: slices.Clone(perms)}
}

// AnyAgent admits every caller, one holding no permission included. Only
// send_feedback has it.
func AnyAgent() Policy {
	return Policy{kind: anyAgent}
}

// admits reports whether a caller holding perms may list and call the tool.
func (p Policy) admits(perms []Permission) bool {
	if p.kind == anyAgent {
		return true
	}
	for _, need := range p.permissions {
		if slices.Contains(perms, need) {
			return true
		}
	}
	return false
}

// ReadEnv is what a read handler knows of its call.
type ReadEnv struct {
	CallID      uuid.UUID
	AgentID     uuid.UUID
	permissions []Permission
}

// Has reports whether the caller holds p.
func (e ReadEnv) Has(p Permission) bool {
	return slices.Contains(e.permissions, p)
}

// WriteEnv is what a write handler knows of its call. The handler writes
// only in Tx, the call's transaction, which commits with the call's row and
// change rows. It reports each value it overwrites through Record, with the
// previous value the mutating service returned. Inside a batch, CallID is
// the operation's child call.
type WriteEnv struct {
	CallID  uuid.UUID
	AgentID uuid.UUID
	Tx      pgx.Tx
	Record  func(Change)
}

// Change is one value a write overwrote. Previous and Current are stored as
// JSON; nil is stored as JSON null.
type Change struct {
	Entity   Entity
	EntityID uuid.UUID
	Field    string
	Previous any
	Current  any
}

// ToolError is a domain refusal. The agent receives a tool result with
// isError set and Message, which says what to change; the call is recorded
// tool_error with Code.
type ToolError struct {
	Code, Message string
}

func (e *ToolError) Error() string { return e.Message }

// Tool is one registry entry, built by Read or Write.
type Tool struct {
	name        string
	description string
	policy      Policy
	annotations *sdkmcp.ToolAnnotations
	input       *jsonschema.Schema
	validate    *jsonschema.Resolved
	// operation validates a write tool's arguments as a batch operation
	// carries them: without intent and request_id.
	operation *jsonschema.Resolved
	// shape is a write tool's rule on its input beyond the schema, run after
	// the schema for a call and for a batch operation alike, before anything
	// else. A *ToolError it returns is malformed input.
	shape func(context.Context, json.RawMessage) error
	// check runs after validate and before anything else: batch checks its
	// operations there.
	check func(context.Context, Caller, json.RawMessage) *rejection
	// Exactly one of read and write is set.
	read  func(context.Context, ReadEnv, json.RawMessage) (any, error)
	write func(context.Context, *writeScope, uuid.UUID, json.RawMessage) (any, error)
	// standalone is a write tool a batch may not hold, such as revert_call
	// or a bulk write like mark_all_cards_sent.
	standalone bool
	// notRevertible, when set, is why revert_call refuses the tool's calls.
	notRevertible string
}

// batchable reports whether a batch may hold the tool as an operation: a
// write tool requiring one permission that is not standalone. batch requires
// any of several, and send_feedback admits any agent, so neither is ever an
// operation.
func (t Tool) batchable() bool {
	return t.write != nil && t.policy.kind == requiresPermission && !t.standalone
}

func (t Tool) sdkTool() *sdkmcp.Tool {
	return &sdkmcp.Tool{
		Name:        t.name,
		Description: t.description,
		InputSchema: t.input,
		Annotations: t.annotations,
	}
}

// Read registers a read tool. Its input embeds Call, so it requires intent,
// and the tool carries readOnlyHint.
func Read[In readInput, Out any](name, description string, policy Policy,
	h func(context.Context, ReadEnv, In) (Out, error),
) Tool {
	input, validate, _ := inputSchemas[In](nil)
	return Tool{
		name:        name,
		description: description,
		policy:      policy,
		annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
		input:       input,
		validate:    validate,
		read: func(ctx context.Context, env ReadEnv, args json.RawMessage) (any, error) {
			var in In
			if err := decodeInput(args, &in); err != nil {
				return nil, fmt.Errorf("decode %s input: %w", name, err)
			}
			return h(ctx, env, in)
		},
	}
}

// Write registers a write tool. Its input embeds WriteCall, so it requires
// intent and request_id, and the tool carries destructiveHint set to
// destructive. The handler's output is the result a replay returns.
func Write[In writeInput, Out any](name, description string, policy Policy, destructive bool,
	h func(context.Context, WriteEnv, In) (Out, error),
) Tool {
	return newWrite(name, description, policy, destructive, nil,
		func(ctx context.Context, w *writeScope, callID uuid.UUID, in In) (any, error) {
			out, err := h(ctx, w.env(callID), in)
			if err != nil {
				return nil, err
			}
			if w.recordErr != nil {
				return nil, w.recordErr
			}
			return out, nil
		})
}

// Standalone marks a write tool that a batch may not hold, such as
// revert_call or a bulk write like mark_all_cards_sent.
func Standalone(t Tool) Tool {
	t.standalone = true
	return t
}

// WriteShaped registers a write tool as Write does, with shape, a rule on
// its input that the schema cannot state. The pipeline runs shape after the
// schema, and batch runs it for each operation of the tool after the
// operation's schema, so a refusal is malformed input wherever the tool is
// called and nothing has run. shape answers from the input alone: a refusal
// is a *ToolError saying what to change, and any other error is the server's
// failure.
func WriteShaped[In writeInput, Out any](name, description string, policy Policy, destructive bool,
	shape func(context.Context, In) error,
	h func(context.Context, WriteEnv, In) (Out, error),
) Tool {
	t := Write(name, description, policy, destructive, h)
	t.shape = func(ctx context.Context, args json.RawMessage) error {
		var in In
		if err := decodeInput(args, &in); err != nil {
			return fmt.Errorf("decode %s input: %w", name, err)
		}
		return shape(ctx, in)
	}
	return t
}

// shapeRejection runs t's shape rule over args, which passed t's schema, and
// returns the rejection it calls for, or nil. where says what the arguments
// are, and after follows a refusal's message.
func (t Tool) shapeRejection(ctx context.Context, args json.RawMessage, where, after string) *rejection {
	if t.shape == nil {
		return nil
	}
	err := t.shape(ctx, args)
	if err == nil {
		return nil
	}
	var te *ToolError
	if errors.As(err, &te) {
		return malformed(fmt.Sprintf("%s: %s%s", where, te.Message, after))
	}
	logger.Error().Err(err).Str("tool", t.name).Msg("mcp: input shape check failed")
	return &rejection{OutcomeToolError, errorCodeInternal, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: failedMessage}}
}

// newWrite builds every write tool, batch included, so each has an input
// embedding WriteCall, the schema bounds inputSchemas sets, and
// destructiveHint. run receives the decoded input and the call's write scope;
// types adds schemas for Go types the inference cannot derive.
func newWrite[In writeInput](name, description string, policy Policy, destructive bool,
	types map[reflect.Type]*jsonschema.Schema,
	run func(context.Context, *writeScope, uuid.UUID, In) (any, error),
) Tool {
	input, validate, operation := inputSchemas[In](types)
	return Tool{
		name:        name,
		description: description,
		policy:      policy,
		annotations: &sdkmcp.ToolAnnotations{DestructiveHint: &destructive},
		input:       input,
		validate:    validate,
		operation:   operation,
		write: func(ctx context.Context, w *writeScope, callID uuid.UUID, args json.RawMessage) (any, error) {
			var in In
			if err := decodeInput(args, &in); err != nil {
				return nil, fmt.Errorf("decode %s input: %w", name, err)
			}
			return run(ctx, w, callID, in)
		},
	}
}

// uuidSchema is the schema of a uuid.UUID argument, which JSON carries as
// its canonical string.
var uuidSchema = &jsonschema.Schema{
	Type:    "string",
	Pattern: "^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$",
}

// inputSchemas infers In's schema and resolves it twice: whole, to validate
// a call's arguments, and without intent and request_id, to validate a batch
// operation's. It sets the bounds the spec puts on intent, request_id and a
// page's limit, and refuses null for every list. types adds schemas for Go
// types the inference cannot derive. A schema that cannot be inferred is a programming error, so it
// panics when the tool is registered.
func inputSchemas[In any](types map[reflect.Type]*jsonschema.Schema) (*jsonschema.Schema, *jsonschema.Resolved, *jsonschema.Resolved) {
	typeSchemas := map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[uuid.UUID](): uuidSchema}
	maps.Copy(typeSchemas, types)
	s, err := jsonschema.For[In](&jsonschema.ForOptions{TypeSchemas: typeSchemas})
	if err != nil {
		panic(fmt.Sprintf("mcp: input schema: %v", err))
	}
	listsNotNull(s)
	s.Properties["intent"].MinLength = jsonschema.Ptr(1)
	s.Properties["intent"].MaxLength = jsonschema.Ptr(maxIntent)
	if rid, ok := s.Properties["request_id"]; ok {
		rid.MinLength = jsonschema.Ptr(1)
		rid.MaxLength = jsonschema.Ptr(maxRequestID)
	}
	if f, ok := reflect.TypeFor[In]().FieldByName("PageInput"); ok && f.Anonymous && f.Type == reflect.TypeFor[PageInput]() {
		s.Properties["limit"].Minimum = jsonschema.Ptr(1.0)
	}

	// CloneSchemas shares slices with s, so the filtered slices are copies.
	op := s.CloneSchemas()
	supplied := func(name string) bool { return name == "intent" || name == "request_id" }
	delete(op.Properties, "intent")
	delete(op.Properties, "request_id")
	op.Required = slices.DeleteFunc(slices.Clone(op.Required), supplied)
	op.PropertyOrder = slices.DeleteFunc(slices.Clone(op.PropertyOrder), supplied)
	return s, resolve(s), resolve(op)
}

// listsNotNull makes every list in s refuse null. The inference admits null
// for a Go slice, which decodes to an empty list a handler cannot tell from
// one the caller sent: a batch whose operations are null would apply nothing
// and claim its request id.
func listsNotNull(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if slices.Equal(s.Types, []string{"null", "array"}) {
		s.Type, s.Types = "array", nil
	}
	for _, p := range s.Properties {
		listsNotNull(p)
	}
	listsNotNull(s.Items)
	listsNotNull(s.AdditionalProperties)
}

func resolve(s *jsonschema.Schema) *jsonschema.Resolved {
	r, err := s.Resolve(nil)
	if err != nil {
		panic(fmt.Sprintf("mcp: resolve input schema: %v", err))
	}
	return r
}

// validateArguments validates raw tool arguments against r. Absent arguments
// are the empty object.
func validateArguments(r *jsonschema.Resolved, args json.RawMessage) error {
	var v any = map[string]any{}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &v); err != nil {
			return fmt.Errorf("arguments are not JSON: %w", err)
		}
	}
	return r.Validate(v)
}

// decodeInput decodes arguments that passed their schema into in. The
// schema reads every JSON number as a float64, so it admits an integral
// value in any spelling, such as 30.0 or 3e1, as an integer: decodeInput
// spells each such number as an integer, so it decodes into an integer
// field as the schema admitted it.
func decodeInput(args json.RawMessage, in any) error {
	d := json.NewDecoder(bytes.NewReader(args))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return err
	}
	integral, err := json.Marshal(integralNumbers(v))
	if err != nil {
		return err
	}
	return json.Unmarshal(integral, in)
}

// integralNumbers respells each number in v whose value is integral as an
// integer, and keeps every other number as it is spelled.
func integralNumbers(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			v[k] = integralNumbers(e)
		}
	case []any:
		for i, e := range v {
			v[i] = integralNumbers(e)
		}
	case json.Number:
		// best-effort: a parse failure only means the spelling is not an int64; the float check below decides.
		if _, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return v
		}
		if f, err := strconv.ParseFloat(string(v), 64); err == nil && f == math.Trunc(f) {
			return json.Number(strconv.FormatFloat(f, 'f', -1, 64))
		}
	}
	return v
}
