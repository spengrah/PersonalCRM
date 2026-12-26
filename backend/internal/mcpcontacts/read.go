package mcpcontacts

import (
	"context"
	"errors"
	"fmt"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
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
// (CON-023, CON-068: relevance, then name, then id). The cursor carries the next
// page's offset; a contact deleted between two pages can shift one match past
// the agent, which a repeated search recovers (ruling R15).
func searchContacts(contacts *service.ContactService) func(context.Context, mcp.ReadEnv, searchInput) (mcp.Page[foundContact], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in searchInput) (mcp.Page[foundContact], error) {
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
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
			page.NextCursor = mcp.EncodeOffset(offset + size)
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

const (
	maxGetContactIDs        = 25
	defaultDueWithinDays    = 7
	defaultBirthdayDays     = 30
	maxWithinDays           = 365
	placeholderBirthdayYear = 1900
)

type getContactInput struct {
	mcp.Call
	ContactID  *uuid.UUID  `json:"contact_id,omitempty" jsonschema:"One contact's id, from search_contacts or list_contacts. Give this or contact_ids."`
	ContactIDs []uuid.UUID `json:"contact_ids,omitempty" jsonschema:"1 to 25 contact ids to read in one call. Give this or contact_id."`
}

// profile is one contact as get_contact returns it: its profile fields and
// methods, and its household with the mailing address. Unset profile fields
// serialize explicitly as JSON null. Notes, facts, interactions and holiday
// cards each have their own tools.
type profile struct {
	ID            uuid.UUID  `json:"id"`
	FullName      string     `json:"full_name"`
	Methods       []method   `json:"methods"`
	Cadence       *string    `json:"cadence"`
	ContactBy     *string    `json:"contact_by"`
	LastContacted *time.Time `json:"last_contacted"`
	Location      *string    `json:"location"`
	Birthday      *string    `json:"birthday"`
	HowMet        *string    `json:"how_met"`
	Household     *Household `json:"household"`
}

// multiProfileResult is get_contact's result when contact_ids is passed.
type multiProfileResult struct {
	Contacts []profile   `json:"contacts"`
	NotFound []uuid.UUID `json:"not_found"`
}

// Household is a household as every MCP tool returns it: its envelope name
// and mailing address, the address omitted when every line is empty.
type Household struct {
	ID           uuid.UUID `json:"id"`
	EnvelopeName string    `json:"envelope_name"`
	Address      *Address  `json:"address,omitempty"`
}

// Address is a household's mailing address, each line as stored.
type Address struct {
	Address1 string `json:"address_1,omitempty"`
	Address2 string `json:"address_2,omitempty"`
	City     string `json:"city,omitempty"`
	State    string `json:"state,omitempty"`
	Zip      string `json:"zip,omitempty"`
	Country  string `json:"country,omitempty"`
}

// ToHousehold is h as the MCP tools return it.
func ToHousehold(h service.Household) Household {
	out := Household{ID: h.ID, EnvelopeName: h.EnvelopeName}
	if a := (Address{
		Address1: h.Address.Address1, Address2: h.Address.Address2, City: h.Address.City,
		State: h.Address.State, Zip: h.Address.Zip, Country: h.Address.Country,
	}); a != (Address{}) {
		out.Address = &a
	}
	return out
}

func toProfile(c *repository.Contact, h *service.Household) profile {
	out := profile{
		ID: c.ID, FullName: c.FullName, Methods: make([]method, len(c.Methods)),
		Cadence: c.Cadence, ContactBy: date(c.ContactBy), LastContacted: c.LastContacted,
		Location: c.Location, Birthday: date(c.Birthday), HowMet: c.HowMet,
	}
	for i, m := range c.Methods {
		out.Methods[i] = toMethod(m)
	}
	if h != nil {
		household := ToHousehold(*h)
		out.Household = &household
	}
	return out
}

func getContact(contacts *service.ContactService, households *service.HouseholdService) func(context.Context, mcp.ReadEnv, getContactInput) (any, error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in getContactInput) (any, error) {
		hasSingle := in.ContactID != nil
		hasMulti := in.ContactIDs != nil
		if hasSingle == hasMulti {
			if hasSingle {
				return nil, &mcp.ToolError{Code: "invalid_target", Message: "Give either contact_id or contact_ids, not both."}
			}
			return nil, &mcp.ToolError{Code: "invalid_target", Message: "Give contact_id or contact_ids."}
		}

		if hasSingle {
			c, err := contacts.GetContact(ctx, *in.ContactID)
			if errors.Is(err, db.ErrNotFound) {
				return nil, ErrContactNotFound
			}
			if err != nil {
				return nil, err
			}
			h, err := households.GetContactHousehold(ctx, *in.ContactID)
			if errors.Is(err, db.ErrNotFound) {
				return nil, ErrContactNotFound
			}
			if err != nil {
				return nil, err
			}
			var hh *service.Household
			if h.Household != nil {
				hh = &h.Household.Household
			}
			return toProfile(c, hh), nil
		}

		if len(in.ContactIDs) == 0 || len(in.ContactIDs) > maxGetContactIDs {
			return nil, &mcp.ToolError{
				Code:    "invalid_contact_ids",
				Message: fmt.Sprintf("contact_ids must contain 1 to %d contact ids.", maxGetContactIDs),
			}
		}

		// Deduplicate while preserving caller order.
		seen := make(map[uuid.UUID]struct{}, len(in.ContactIDs))
		uniqueIDs := make([]uuid.UUID, 0, len(in.ContactIDs))
		for _, id := range in.ContactIDs {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			uniqueIDs = append(uniqueIDs, id)
		}

		byID, err := contacts.GetContactsByIDs(ctx, uniqueIDs)
		if err != nil {
			return nil, err
		}
		foundIDs := make([]uuid.UUID, 0, len(byID))
		for _, id := range uniqueIDs {
			if _, ok := byID[id]; ok {
				foundIDs = append(foundIDs, id)
			}
		}
		householdsByContact, err := households.GetContactsHouseholds(ctx, foundIDs)
		if err != nil {
			return nil, err
		}

		res := multiProfileResult{
			Contacts: make([]profile, 0, len(foundIDs)),
			NotFound: make([]uuid.UUID, 0, len(uniqueIDs)-len(foundIDs)),
		}
		for _, id := range uniqueIDs {
			c, ok := byID[id]
			if !ok {
				res.NotFound = append(res.NotFound, id)
				continue
			}
			var hh *service.Household
			if h, hasH := householdsByContact[id]; hasH {
				hh = &h
			}
			res.Contacts = append(res.Contacts, toProfile(c, hh))
		}
		return res, nil
	}
}

type listContactsInput struct {
	mcp.Call
	mcp.PageInput
	CadenceFilter  string `json:"cadence_filter,omitempty" jsonschema:"Filter by cadence: has_cadence or no_cadence."`
	FollowupFilter string `json:"followup_filter,omitempty" jsonschema:"Filter by awaiting-reply follow-up state: has_followup or no_followup."`
	Due            string `json:"due,omitempty" jsonschema:"Filter by due state against today: overdue (contact_by < today), due_soon (today <= contact_by <= today + within_days), or due (contact_by <= today + within_days)."`
	WithinDays     *int   `json:"within_days,omitempty" jsonschema:"Day window for due_soon and due filters, 1 to 365; default 7."`
	Sort           string `json:"sort,omitempty" jsonschema:"Sort field: name, location, birthday, last_contacted, last_response_at, contact_by, or cadence (asc puts no-cadence first and weekly last; use desc for most frequent first). Defaults to contact_by when due is set, otherwise name."`
	Order          string `json:"order,omitempty" jsonschema:"Sort direction: asc or desc. Default asc."`
}

// listedContact is one list_contacts item with outreach-planning fields.
type listedContact struct {
	ID            uuid.UUID    `json:"id"`
	FullName      mcp.Text     `json:"full_name"`
	PrimaryMethod *foundMethod `json:"primary_method,omitempty"`
	Cadence       *string      `json:"cadence,omitempty"`
	ContactBy     *string      `json:"contact_by,omitempty"`
	LastContacted *time.Time   `json:"last_contacted,omitempty"`
	Location      *mcp.Text    `json:"location,omitempty"`
	AwaitingReply bool         `json:"awaiting_reply"`
}

func validateListContactsInput(in listContactsInput) (sortField, sortOrder string, withinDays int, err error) {
	switch in.CadenceFilter {
	case "", "has_cadence", "no_cadence":
	default:
		return "", "", 0, &mcp.ToolError{Code: "invalid_filter", Message: fmt.Sprintf("cadence_filter %q is invalid. Use has_cadence or no_cadence.", in.CadenceFilter)}
	}
	switch in.FollowupFilter {
	case "", "has_followup", "no_followup":
	default:
		return "", "", 0, &mcp.ToolError{Code: "invalid_filter", Message: fmt.Sprintf("followup_filter %q is invalid. Use has_followup or no_followup.", in.FollowupFilter)}
	}
	switch in.Due {
	case "", "overdue", "due_soon", "due":
	default:
		return "", "", 0, &mcp.ToolError{Code: "invalid_filter", Message: fmt.Sprintf("due %q is invalid. Use overdue, due_soon, or due.", in.Due)}
	}
	withinDays = defaultDueWithinDays
	if in.WithinDays != nil {
		if *in.WithinDays < 1 || *in.WithinDays > maxWithinDays {
			return "", "", 0, &mcp.ToolError{Code: "invalid_within_days", Message: fmt.Sprintf("within_days must be between 1 and %d.", maxWithinDays)}
		}
		withinDays = *in.WithinDays
	}
	switch in.Sort {
	case "":
		if in.Due != "" {
			sortField = "contact_by"
		} else {
			sortField = "name"
		}
	case "name", "location", "birthday", "last_contacted", "last_response_at", "contact_by", "cadence":
		sortField = in.Sort
	default:
		return "", "", 0, &mcp.ToolError{Code: "invalid_sort", Message: fmt.Sprintf("sort %q is invalid. Use name, location, birthday, last_contacted, last_response_at, contact_by, or cadence.", in.Sort)}
	}
	switch in.Order {
	case "":
		sortOrder = "asc"
	case "asc", "desc":
		sortOrder = in.Order
	default:
		return "", "", 0, &mcp.ToolError{Code: "invalid_order", Message: fmt.Sprintf("order %q is invalid. Use asc or desc.", in.Order)}
	}
	return sortField, sortOrder, withinDays, nil
}

func listContacts(contacts *service.ContactService) func(context.Context, mcp.ReadEnv, listContactsInput) (mcp.Page[listedContact], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listContactsInput) (mcp.Page[listedContact], error) {
		sortField, sortOrder, withinDays, err := validateListContactsInput(in)
		if err != nil {
			return mcp.Page[listedContact]{}, err
		}
		offset := 0
		if in.Cursor != "" {
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
				return mcp.Page[listedContact]{}, &mcp.ToolError{Code: "invalid_cursor", Message: "cursor is not a next_cursor from list_contacts. Pass one unchanged with the same filters and sort, or omit cursor for the first page."}
			}
		}
		size := in.Size()
		now := accelerated.GetCurrentTime()
		today := cadence.Today(now)

		rows, err := contacts.ListContacts(ctx, repository.ListContactsParams{
			AsOfDate:       today,
			Limit:          int32(size + 1),
			Offset:         int32(offset),
			Sort:           sortField,
			Order:          sortOrder,
			CadenceFilter:  in.CadenceFilter,
			FollowupFilter: in.FollowupFilter,
			DueFilter:      in.Due,
			DueThrough:     today.AddDate(0, 0, withinDays),
		})
		if err != nil {
			return mcp.Page[listedContact]{}, err
		}

		page := mcp.Page[listedContact]{Items: make([]listedContact, 0, min(len(rows), size))}
		if len(rows) > size {
			rows = rows[:size]
			page.NextCursor = mcp.EncodeOffset(offset + size)
		}
		for _, c := range rows {
			item := listedContact{
				ID:            c.ID,
				FullName:      mcp.ListText(c.FullName),
				Cadence:       c.Cadence,
				ContactBy:     date(c.ContactBy),
				LastContacted: c.LastContacted,
				AwaitingReply: cadence.IsAwaitingReply(c.LastOutreachAt, c.LastResponseAt, c.AwaitingReplyUntil, now),
			}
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

type listBirthdaysInput struct {
	mcp.Call
	mcp.PageInput
	WithinDays *int `json:"within_days,omitempty" jsonschema:"Days from today to look ahead, 1 to 365; default 30."`
}

type upcomingBirthday struct {
	ContactID      uuid.UUID `json:"contact_id"`
	FullName       mcp.Text  `json:"full_name"`
	Birthday       string    `json:"birthday"`
	BirthYearKnown bool      `json:"birth_year_known"`
	NextBirthday   string    `json:"next_birthday"`
	DaysUntil      int       `json:"days_until"`
}

func formatUpcomingBirthday(b time.Time) (formatted string, yearKnown bool) {
	if b.Year() == placeholderBirthdayYear {
		return b.Format("01-02"), false
	}
	return b.Format(time.DateOnly), true
}

func listBirthdays(contacts *service.ContactService) func(context.Context, mcp.ReadEnv, listBirthdaysInput) (mcp.Page[upcomingBirthday], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listBirthdaysInput) (mcp.Page[upcomingBirthday], error) {
		withinDays := defaultBirthdayDays
		if in.WithinDays != nil {
			if *in.WithinDays < 1 || *in.WithinDays > maxWithinDays {
				return mcp.Page[upcomingBirthday]{}, &mcp.ToolError{
					Code:    "invalid_within_days",
					Message: fmt.Sprintf("within_days must be between 1 and %d.", maxWithinDays),
				}
			}
			withinDays = *in.WithinDays
		}
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
				return mcp.Page[upcomingBirthday]{}, &mcp.ToolError{Code: "invalid_cursor", Message: "cursor is not a next_cursor from list_birthdays. Pass one unchanged with the same within_days, or omit cursor for the first page."}
			}
		}
		size := in.Size()

		rows, err := contacts.ListUpcomingBirthdays(ctx, int32(withinDays), int32(size+1), int32(offset))
		if err != nil {
			return mcp.Page[upcomingBirthday]{}, err
		}

		page := mcp.Page[upcomingBirthday]{Items: make([]upcomingBirthday, 0, min(len(rows), size))}
		if len(rows) > size {
			rows = rows[:size]
			page.NextCursor = mcp.EncodeOffset(offset + size)
		}
		for _, r := range rows {
			bday, yearKnown := formatUpcomingBirthday(r.Birthday)
			page.Items = append(page.Items, upcomingBirthday{
				ContactID:      r.ContactID,
				FullName:       mcp.ListText(r.FullName),
				Birthday:       bday,
				BirthYearKnown: yearKnown,
				NextBirthday:   r.NextBirthday.Format(time.DateOnly),
				DaysUntil:      r.DaysUntil,
			})
		}
		return page, nil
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
