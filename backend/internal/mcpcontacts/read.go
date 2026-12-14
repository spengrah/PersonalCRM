package mcpcontacts

import (
	"context"
	"encoding/base64"
	"errors"
	"strconv"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// method is a contact method as the tools return it.
type method struct {
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"`
	Value     string    `json:"value"`
	IsPrimary bool      `json:"is_primary"`
}

func toMethod(m repository.ContactMethod) method {
	return method{ID: m.ID, Type: m.Type, Value: m.Value, IsPrimary: m.IsPrimary}
}

type searchInput struct {
	mcp.Call
	mcp.PageInput
	Query string `json:"query" jsonschema:"A name, or part of one, or a contact method value such as an email address or phone number."`
}

// foundContact is one search_contacts item. Its name, location and primary
// method value are mcp.ListText's: a contact the import path created holds
// them at any length. get_contact returns them whole.
type foundContact struct {
	ID            uuid.UUID    `json:"id"`
	FullName      mcp.Text     `json:"full_name"`
	PrimaryMethod *foundMethod `json:"primary_method,omitempty"`
	Location      *mcp.Text    `json:"location,omitempty"`
	LastContacted *time.Time   `json:"last_contacted,omitempty"`
}

// foundMethod is a search_contacts item's primary method.
type foundMethod struct {
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"`
	Value     mcp.Text  `json:"value"`
	IsPrimary bool      `json:"is_primary"`
}

// searchContacts pages ListContactsPage's matches for the query in its order
// (CON-023: relevance, then name, then id). The cursor carries the next
// page's offset; a contact deleted between two pages can shift one match past
// the agent, which a repeated search recovers (ruling R15).
func searchContacts(contacts *service.ContactService) func(context.Context, mcp.ReadEnv, searchInput) (mcp.Page[foundContact], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in searchInput) (mcp.Page[foundContact], error) {
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = decodeCursor(in.Cursor); err != nil {
				return mcp.Page[foundContact]{}, &mcp.ToolError{Code: "invalid_cursor", Message: "cursor is not a next_cursor from search_contacts. Pass one unchanged with the same query, or omit cursor for the first page."}
			}
		}
		size := in.Size()
		// The total ListContactsPage counts is not returned: no tool returns
		// totals across the CRM (MCP-008).
		rows, _, err := contacts.ListContactsPage(ctx, repository.ListContactsParams{
			Query:  in.Query,
			Limit:  int32(size + 1),
			Offset: int32(offset),
		})
		if err != nil {
			return mcp.Page[foundContact]{}, err
		}

		page := mcp.Page[foundContact]{Items: make([]foundContact, 0, min(len(rows), size))}
		if len(rows) > size {
			rows = rows[:size]
			page.NextCursor = encodeCursor(offset + size)
		}
		for _, c := range rows {
			item := foundContact{ID: c.ID, FullName: mcp.ListText(c.FullName), LastContacted: c.LastContacted}
			if c.Location != nil {
				location := mcp.ListText(*c.Location)
				item.Location = &location
			}
			if m := c.PrimaryMethod; m != nil {
				item.PrimaryMethod = &foundMethod{ID: m.ID, Type: m.Type, Value: mcp.ListText(m.Value), IsPrimary: m.IsPrimary}
			}
			page.Items = append(page.Items, item)
		}
		return page, nil
	}
}

func encodeCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeCursor(s string) (int, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return 0, err
	}
	// 30 bits keeps the offset and the page after it inside the int32 the
	// query takes.
	offset, err := strconv.ParseUint(string(b), 10, 30)
	if err != nil {
		return 0, err
	}
	return int(offset), nil
}

type getContactInput struct {
	mcp.Call
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
}

// profile is one contact as get_contact returns it: its profile fields and
// methods, and its household with the mailing address. Notes, facts,
// interactions and holiday cards each have their own tools.
type profile struct {
	ID            uuid.UUID  `json:"id"`
	FullName      string     `json:"full_name"`
	Methods       []method   `json:"methods"`
	Cadence       *string    `json:"cadence,omitempty"`
	ContactBy     *string    `json:"contact_by,omitempty"`
	LastContacted *time.Time `json:"last_contacted,omitempty"`
	Location      *string    `json:"location,omitempty"`
	Birthday      *string    `json:"birthday,omitempty"`
	HowMet        *string    `json:"how_met,omitempty"`
	Household     *household `json:"household,omitempty"`
}

type household struct {
	ID           uuid.UUID `json:"id"`
	EnvelopeName string    `json:"envelope_name"`
	Address      *address  `json:"address,omitempty"`
}

// address is a household's mailing address, each line as stored.
type address struct {
	Address1 string `json:"address_1,omitempty"`
	Address2 string `json:"address_2,omitempty"`
	City     string `json:"city,omitempty"`
	State    string `json:"state,omitempty"`
	Zip      string `json:"zip,omitempty"`
	Country  string `json:"country,omitempty"`
}

func getContact(contacts *service.ContactService, households *service.HouseholdService) func(context.Context, mcp.ReadEnv, getContactInput) (profile, error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in getContactInput) (profile, error) {
		c, err := contacts.GetContact(ctx, in.ContactID)
		if errors.Is(err, db.ErrNotFound) {
			return profile{}, ErrContactNotFound
		}
		if err != nil {
			return profile{}, err
		}
		h, err := households.GetContactHousehold(ctx, in.ContactID)
		if errors.Is(err, db.ErrNotFound) {
			return profile{}, ErrContactNotFound
		}
		if err != nil {
			return profile{}, err
		}

		out := profile{
			ID: c.ID, FullName: c.FullName, Methods: make([]method, len(c.Methods)),
			Cadence: c.Cadence, ContactBy: date(c.ContactBy), LastContacted: c.LastContacted,
			Location: c.Location, Birthday: date(c.Birthday), HowMet: c.HowMet,
		}
		for i, m := range c.Methods {
			out.Methods[i] = toMethod(m)
		}
		if d := h.Household; d != nil {
			out.Household = &household{ID: d.ID, EnvelopeName: d.EnvelopeName}
			if a := (address{
				Address1: d.Address.Address1, Address2: d.Address.Address2, City: d.Address.City,
				State: d.Address.State, Zip: d.Address.Zip, Country: d.Address.Country,
			}); a != (address{}) {
				out.Household.Address = &a
			}
		}
		return out, nil
	}
}

// date formats a DATE column's value, which carries no time of day.
func date(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format(time.DateOnly)
	return &s
}
