// Package mcpagent holds the MCP server's agent tools: send_feedback, which
// any agent may call, and list_calls and get_call, which read the call log.
package mcpagent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
)

// AgentTools is the agent tools' registration group (arc section 4).
func AgentTools(calls *repository.MCPRepository) []mcp.Tool {
	if calls == nil {
		panic("mcpagent: AgentTools needs the call repository")
	}
	return []mcp.Tool{
		mcp.Write("send_feedback",
			"Tell Spencer that no tool fits what you need, or that a tool's result was not what you expected. Say what you were trying to do. Spencer reads feedback in the call log.",
			mcp.AnyAgent(), false, sendFeedback),
		mcp.Read("list_calls",
			"List MCP tool calls, newest first: the agent, tool, intent, arguments, result and outcome of each. Fields over 2,000 characters are cut short and marked truncated; get_call returns one call whole.",
			mcp.RequiresPermission(mcp.PermissionCallsRead), listCalls(calls)),
		mcp.Read("get_call",
			"Read one call whole: its arguments, its result, the previous and current value of each field it changed, and for a batch each operation's call. To undo a change, write the previous value back.",
			mcp.RequiresPermission(mcp.PermissionCallsRead), getCall(calls)),
	}
}

type feedbackInput struct {
	mcp.WriteCall
	Text           string `json:"text" jsonschema:"What you were trying to do, and what was missing or unexpected."`
	AboutRequestID string `json:"about_request_id,omitempty" jsonschema:"The request_id of the write this feedback is about."`
	Tool           string `json:"tool,omitempty" jsonschema:"The name of the tool this feedback is about."`
}

type feedbackResult struct {
	Status string `json:"status"`
}

// sendFeedback writes nothing: the call's own row, which holds its
// arguments, is the feedback (spec "Feedback").
func sendFeedback(context.Context, mcp.WriteEnv, feedbackInput) (feedbackResult, error) {
	return feedbackResult{Status: "recorded"}, nil
}

type listCallsInput struct {
	mcp.Call
	mcp.PageInput
	AgentID  uuid.UUID `json:"agent_id,omitzero" jsonschema:"Only calls by this agent."`
	Tool     string    `json:"tool,omitempty" jsonschema:"Only calls of this tool."`
	Outcome  string    `json:"outcome,omitempty" jsonschema:"Only calls with this outcome: ok, replayed, tool_error, refused (request_id already used), denied (unknown or forbidden tool) or malformed (invalid arguments)."`
	Feedback *bool     `json:"feedback,omitempty" jsonschema:"true for send_feedback calls only; false to leave them out."`
}

// listedCall is one call of a list_calls page. Each text field is
// mcp.ListText's: a denied or malformed call keeps its tool, intent, request
// id and arguments as the caller sent them, at any length.
type listedCall struct {
	ID        uuid.UUID `json:"id"`
	AgentID   uuid.UUID `json:"agent_id"`
	Tool      mcp.Text  `json:"tool"`
	Intent    *mcp.Text `json:"intent,omitempty"`
	RequestID *mcp.Text `json:"request_id,omitempty"`
	Arguments *mcp.Text `json:"arguments,omitempty"`
	Result    *mcp.Text `json:"result,omitempty"`
	Outcome   string    `json:"outcome"`
	CreatedAt time.Time `json:"created_at"`
}

func listCalls(calls *repository.MCPRepository) func(context.Context, mcp.ReadEnv, listCallsInput) (mcp.Page[listedCall], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listCallsInput) (mcp.Page[listedCall], error) {
		f := repository.MCPCallFilter{Feedback: in.Feedback, Limit: int32(in.Size() + 1)}
		if in.AgentID != uuid.Nil {
			f.AgentID = &in.AgentID
		}
		if in.Tool != "" {
			f.Tool = &in.Tool
		}
		if in.Outcome != "" {
			f.Outcome = &in.Outcome
		}
		if in.Cursor != "" {
			after, err := decodeCursor(in.Cursor)
			// best-effort: the decode error is replaced by a tool error that tells the agent what to pass.
			if err != nil {
				return mcp.Page[listedCall]{}, &mcp.ToolError{Code: "invalid_cursor", Message: "cursor is not a next_cursor from list_calls. Pass one unchanged, or omit cursor for the first page."}
			}
			f.After = &after
		}
		rows, err := calls.ListCalls(ctx, f)
		if err != nil {
			return mcp.Page[listedCall]{}, err
		}

		page := mcp.Page[listedCall]{Items: make([]listedCall, 0, len(rows))}
		if len(rows) > in.Size() {
			rows = rows[:in.Size()]
			last := rows[len(rows)-1]
			page.NextCursor = encodeCursor(repository.MCPCallCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		}
		for _, r := range rows {
			page.Items = append(page.Items, listedCall{
				ID:        r.ID,
				AgentID:   r.AgentID,
				Tool:      mcp.ListText(r.Tool),
				Intent:    listText(r.Intent),
				RequestID: listText(r.RequestID),
				Arguments: listJSON(r.Arguments),
				Result:    listJSON(r.Result),
				Outcome:   r.Outcome,
				CreatedAt: r.CreatedAt,
			})
		}
		return page, nil
	}
}

func listText(s *string) *mcp.Text {
	if s == nil {
		return nil
	}
	t := mcp.ListText(*s)
	return &t
}

func listJSON(raw json.RawMessage) *mcp.Text {
	if raw == nil {
		return nil
	}
	t := mcp.ListText(string(raw))
	return &t
}

// cursor is what a next_cursor encodes: the page's last call, which the next
// page continues after by (created_at, id).
type cursor struct {
	CreatedAt time.Time `json:"t"`
	ID        uuid.UUID `json:"id"`
}

func encodeCursor(c repository.MCPCallCursor) string {
	b, err := json.Marshal(cursor(c))
	if err != nil {
		panic(err) // a time and a UUID always encode
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (repository.MCPCallCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return repository.MCPCallCursor{}, err
	}
	var c cursor
	if err := json.Unmarshal(b, &c); err != nil {
		return repository.MCPCallCursor{}, err
	}
	return repository.MCPCallCursor(c), nil
}

type getCallInput struct {
	mcp.Call
	CallID uuid.UUID `json:"call_id" jsonschema:"The id of a call, from list_calls."`
}

// callDetail is one call whole, as get_call returns it.
type callDetail struct {
	ID         uuid.UUID       `json:"id"`
	AgentID    uuid.UUID       `json:"agent_id"`
	Tool       string          `json:"tool"`
	Intent     *string         `json:"intent,omitempty"`
	RequestID  *string         `json:"request_id,omitempty"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Outcome    string          `json:"outcome"`
	ErrorCode  *string         `json:"error_code,omitempty"`
	ReplayOf   *uuid.UUID      `json:"replay_of,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	Changes    []change        `json:"changes,omitempty"`
	Operations []callDetail    `json:"operations,omitempty"`
}

// change is one value a call overwrote.
type change struct {
	Entity   string          `json:"entity"`
	EntityID uuid.UUID       `json:"entity_id"`
	Field    string          `json:"field"`
	Previous json.RawMessage `json:"previous"`
	Current  json.RawMessage `json:"current"`
}

func getCall(calls *repository.MCPRepository) func(context.Context, mcp.ReadEnv, getCallInput) (callDetail, error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in getCallInput) (callDetail, error) {
		d, err := calls.GetCall(ctx, in.CallID)
		if errors.Is(err, db.ErrNotFound) {
			return callDetail{}, &mcp.ToolError{Code: "not_found", Message: "No call has that call_id. Take ids from list_calls."}
		}
		if err != nil {
			return callDetail{}, err
		}
		return detail(d), nil
	}
}

func detail(d repository.MCPCallDetail) callDetail {
	c := d.Call
	out := callDetail{
		ID: c.ID, AgentID: c.AgentID, Tool: c.Tool, Intent: c.Intent, RequestID: c.RequestID,
		Arguments: c.Arguments, Result: c.Result, Outcome: c.Outcome, ErrorCode: c.ErrorCode,
		ReplayOf: c.ReplayOf, CreatedAt: c.CreatedAt,
	}
	for _, ch := range d.Changes {
		out.Changes = append(out.Changes, change{
			Entity: ch.Entity, EntityID: ch.EntityID, Field: ch.Field, Previous: ch.Previous, Current: ch.Current,
		})
	}
	for _, child := range d.Children {
		out.Operations = append(out.Operations, detail(child))
	}
	return out
}
