package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/gowebpki/jcs"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The error codes a call row records for the outcomes the pipeline decides.
// A tool_error row records its ToolError's Code instead, or errorCodeInternal
// for any other error.
const (
	errorCodeUnknownTool      = "unknown_tool"
	errorCodeInvalidArguments = "invalid_arguments"
	errorCodeRequestIDInUse   = "request_id_in_use"
	errorCodeInternal         = "internal"
)

// failedMessage answers an error that is not a ToolError. Its text stays in
// the application log.
const failedMessage = "The call failed on the server and changed nothing. Retry it; if it fails again, call send_feedback."

// pipeline runs one tools/call from the point the SDK hands it over: the
// tool is registered on the caller's server, so the caller may call it.
type pipeline struct {
	deps HandlerDeps
}

// call is one tools/call attempt and the fields of it that parsed.
type call struct {
	id        uuid.UUID
	caller    Caller
	tool      string
	args      json.RawMessage
	intent    *string
	requestID *string
	digest    []byte
	start     time.Time
}

// newCall reads what it can of an attempt's arguments: a denied or malformed
// attempt's row holds whatever parsed.
func newCall(caller Caller, tool string, args json.RawMessage) *call {
	c := &call{id: uuid.New(), caller: caller, tool: tool, start: time.Now()} //nolint:forbidigo // wall-clock time for call duration
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if !json.Valid(args) {
		return c
	}
	c.args = args
	// JSON null decodes into a nil map without error: arguments that are not
	// an object have no fields and no digest.
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil || fields == nil {
		return c
	}
	c.intent = stringField(fields, "intent")
	c.requestID = stringField(fields, "request_id")
	digest, err := argumentsDigest(tool, fields)
	// best-effort: arguments with no canonical form have no digest, and run refuses a call without a digest as malformed.
	if err != nil {
		return c
	}
	c.digest = digest
	return c
}

// stringField is the named field when it is a JSON string, the empty string
// included, and nil when it is missing, null or another type.
func stringField(fields map[string]json.RawMessage, name string) *string {
	var s *string
	if raw, ok := fields[name]; !ok || json.Unmarshal(raw, &s) != nil {
		return nil
	}
	return s
}

// argumentsDigest is the SHA-256 of the tool name and the canonical JSON
// (RFC 8785) of the arguments without intent and request_id, so arguments
// equal as JSON values have one digest whatever their key order or spacing.
func argumentsDigest(tool string, fields map[string]json.RawMessage) ([]byte, error) {
	rest := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		if k != "intent" && k != "request_id" {
			rest[k] = v
		}
	}
	encoded, err := json.Marshal(rest)
	if err != nil {
		return nil, err
	}
	canonical, err := jcs.Transform(encoded)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte(tool+"\n"), canonical...))
	return sum[:], nil
}

// row is the call's row with the outcome and error code. The caller of row
// sets Result, ReplayOf and ParentCallID where they apply.
func (c *call) row(outcome Outcome, errorCode string) repository.MCPCall {
	r := repository.MCPCall{
		ID:              c.id,
		AgentID:         c.caller.AgentID,
		CredentialID:    c.caller.CredentialID,
		Tool:            c.tool,
		Intent:          c.intent,
		Arguments:       c.args,
		RequestID:       c.requestID,
		ArgumentsSHA256: c.digest,
		Outcome:         string(outcome),
		DurationMS:      int32(time.Since(c.start).Milliseconds()),
	}
	if errorCode != "" {
		r.ErrorCode = &errorCode
	}
	return r
}

// rejection is a call stopped before any handler runs: denied or malformed,
// answered with a JSON-RPC error.
type rejection struct {
	outcome Outcome
	code    string
	err     *jsonrpc.Error
}

func denied(message string) *rejection {
	return &rejection{OutcomeDenied, errorCodeUnknownTool, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: message}}
}

func malformed(message string) *rejection {
	return &rejection{OutcomeMalformed, errorCodeInvalidArguments, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: message}}
}

// unrecorded answers a call whose row could not be written: the call fails
// and returns no result (spec "Logging failures").
func unrecorded(c *call, err error) error {
	logger.Error().Err(err).Str("call_id", c.id.String()).Str("tool", c.tool).
		Msg("mcp: call row not written; the call fails")
	return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "The call could not be recorded, so it returned no result and changed nothing. Retry it."}
}

// reject records a rejected call in its own statement and answers its
// JSON-RPC error.
func (p *pipeline) reject(ctx context.Context, c *call, r *rejection) (*sdkmcp.CallToolResult, error) {
	if err := p.deps.Calls.InsertCall(ctx, c.row(r.outcome, r.code)); err != nil {
		return nil, unrecorded(c, err)
	}
	return nil, r.err
}

// run takes an admitted call through schema validation, the tool's own
// check, and its read or write path. ctx carries the request's deadline, and
// every call row is written under it. The call's work runs under
// workDeadline, which ends RecordReserve earlier, so a call whose work runs
// out of time still writes its row.
func (p *pipeline) run(ctx context.Context, workDeadline time.Time, c *call, t Tool) (*sdkmcp.CallToolResult, error) {
	work, cancel := context.WithDeadline(ctx, workDeadline)
	defer cancel()
	if c.digest == nil {
		return p.reject(ctx, c, malformed(fmt.Sprintf("arguments of %s must be a JSON object", t.name)))
	}
	if err := validateArguments(t.validate, c.args); err != nil {
		return p.reject(ctx, c, malformed(fmt.Sprintf("invalid arguments for %s: %v", t.name, err)))
	}
	if r := t.shapeRejection(work, c.args, "invalid arguments for "+t.name, ""); r != nil {
		return p.reject(ctx, c, r)
	}
	if t.check != nil {
		if r := t.check(work, c.caller, c.args); r != nil {
			return p.reject(ctx, c, r)
		}
	}
	if t.read != nil {
		return p.runRead(ctx, work, c, t)
	}
	return p.runWrite(ctx, work, c, t)
}

// runRead runs a read handler under work, then writes the call's row under
// ctx, in its own statement, before the answer leaves the server. A read's
// result is encoded as it is, not canonicalized: no replay compares it, and
// canonical JSON would round a number a stored JSON value holds beyond
// float64's precision.
func (p *pipeline) runRead(ctx, work context.Context, c *call, t Tool) (*sdkmcp.CallToolResult, error) {
	out, err := t.read(work, ReadEnv{CallID: c.id, AgentID: c.caller.AgentID, permissions: c.caller.Permissions}, c.args)
	var result json.RawMessage
	if err == nil {
		result, err = json.Marshal(out)
	}
	row, answer := c.row(OutcomeOK, ""), textResult(result)
	if err != nil {
		var message string
		row, message = c.failure(err)
		answer = errorResult(message)
	}
	if err := p.deps.Calls.InsertCall(ctx, row); err != nil {
		return nil, unrecorded(c, err)
	}
	return answer, nil
}

// failure is the tool_error row and the answer's message for a handler's
// error. A ToolError's message reaches the agent; any other error's text
// reaches only the application log.
func (c *call) failure(err error) (repository.MCPCall, string) {
	var opErr *operationError
	index := -1
	if errors.As(err, &opErr) {
		index = opErr.index
		err = opErr.err
	}
	var te *ToolError
	code, message := errorCodeInternal, failedMessage
	if errors.As(err, &te) {
		code, message = te.Code, te.Message
	} else {
		logger.Error().Err(err).Str("call_id", c.id.String()).Str("tool", c.tool).Msg("mcp: tool call failed")
	}
	if index >= 0 {
		message = fmt.Sprintf("operations[%d] (%s) failed, so no operation was applied: %s", index, opErr.tool, message)
	}
	return c.row(OutcomeToolError, code), message
}

// operationError is a batch operation's error, with its index.
type operationError struct {
	index int
	tool  string
	err   error
}

func (e *operationError) Error() string {
	return fmt.Sprintf("operations[%d] (%s): %v", e.index, e.tool, e.err)
}

func (e *operationError) Unwrap() error { return e.err }

// writeScope is one write call's transaction and what its handlers report:
// the change rows Record collects, for a batch its child rows, and for a
// revert_call call the call it reversed.
type writeScope struct {
	tx        pgx.Tx
	caller    Caller
	changes   []repository.MCPChange
	children  []repository.MCPCall
	reverts   *uuid.UUID
	recordErr error
}

// env is the WriteEnv of call callID in this scope.
func (w *writeScope) env(callID uuid.UUID) WriteEnv {
	return WriteEnv{
		CallID:  callID,
		AgentID: w.caller.AgentID,
		Tx:      w.tx,
		Record: func(c Change) {
			change, err := encodeChange(callID, c)
			if err != nil {
				w.recordErr = errors.Join(w.recordErr, err)
				return
			}
			w.changes = append(w.changes, change)
		},
	}
}

// encodeChange is the change row of c, a change of call callID.
func encodeChange(callID uuid.UUID, c Change) (repository.MCPChange, error) {
	previous, err := json.Marshal(c.Previous)
	if err != nil {
		return repository.MCPChange{}, fmt.Errorf("encode previous %s %s: %w", c.Entity, c.Field, err)
	}
	current, err := json.Marshal(c.Current)
	if err != nil {
		return repository.MCPChange{}, fmt.Errorf("encode current %s %s: %w", c.Entity, c.Field, err)
	}
	return repository.MCPChange{
		CallID: callID, Entity: string(c.Entity), EntityID: c.EntityID, Field: c.Field,
		Previous: previous, Current: current,
	}, nil
}

// committed is a write's answer once its transaction committed, or an error
// when its row could not be written.
type committed struct {
	answer *sdkmcp.CallToolResult
	err    error
}

// runWrite runs a write in one transaction under its request-id lock. A
// handler error, or a failure before the handler finished, its work running
// out of time among them, rolls the transaction back and records tool_error
// under ctx in its own statement, so the request id stays unclaimed.
func (p *pipeline) runWrite(ctx, work context.Context, c *call, t Tool) (*sdkmcp.CallToolResult, error) {
	done, err := p.writeTx(ctx, work, c, t)
	if err != nil {
		row, message := c.failure(err)
		row.Result = mustJSON(map[string]string{"error": message})
		if err := p.deps.Calls.InsertCall(ctx, row); err != nil {
			return nil, unrecorded(c, err)
		}
		return errorResult(message), nil
	}
	return done.answer, done.err
}

// writeTx returns an error when the write must be recorded tool_error, and
// otherwise the committed answer. The lock, the replay check and the handler
// run under work; the rows and the commit are written under ctx.
func (p *pipeline) writeTx(ctx, work context.Context, c *call, t Tool) (committed, error) {
	tx, err := p.deps.Database.Pool.Begin(work)
	if err != nil {
		return committed{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	requestID := *c.requestID // the schema requires it of every write
	if err := p.deps.Calls.LockRequestTx(work, tx, c.caller.AgentID, requestID); err != nil {
		return committed{}, fmt.Errorf("lock request id: %w", err)
	}
	prior, err := p.deps.Calls.FindOKCallTx(work, tx, c.caller.AgentID, requestID)
	if err != nil {
		return committed{}, fmt.Errorf("find request id: %w", err)
	}
	if prior != nil {
		return p.settleRetry(ctx, tx, c, prior)
	}

	w := &writeScope{tx: tx, caller: c.caller}
	out, err := t.write(work, w, c.id, c.args)
	if err != nil {
		return committed{}, err
	}
	result, err := encodeWriteResult(out)
	if err != nil {
		return committed{}, fmt.Errorf("encode %s result: %w", t.name, err)
	}

	row := c.row(OutcomeOK, "")
	row.Result = result
	row.Reverts = w.reverts
	if err := p.commitOK(ctx, tx, row, w); err != nil {
		return committed{err: unrecorded(c, err)}, nil
	}
	return committed{answer: textResult(result)}, nil
}

// commitOK writes an ok write's row, its children's rows and every change
// row in the call's transaction, and commits them with the domain work.
func (p *pipeline) commitOK(ctx context.Context, tx pgx.Tx, row repository.MCPCall, w *writeScope) error {
	if err := p.deps.Calls.InsertCallTx(ctx, tx, row); err != nil {
		return err
	}
	for _, child := range w.children {
		if err := p.deps.Calls.InsertCallTx(ctx, tx, child); err != nil {
			return err
		}
	}
	if err := p.deps.Calls.InsertChangesTx(ctx, tx, w.changes); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// settleRetry answers a write whose request id an ok call owns: a retry of
// that call replays its stored result, and any other write is refused. It
// returns an error, as writeTx does, only before it wrote anything.
func (p *pipeline) settleRetry(ctx context.Context, tx pgx.Tx, c *call, prior *repository.MCPCall) (committed, error) {
	var row repository.MCPCall
	var answer *sdkmcp.CallToolResult
	if prior.Tool == c.tool && bytes.Equal(prior.ArgumentsSHA256, c.digest) {
		// The database keeps the result as jsonb, which reorders keys, so the
		// replay answers it in the canonical form the original answered.
		stored, err := jcs.Transform(prior.Result)
		if err != nil {
			return committed{}, fmt.Errorf("read stored result of %s: %w", prior.ID, err)
		}
		row = c.row(OutcomeReplayed, "")
		row.ReplayOf = &prior.ID
		row.Result = stored
		answer = textResult(stored)
	} else {
		message := fmt.Sprintf("request_id %q already belongs to a different write, which was applied. Use a new request_id for this write.", *c.requestID)
		row = c.row(OutcomeRefused, errorCodeRequestIDInUse)
		row.Result = mustJSON(map[string]string{"error": message})
		answer = errorResult(message)
	}
	if err := p.deps.Calls.InsertCallTx(ctx, tx, row); err != nil {
		return committed{err: unrecorded(c, err)}, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return committed{err: unrecorded(c, err)}, nil
	}
	return committed{answer: answer}, nil
}

// encodeWriteResult encodes a write handler's output in canonical JSON (RFC
// 8785), the form every answer of the write and every replay of it carries.
func encodeWriteResult(out any) (json.RawMessage, error) {
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return jcs.Transform(encoded)
}

func textResult(result json.RawMessage) *sdkmcp.CallToolResult {
	return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(result)}}}
}

func errorResult(message string) *sdkmcp.CallToolResult {
	return &sdkmcp.CallToolResult{IsError: true, Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: message}}}
}

// mustJSON encodes a value that always encodes.
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
