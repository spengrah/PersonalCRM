// Package mcpinteractions holds the MCP server's interaction tools:
// list_interactions reads a contact's interaction history as the contact
// page shows it, and log_interaction records an interaction through the Log
// Interaction modal's path.
package mcpinteractions

import (
	"context"
	"errors"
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
		mcp.Read("list_recent_interactions",
			"List recent interactions across all live contacts, newest first: when, direction, participants, and each source that recorded it. Optionally filter by type ("+interactionTypeList+") or contact_id. Descriptions and message previews are left out for message channels ("+messageChannelList+").",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listRecentInteractions(deps.Contacts, deps.Content)),
		mcp.Write("log_interaction",
			"Record an interaction with a contact that no synced channel captured, such as a call or a meeting in person. Cadence and follow-up react as when Spencer logs it: inbound and mutual move last contacted forward; outbound moves only last outreach forward; an interaction older than the contact's latest moves nothing back. "+mcp.UnknownDay,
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

var interactionTypeKeys = func() []string {
	keys := make([]string, len(service.InteractionTypes))
	for i, t := range service.InteractionTypes {
		keys[i] = string(t.Key)
	}
	return keys
}()

var interactionTypeList = strings.Join(interactionTypeKeys, ", ")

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

func listInteractions(contacts *service.ContactService, content *service.InteractionContentService) func(context.Context, mcp.ReadEnv, listInput) (mcp.Page[listedInteraction], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listInput) (mcp.Page[listedInteraction], error) {
		// The history pages by offset, so an interaction recorded between two
		// pages can shift one item onto the next page twice; a repeated
		// listing recovers (ruling R15).
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
				return mcp.Page[listedInteraction]{}, &mcp.ToolError{Code: "invalid_cursor", Message: "cursor is not a next_cursor from list_interactions. Pass one unchanged with the same contact_id, or omit cursor for the first page."}
			}
		}
		size := in.Size()
		// The total the history counts is not returned: no tool returns
		// totals across the CRM (MCP-008). Missed calls are left out before
		// paging: they record no interaction (IXN-025).
		timeline, err := content.ListTimelineWithoutMissedCalls(ctx, repository.InteractionListFilterParams{
			ContactID: in.ContactID, Limit: int32(size + 1), Offset: int32(offset),
		})
		if err != nil {
			return mcp.Page[listedInteraction]{}, err
		}
		// The contact is checked after its history is read: a contact deleted
		// before that read is refused, never shown with its history.
		if _, err := contacts.GetContact(ctx, in.ContactID); errors.Is(err, db.ErrNotFound) {
			return mcp.Page[listedInteraction]{}, mcpcontacts.ErrContactNotFound
		} else if err != nil {
			return mcp.Page[listedInteraction]{}, err
		}
		items := timeline.Items
		page := mcp.Page[listedInteraction]{Items: make([]listedInteraction, 0, min(len(items), size))}
		if len(items) > size {
			items = items[:size]
			page.NextCursor = mcp.EncodeOffset(offset + size)
		}
		for _, item := range items {
			page.Items = append(page.Items, listedInteraction{
				OccurredAt: item.OccurredAt,
				Direction:  item.Direction,
				Sources:    toSourceRecords(item.Members),
			})
		}
		return page, nil
	}
}

// toSourceRecords maps a timeline item's members to source records, leaving
// out descriptions for message channels (MCP-012) and truncating kept
// descriptions to 2,000 characters (MCP-008).
func toSourceRecords(members []service.TimelineMember) []sourceRecord {
	out := make([]sourceRecord, len(members))
	for i, m := range members {
		out[i] = sourceRecord{Source: m.Source}
		if m.Description != nil && *m.Description != "" && !slices.Contains(messageChannels, m.Source) {
			d := mcp.ListText(*m.Description)
			out[i].Description = &d
		}
	}
	return out
}

type listRecentInput struct {
	mcp.Call
	mcp.PageInput
	Type      *string    `json:"type,omitempty" jsonschema:"Optional interaction type filter: message, email, event, call, or other."`
	ContactID *uuid.UUID `json:"contact_id,omitempty" jsonschema:"Optional contact id, from search_contacts, to list only interactions involving that contact."`
}

// interactionParticipant is one live participant contact of a recent interaction.
type interactionParticipant struct {
	ContactID uuid.UUID `json:"contact_id"`
	FullName  mcp.Text  `json:"full_name"`
}

// recentInteraction is one list_recent_interactions item: one interaction
// across live contacts, with its participants and each source that recorded
// it. Message-channel descriptions and message previews are never included
// (MCP-012).
type recentInteraction struct {
	OccurredAt   time.Time                `json:"occurred_at"`
	Direction    string                   `json:"direction"`
	Participants []interactionParticipant `json:"participants"`
	Sources      []sourceRecord           `json:"sources"`
}

func listRecentInteractions(contacts *service.ContactService, content *service.InteractionContentService) func(context.Context, mcp.ReadEnv, listRecentInput) (mcp.Page[recentInteraction], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listRecentInput) (mcp.Page[recentInteraction], error) {
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
				return mcp.Page[recentInteraction]{}, &mcp.ToolError{
					Code:    "invalid_cursor",
					Message: "cursor is not a next_cursor from list_recent_interactions. Pass one unchanged with the same filters, or omit cursor for the first page.",
				}
			}
		}
		size := in.Size()
		filter := service.InteractionsFilter{
			ContactID: in.ContactID,
			Limit:     int32(size + 1),
			Offset:    int32(offset),
		}
		if in.Type != nil {
			if !slices.Contains(interactionTypeKeys, *in.Type) {
				return mcp.Page[recentInteraction]{}, &mcp.ToolError{
					Code:    "invalid_type",
					Message: "type must be one of " + interactionTypeList + ", or omitted for all types.",
				}
			}
			typ := service.InteractionType(*in.Type)
			filter.Type = &typ
		}
		// Missed calls are left out before paging: they record no interaction
		// (IXN-025). The total ListInteractions counts is not returned: no tool
		// returns totals across the CRM (MCP-008).
		idx, err := content.IndexInteractionsWithoutMissedCalls(ctx)
		if err != nil {
			return mcp.Page[recentInteraction]{}, err
		}
		rows, err := content.ListInteractions(ctx, idx, filter)
		if err != nil {
			return mcp.Page[recentInteraction]{}, err
		}
		// When a contact_id filter was given, check liveness after reading so a
		// contact deleted before the read is refused rather than shown.
		if in.ContactID != nil {
			if _, err := contacts.GetContact(ctx, *in.ContactID); errors.Is(err, db.ErrNotFound) {
				return mcp.Page[recentInteraction]{}, mcpcontacts.ErrContactNotFound
			} else if err != nil {
				return mcp.Page[recentInteraction]{}, err
			}
		}
		items := rows.Rows
		page := mcp.Page[recentInteraction]{Items: make([]recentInteraction, 0, min(len(items), size))}
		if len(items) > size {
			items = items[:size]
			page.NextCursor = mcp.EncodeOffset(offset + size)
		}
		for _, row := range items {
			participants := make([]interactionParticipant, len(row.Participants))
			for i, p := range row.Participants {
				participants[i] = interactionParticipant{
					ContactID: p.ContactID,
					FullName:  mcp.ListText(p.Name),
				}
			}
			// row.Preview is never returned: message bodies are outside crm:read (MCP-012).
			page.Items = append(page.Items, recentInteraction{
				OccurredAt:   row.OccurredAt,
				Direction:    row.Direction,
				Participants: participants,
				Sources:      toSourceRecords(row.Members),
			})
		}
		return page, nil
	}
}

type logInput struct {
	mcp.WriteCall
	ContactID   uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	Direction   *string   `json:"direction,omitempty" jsonschema:"outbound (Spencer reached out), inbound (they did) or mutual (both, such as a conversation). Default mutual."`
	OccurredAt  *string   `json:"occurred_at,omitempty" jsonschema:"When it happened: RFC 3339, such as 2026-03-01T18:30:00Z, or a date, YYYY-MM-DD, which is stored as 00:00 that day in the CRM's timezone. If you know only the day, give the date alone rather than a guessed time. Default now. Not in the future."`
	Description *string   `json:"description,omitempty" jsonschema:"What happened, in a sentence or two."`
}

// logged is the interaction log_interaction recorded.
type logged struct {
	ID          uuid.UUID `json:"id"`
	ContactID   uuid.UUID `json:"contact_id"`
	OccurredAt  time.Time `json:"occurred_at"`
	Direction   string    `json:"direction"`
	Description *string   `json:"description,omitempty"`
}

func logInteraction(log Logger) func(context.Context, mcp.WriteEnv, logInput) (logged, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in logInput) (logged, error) {
		entry, err := service.ParseManualInteraction(service.ManualInteractionInput{
			Direction: in.Direction, OccurredAt: in.OccurredAt, Description: in.Description,
		}, accelerated.GetCurrentTime())
		switch {
		case errors.Is(err, service.ErrManualOccurredAtFormat):
			return logged{}, &mcp.ToolError{Code: "invalid_occurred_at", Message: "occurred_at is neither RFC 3339 (2026-03-01T18:30:00Z) nor a date (2026-03-01). Use one, or omit it for now."}
		case errors.Is(err, service.ErrManualOccurredAtFuture):
			return logged{}, &mcp.ToolError{Code: "invalid_occurred_at", Message: "occurred_at is in the future. Give when it happened, or omit it for now."}
		case errors.Is(err, service.ErrManualDirection):
			return logged{}, &mcp.ToolError{Code: "invalid_direction", Message: "direction is not outbound, inbound or mutual. Use one of them, or omit direction for mutual."}
		case err != nil:
			return logged{}, err
		}
		// The clock before is read under the contact's cadence lock, which the
		// log then takes again in the same transaction, so a change committed
		// between the read and the write cannot be misrecorded.
		if err := repository.LockContactCadenceTx(ctx, env.Tx, in.ContactID); errors.Is(err, db.ErrNotFound) {
			return logged{}, mcpcontacts.ErrContactNotFound
		} else if err != nil {
			return logged{}, err
		}
		contacts := repository.NewContactRepository(db.New(env.Tx))
		before, err := contacts.GetContact(ctx, in.ContactID)
		if errors.Is(err, db.ErrNotFound) {
			return logged{}, mcpcontacts.ErrContactNotFound
		}
		if err != nil {
			return logged{}, err
		}
		row, err := log.RunTx(ctx, env.Tx, in.ContactID, entry.Direction, entry.OccurredAt, entry.Description, mcp.SourceRef(env.CallID))
		if errors.Is(err, db.ErrNotFound) {
			return logged{}, mcpcontacts.ErrContactNotFound
		}
		if err != nil {
			return logged{}, err
		}
		after, err := contacts.GetContact(ctx, in.ContactID)
		if err != nil {
			return logged{}, err
		}
		// The clock the interaction left is recorded, moved or not, so a
		// revert compares the clock this call left, a later batch
		// operation's included, and refuses a skip made since.
		env.Record(mcp.Change{Entity: mcp.EntityContact, EntityID: in.ContactID, Field: mcp.FieldContactInteractionClock,
			Previous: service.ContactClockOf(before), Current: service.ContactClockOf(after)})
		env.Record(mcp.Change{Entity: mcp.EntityInteraction, EntityID: row.ID, Field: mcp.FieldRow, Current: mcp.InteractionRowOf(row)})
		return logged{ID: row.ID, ContactID: row.ContactID, OccurredAt: row.OccurredAt, Direction: row.Direction, Description: row.Description}, nil
	}
}
