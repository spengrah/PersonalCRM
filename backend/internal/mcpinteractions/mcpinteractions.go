// Package mcpinteractions holds the MCP server's interaction tools:
// list_interactions reads a contact's interaction history as the contact
// page shows it, and log_interaction records an interaction through the Log
// Interaction modal's path.
package mcpinteractions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Logger records a manual interaction inside the caller's transaction, as
// *service.ManualInteractionHandler's RunTx does.
type Logger interface {
	RunTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, direction string, occurredAt time.Time, description, sourceRef string) (*repository.Interaction, error)
}

// LoggingDisabled is the Logger crm-api passes when interaction recording is
// off (EVENT_BUS_INTERACTION_MODE=off): every log_interaction call is refused.
type LoggingDisabled struct{}

func (LoggingDisabled) RunTx(context.Context, pgx.Tx, uuid.UUID, string, time.Time, string, string) (*repository.Interaction, error) {
	return nil, &mcp.ToolError{Code: "interactions_disabled", Message: "Interaction recording is turned off on this server. Tell Spencer; a note with add_note can hold the details meanwhile."}
}

// InteractionToolDeps are what the interaction tools call.
type InteractionToolDeps struct {
	Contacts *service.ContactService
	Content  *service.InteractionContentService
	Log      Logger
}

// InteractionTools is the interaction tools' registration group (arc section
// 4). It panics when a dependency is nil.
func InteractionTools(deps InteractionToolDeps) []mcp.Tool {
	if deps.Contacts == nil || deps.Content == nil || deps.Log == nil {
		panic("mcpinteractions: InteractionTools needs the contact service, the interaction content service and a logger")
	}
	return []mcp.Tool{
		mcp.Read("list_interactions",
			"List a contact's interactions, newest first: when, direction, and each source that recorded it. Descriptions are left out for message channels ("+messageChannelList+").",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listInteractions(deps.Contacts, deps.Content)),
		mcp.Write("log_interaction",
			"Record an interaction with a contact that no synced channel captured, such as a call or a meeting in person. It updates the contact's last-contacted date and cadence as Spencer logging it would.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), false, logInteraction(deps.Log)),
	}
}

// messageChannels are the sources whose descriptions can carry message text,
// so list_interactions omits them (MCP-012). The omission keys on the source
// alone, never on who wrote the row.
var messageChannels = []string{
	repository.InteractionSourceTelegram,
	repository.InteractionSourceMessages,
	repository.InteractionSourceWhatsApp,
	repository.InteractionSourceEmail,
	repository.InteractionSourceGChat,
}

var messageChannelList = strings.Join(messageChannels, ", ")

type listInput struct {
	mcp.Call
	mcp.PageInput
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
}

// listedInteraction is one list_interactions item: one interaction as the
// contact page shows it, with each source that recorded it.
type listedInteraction struct {
	OccurredAt time.Time      `json:"occurred_at"`
	Direction  string         `json:"direction"`
	Sources    []sourceRecord `json:"sources"`
}

// sourceRecord is one source's record of an interaction.
type sourceRecord struct {
	Source      string    `json:"source"`
	Description *mcp.Text `json:"description,omitempty"`
}

// listCursor is the offset a list_interactions page starts at. The history
// pages by offset, so an interaction recorded between two pages can shift
// one item onto the next page twice; a repeated listing recovers (ruling
// R15).
type listCursor struct {
	Offset int `json:"o"`
}

func listInteractions(contacts *service.ContactService, content *service.InteractionContentService) func(context.Context, mcp.ReadEnv, listInput) (mcp.Page[listedInteraction], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listInput) (mcp.Page[listedInteraction], error) {
		var at listCursor
		if in.Cursor != "" {
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if err := mcp.DecodeCursor(in.Cursor, &at); err != nil || at.Offset < 0 {
				return mcp.Page[listedInteraction]{}, &mcp.ToolError{Code: "invalid_cursor", Message: "cursor is not a next_cursor from list_interactions. Pass one unchanged with the same contact_id, or omit cursor for the first page."}
			}
		}
		if _, err := contacts.GetContact(ctx, in.ContactID); errors.Is(err, db.ErrNotFound) {
			return mcp.Page[listedInteraction]{}, mcpcontacts.ErrContactNotFound
		} else if err != nil {
			return mcp.Page[listedInteraction]{}, err
		}
		size := in.Size()
		// The total ListTimeline counts is not returned: no tool returns
		// totals across the CRM (MCP-008).
		timeline, err := content.ListTimeline(ctx, repository.InteractionListFilterParams{
			ContactID: in.ContactID, Limit: int32(size + 1), Offset: int32(at.Offset),
		})
		if err != nil {
			return mcp.Page[listedInteraction]{}, err
		}
		items := timeline.Items
		page := mcp.Page[listedInteraction]{Items: make([]listedInteraction, 0, min(len(items), size))}
		if len(items) > size {
			items = items[:size]
			page.NextCursor = mcp.EncodeCursor(listCursor{Offset: at.Offset + size})
		}
		for _, item := range items {
			out := listedInteraction{OccurredAt: item.OccurredAt, Direction: item.Direction, Sources: make([]sourceRecord, len(item.Members))}
			for i, m := range item.Members {
				out.Sources[i] = sourceRecord{Source: m.Source}
				if m.Description != nil && *m.Description != "" && !slices.Contains(messageChannels, m.Source) {
					d := mcp.ListText(*m.Description)
					out.Sources[i].Description = &d
				}
			}
			page.Items = append(page.Items, out)
		}
		return page, nil
	}
}

// directions are the directions an interaction may have; the first is the
// default.
var directions = []string{repository.InteractionDirectionMutual, repository.InteractionDirectionOutbound, repository.InteractionDirectionInbound}

type logInput struct {
	mcp.WriteCall
	ContactID   uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	Direction   string    `json:"direction,omitempty" jsonschema:"outbound (Spencer reached out), inbound (they did) or mutual (both, such as a conversation). Default mutual."`
	OccurredAt  string    `json:"occurred_at,omitempty" jsonschema:"When it happened: RFC 3339, such as 2026-03-01T18:30:00Z, or a date, YYYY-MM-DD. Default now. Not in the future."`
	Description string    `json:"description,omitempty" jsonschema:"What happened, in a sentence or two."`
}

// logged is the interaction log_interaction recorded.
type logged struct {
	ID          uuid.UUID `json:"id"`
	ContactID   uuid.UUID `json:"contact_id"`
	OccurredAt  time.Time `json:"occurred_at"`
	Direction   string    `json:"direction"`
	Description *string   `json:"description,omitempty"`
}

// parseOccurredAt reads an RFC 3339 time or a YYYY-MM-DD date, as the Log
// Interaction route does.
func parseOccurredAt(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339, time.DateOnly} {
		// best-effort: a value one layout refuses may suit the next; the caller says which layouts it takes.
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func logInteraction(log Logger) func(context.Context, mcp.WriteEnv, logInput) (logged, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in logInput) (logged, error) {
		direction := directions[0]
		if in.Direction != "" {
			if !slices.Contains(directions, in.Direction) {
				return logged{}, &mcp.ToolError{Code: "invalid_direction", Message: fmt.Sprintf("direction %q is not outbound, inbound or mutual. Use one of them, or omit direction for mutual.", in.Direction)}
			}
			direction = in.Direction
		}
		now := accelerated.GetCurrentTime()
		occurredAt := now
		if in.OccurredAt != "" {
			t, ok := parseOccurredAt(in.OccurredAt)
			if !ok {
				return logged{}, &mcp.ToolError{Code: "invalid_occurred_at", Message: "occurred_at is neither RFC 3339 (2026-03-01T18:30:00Z) nor a date (2026-03-01). Use one, or omit it for now."}
			}
			if t.After(now) {
				return logged{}, &mcp.ToolError{Code: "invalid_occurred_at", Message: "occurred_at is in the future. Give when it happened, or omit it for now."}
			}
			occurredAt = t
		}
		row, err := log.RunTx(ctx, env.Tx, in.ContactID, direction, occurredAt, in.Description, mcp.SourceRef(env.CallID))
		if errors.Is(err, db.ErrNotFound) {
			return logged{}, mcpcontacts.ErrContactNotFound
		}
		if err != nil {
			return logged{}, err
		}
		return logged{ID: row.ID, ContactID: row.ContactID, OccurredAt: row.OccurredAt, Direction: row.Direction, Description: row.Description}, nil
	}
}
