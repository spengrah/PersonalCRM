// Package mcphouseholds holds the MCP server's household and holiday card
// tools: get_holiday_cards, list_holiday_cards, export_holiday_cards and
// search_households read households and card lists, and set_mailing_address,
// create_household, update_household, set_holiday_card and mark_all_cards_sent
// write through HouseholdService's caller-transaction variants, which clear
// no field and remove no member.
package mcphouseholds

import (
	"context"
	"errors"
	"fmt"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// HouseholdTools is the household tools' registration group (arc section 4).
// It panics when households is nil.
func HouseholdTools(households *service.HouseholdService) []mcp.Tool {
	if households == nil {
		panic("mcphouseholds: HouseholdTools needs the household service")
	}
	return []mcp.Tool{
		mcp.Read("get_holiday_cards",
			"Read a household's holiday card state, by contact_id or household_id: the household, its mailing address, and per year sending_choice (what was set; null when never set, and then sending follows whether Spencer sent a card the year before), sending (whether Spencer sends a card that year), sent (Spencer sent it) and received (they sent one).",
			mcp.RequiresPermission(mcp.PermissionCRMRead), getHolidayCards(households)),
		mcp.Read("list_holiday_cards",
			"List a year's holiday card households, ordered by envelope name. Filter by sending (Spencer is sending), needs_address (sending with no mailing address or a stale address), or received_not_sending (they sent and Spencer is not sending); omit filter for every household on that year's list. Omit year for the current year.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listHolidayCards(households)),
		mcp.Read("export_holiday_cards",
			"Export a year's holiday card mailing list as a CSV for uploading to a card printer, together with left_out (sending households with no mailing address) and warnings (exported households whose address may be stale). Raise any left_out or warnings households with Spencer before uploading the CSV. Omit year for the current year.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), exportHolidayCards(households)),
		mcp.Read("search_households",
			"Find households whose envelope name or a member's name contains query, ordered by envelope name. Returns each household's id, envelope_name, members and location_label. Pass an id to get_holiday_cards or update_household.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), searchHouseholds(households)),
		mcp.Write("set_holiday_card",
			"Change a household's holiday card state for a year: sending, sent, or received. With contact_id instead of household_id, only received: true can be set, which creates a one-person household for a contact in none. sent: true needs sending. Turning sending off while sent is true needs sent: false in the same call.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, setHolidayCard(households)),
		mcp.Standalone(mcp.Write("mark_all_cards_sent",
			"Mark sent: true for every household that is sending for the year, has a mailing address, and is not yet marked sent. Returns the households changed so you can confirm what was marked; revert_call can undo the whole call. Cannot run inside batch. Omit year for the current year.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, markAllCardsSent(households))),
		mcp.Write("set_mailing_address",
			"Set address lines of a contact's mailing address, which is its household's: every member shares it, and the result names them. A contact in no household gets a one-person household. Lines you leave out keep their values; none can be cleared. To rename or add members, use update_household.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, setMailingAddress(households)),
		mcp.Write("create_household",
			"Create a household: the name on the envelope, optionally an address, and contacts. A contact in another household moves to this one.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, createHousehold(households)),
		mcp.Write("update_household",
			"Change a household's envelope name or address lines, or add contacts to it. Fields you leave out keep their values; none can be cleared, and no member is removed. An added contact in another household moves to this one.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, updateHousehold(households)),
	}
}

var errHouseholdNotFound = &mcp.ToolError{
	Code:    "household_not_found",
	Message: "No household has that household_id. Read the contact's household id with get_contact or get_holiday_cards.",
}

// householdError turns a household service refusal into a tool error, with
// notFound answering db.ErrNotFound, and passes any other error through.
func householdError(err error, notFound *mcp.ToolError) error {
	var blank *service.BlankHouseholdFieldError
	switch {
	case errors.Is(err, db.ErrNotFound):
		return notFound
	case errors.As(err, &blank):
		return &mcp.ToolError{Code: "empty_value", Message: fmt.Sprintf("%s is empty. Give a value, or leave %s out to keep it; no field can be cleared.", blank.Field, blank.Field)}
	case errors.Is(err, service.ErrHouseholdUnknownContacts):
		return &mcp.ToolError{Code: "contact_not_found", Message: "A listed contact does not exist or was deleted or merged. Find each contact with search_contacts and use the ids it returns."}
	case errors.Is(err, service.ErrHolidayCardYearOutOfRange):
		return &mcp.ToolError{Code: "invalid_year", Message: "year must be from 1900 to the current year."}
	case errors.Is(err, service.ErrHolidayCardNotSending):
		return &mcp.ToolError{Code: "not_sending", Message: "sent: true needs the household to be sending a card that year. Set sending: true in the same call."}
	case errors.Is(err, service.ErrSendingOffWhileSent):
		return &mcp.ToolError{Code: "sent_recorded", Message: "sent is recorded for this year. To turn sending off, also set sent: false in the same call."}
	}
	return err
}

// addressInput is the address lines a call gives; a line left out keeps its
// value.
type addressInput struct {
	Address1 *string `json:"address_1,omitempty" jsonschema:"Street address."`
	Address2 *string `json:"address_2,omitempty" jsonschema:"Apartment, suite or unit."`
	City     *string `json:"city,omitempty"`
	State    *string `json:"state,omitempty" jsonschema:"State, province or region."`
	Zip      *string `json:"zip,omitempty" jsonschema:"Postal code."`
	Country  *string `json:"country,omitempty"`
}

func (a addressInput) patch() service.AddressPatch {
	return service.AddressPatch{Address1: a.Address1, Address2: a.Address2, City: a.City, State: a.State, Zip: a.Zip, Country: a.Country}
}

func (a addressInput) empty() bool { return a.patch() == service.AddressPatch{} }

// member is a live contact in a household.
type member struct {
	ID       uuid.UUID `json:"id"`
	FullName string    `json:"full_name"`
}

func toMembers(ms []service.HouseholdMember, except uuid.UUID) []member {
	out := make([]member, 0, len(ms))
	for _, m := range ms {
		if m.ContactID != except {
			out = append(out, member{ID: m.ContactID, FullName: m.FullName})
		}
	}
	return out
}

// recordHousehold records the household when the write created it, each
// household field the write changed, and each contact it put in the
// household.
func recordHousehold(env mcp.WriteEnv, w *service.HouseholdWrite) {
	if w.Created {
		recordCreatedHousehold(env, w.Household)
	}
	for _, f := range w.Fields {
		env.Record(mcp.Change{Entity: mcp.EntityHousehold, EntityID: w.Household.ID, Field: f.Field, Previous: f.Previous, Current: f.Current})
	}
	recordMemberships(env, w.Memberships)
}

// recordCreatedHousehold records a household a call created, before any
// membership or card change of it, so revert_call deletes it last.
func recordCreatedHousehold(env mcp.WriteEnv, h service.Household) {
	env.Record(mcp.Change{Entity: mcp.EntityHousehold, EntityID: h.ID, Field: mcp.FieldRow, Current: mcp.HouseholdRowOf(h)})
}

func recordMemberships(env mcp.WriteEnv, changes []service.MembershipChange) {
	for _, m := range changes {
		var previous any
		if m.Previous != nil {
			previous = *m.Previous
		}
		env.Record(mcp.Change{Entity: mcp.EntityHouseholdMember, EntityID: m.ContactID, Field: mcp.FieldHouseholdMemberHouseholdID, Previous: previous, Current: m.Current})
	}
}

type cardsInput struct {
	mcp.Call
	ContactID   *uuid.UUID `json:"contact_id,omitempty" jsonschema:"A contact's id, from search_contacts. Give this or household_id."`
	HouseholdID *uuid.UUID `json:"household_id,omitempty" jsonschema:"A household's id. Give this or contact_id."`
	Year        *int       `json:"year,omitempty" jsonschema:"One year; omit for the current year and the two before it."`
}

// card is a household's card state for one year.
type card struct {
	Year          int   `json:"year"`
	SendingChoice *bool `json:"sending_choice"`
	Sending       bool  `json:"sending"`
	Sent          bool  `json:"sent"`
	Received      bool  `json:"received"`
}

func toCard(c service.CardState) card {
	return card{Year: c.Year, SendingChoice: c.SendingChoice, Sending: c.Sending, Sent: c.Sent, Received: c.Received}
}

// holidayCards is get_holiday_cards' result. Household is omitted, and Cards
// empty, for a contact in no household.
type holidayCards struct {
	Household *mcpcontacts.Household `json:"household,omitempty"`
	Cards     []card                 `json:"cards"`
}

var errOneTarget = &mcp.ToolError{Code: "invalid_target", Message: "Give exactly one of contact_id and household_id."}

func getHolidayCards(households *service.HouseholdService) func(context.Context, mcp.ReadEnv, cardsInput) (holidayCards, error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in cardsInput) (holidayCards, error) {
		years := households.RecentCardYears()
		if in.Year != nil {
			years = []int{*in.Year}
		}
		var read *service.HouseholdCards
		var err error
		switch {
		case (in.ContactID == nil) == (in.HouseholdID == nil):
			return holidayCards{}, errOneTarget
		case in.ContactID != nil:
			read, err = households.GetContactCards(ctx, *in.ContactID, years)
			err = householdError(err, mcpcontacts.ErrContactNotFound)
		default:
			read, err = households.GetHouseholdCards(ctx, *in.HouseholdID, years)
			err = householdError(err, errHouseholdNotFound)
		}
		if err != nil {
			return holidayCards{}, err
		}
		out := holidayCards{Cards: make([]card, len(read.Cards))}
		if read.Household != nil {
			h := mcpcontacts.ToHousehold(*read.Household)
			out.Household = &h
		}
		for i, c := range read.Cards {
			out.Cards[i] = toCard(c)
		}
		return out, nil
	}
}

type setCardInput struct {
	mcp.WriteCall
	HouseholdID *uuid.UUID `json:"household_id,omitempty" jsonschema:"The household's id, from get_holiday_cards. Give this or contact_id."`
	ContactID   *uuid.UUID `json:"contact_id,omitempty" jsonschema:"A contact's id, to record received: true only. Give this or household_id."`
	Year        int        `json:"year"`
	Sending     *bool      `json:"sending,omitempty" jsonschema:"Whether Spencer sends a card this year."`
	Sent        *bool      `json:"sent,omitempty" jsonschema:"Whether Spencer sent the card."`
	Received    *bool      `json:"received,omitempty" jsonschema:"Whether they sent Spencer a card."`
}

// cardResult is the card state set_holiday_card left.
type cardResult struct {
	HouseholdID uuid.UUID `json:"household_id"`
	card
}

func setHolidayCard(households *service.HouseholdService) func(context.Context, mcp.WriteEnv, setCardInput) (cardResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in setCardInput) (cardResult, error) {
		var w service.CardWrite
		var err error
		switch {
		case (in.ContactID == nil) == (in.HouseholdID == nil):
			return cardResult{}, errOneTarget
		case in.ContactID != nil:
			if in.Sending != nil || in.Sent != nil || in.Received == nil || !*in.Received {
				return cardResult{}, &mcp.ToolError{Code: "contact_received_only", Message: "With contact_id, only received: true can be set. For sending or sent, use the household_id from get_holiday_cards."}
			}
			w, err = households.LogReceivedTx(ctx, env.Tx, in.Year, *in.ContactID)
			err = householdError(err, mcpcontacts.ErrContactNotFound)
		default:
			if in.Sending == nil && in.Sent == nil && in.Received == nil {
				return cardResult{}, &mcp.ToolError{Code: "nothing_to_change", Message: "Give sending, sent, received, or several."}
			}
			w, err = households.SetCardTx(ctx, env.Tx, *in.HouseholdID, in.Year, service.CardPatch{Sending: in.Sending, Sent: in.Sent, Received: in.Received})
			err = householdError(err, errHouseholdNotFound)
		}
		if err != nil {
			return cardResult{}, err
		}
		if w.Created != nil {
			recordCreatedHousehold(env, *w.Created)
		}
		if w.CardCreated {
			env.Record(mcp.Change{Entity: mcp.EntityHolidayCard, EntityID: w.HouseholdID, Field: mcp.FieldRow, Current: mcp.CardRow{Year: in.Year}})
		}
		for _, c := range w.Changes {
			env.Record(mcp.Change{
				Entity: mcp.EntityHolidayCard, EntityID: w.HouseholdID, Field: c.Field,
				Previous: mcp.CardValue{Year: in.Year, Value: c.Previous}, Current: mcp.CardValue{Year: in.Year, Value: c.Current},
			})
		}
		recordMemberships(env, w.Memberships)
		return cardResult{HouseholdID: w.HouseholdID, card: toCard(w.Card)}, nil
	}
}

type mailingInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	addressInput
}

// mailingResult is the household whose address set_mailing_address set, and
// the other members who share it; SharedWith is empty when no one does.
type mailingResult struct {
	Household  mcpcontacts.Household `json:"household"`
	SharedWith []member              `json:"shared_with"`
}

var errNoAddressLine = &mcp.ToolError{Code: "nothing_to_change", Message: "Give at least one address line: address_1, address_2, city, state, zip or country."}

func setMailingAddress(households *service.HouseholdService) func(context.Context, mcp.WriteEnv, mailingInput) (mailingResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in mailingInput) (mailingResult, error) {
		if in.empty() {
			return mailingResult{}, errNoAddressLine
		}
		w, err := households.SetContactMailingAddressTx(ctx, env.Tx, in.ContactID, in.patch())
		if err != nil {
			return mailingResult{}, householdError(err, mcpcontacts.ErrContactNotFound)
		}
		recordHousehold(env, w)
		return mailingResult{Household: mcpcontacts.ToHousehold(w.Household), SharedWith: toMembers(w.Members, in.ContactID)}, nil
	}
}

// householdResult is a household and its members, as create_household and
// update_household leave it.
type householdResult struct {
	mcpcontacts.Household
	Members []member `json:"members"`
}

func toHouseholdResult(w *service.HouseholdWrite) householdResult {
	return householdResult{Household: mcpcontacts.ToHousehold(w.Household), Members: toMembers(w.Members, uuid.Nil)}
}

type createInput struct {
	mcp.WriteCall
	EnvelopeName string `json:"envelope_name" jsonschema:"The name on the envelope, such as The Example Family."`
	addressInput
	ContactIDs []uuid.UUID `json:"contact_ids,omitempty" jsonschema:"Contacts to put in the household, from search_contacts."`
}

func createHousehold(households *service.HouseholdService) func(context.Context, mcp.WriteEnv, createInput) (householdResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in createInput) (householdResult, error) {
		w, err := households.CreateHouseholdTx(ctx, env.Tx, in.EnvelopeName, in.patch(), in.ContactIDs)
		if err != nil {
			return householdResult{}, householdError(err, errHouseholdNotFound)
		}
		recordHousehold(env, w)
		return toHouseholdResult(w), nil
	}
}

type updateInput struct {
	mcp.WriteCall
	HouseholdID  uuid.UUID `json:"household_id" jsonschema:"The household's id."`
	EnvelopeName *string   `json:"envelope_name,omitempty" jsonschema:"The new name on the envelope."`
	addressInput
	AddContactIDs []uuid.UUID `json:"add_contact_ids,omitempty" jsonschema:"Contacts to add, from search_contacts. Current members stay."`
}

func updateHousehold(households *service.HouseholdService) func(context.Context, mcp.WriteEnv, updateInput) (householdResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in updateInput) (householdResult, error) {
		if in.EnvelopeName == nil && in.empty() && len(in.AddContactIDs) == 0 {
			return householdResult{}, &mcp.ToolError{Code: "nothing_to_change", Message: "Give envelope_name, an address line, add_contact_ids, or several."}
		}
		w, err := households.PatchHouseholdTx(ctx, env.Tx, in.HouseholdID, service.HouseholdPatch{EnvelopeName: in.EnvelopeName, Address: in.patch()}, in.AddContactIDs)
		if err != nil {
			return householdResult{}, householdError(err, errHouseholdNotFound)
		}
		recordHousehold(env, w)
		return toHouseholdResult(w), nil
	}
}
