package mcphouseholds

import (
	"context"
	"strings"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

const (
	filterSending            = "sending"
	filterNeedsAddress       = "needs_address"
	filterReceivedNotSending = "received_not_sending"
)

type staleLocation struct {
	ContactID uuid.UUID `json:"contact_id"`
	FullName  string    `json:"full_name"`
	Location  string    `json:"location"`
}

func toStale(xs []service.StaleLocation) []staleLocation {
	if len(xs) == 0 {
		return nil
	}
	out := make([]staleLocation, len(xs))
	for i, s := range xs {
		out[i] = staleLocation{ContactID: s.ContactID, FullName: s.FullName, Location: s.Location}
	}
	return out
}

func toAddress(a service.Address) *mcpcontacts.Address {
	out := mcpcontacts.Address{
		Address1: a.Address1, Address2: a.Address2, City: a.City,
		State: a.State, Zip: a.Zip, Country: a.Country,
	}
	if out == (mcpcontacts.Address{}) {
		return nil
	}
	return &out
}

type listCardsInput struct {
	mcp.Call
	mcp.PageInput
	Year   *int   `json:"year,omitempty" jsonschema:"Year from 1900 to the current year; omit for the current year."`
	Filter string `json:"filter,omitempty" jsonschema:"Optional filter: sending, needs_address (no mailing address or stale address), or received_not_sending. Omit for all households on that year's list."`
}

type holidayCardItem struct {
	HouseholdID      uuid.UUID            `json:"household_id"`
	EnvelopeName     mcp.Text             `json:"envelope_name"`
	Members          []member             `json:"members"`
	Address          *mcpcontacts.Address `json:"address,omitempty"`
	HasAddress       bool                 `json:"has_address"`
	Stale            []staleLocation      `json:"stale,omitempty"`
	Sending          bool                 `json:"sending"`
	Sent             bool                 `json:"sent"`
	Received         bool                 `json:"received"`
	LastYearSent     bool                 `json:"last_year_sent"`
	LastYearReceived bool                 `json:"last_year_received"`
}

func matchesCardFilter(row service.HolidayCardRow, filter string) bool {
	switch filter {
	case "":
		return true
	case filterSending:
		return row.Sending
	case filterNeedsAddress:
		return row.Sending && (!row.HasAddress || len(row.Stale) > 0)
	case filterReceivedNotSending:
		return row.Received && !row.Sending
	default:
		return false
	}
}

func listHolidayCards(households *service.HouseholdService) func(context.Context, mcp.ReadEnv, listCardsInput) (mcp.Page[holidayCardItem], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listCardsInput) (mcp.Page[holidayCardItem], error) {
		switch in.Filter {
		case "", filterSending, filterNeedsAddress, filterReceivedNotSending:
		default:
			return mcp.Page[holidayCardItem]{}, &mcp.ToolError{
				Code:    "invalid_filter",
				Message: "filter must be sending, needs_address, or received_not_sending, or omitted for all households.",
			}
		}
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
				return mcp.Page[holidayCardItem]{}, &mcp.ToolError{
					Code:    "invalid_cursor",
					Message: "cursor is not a next_cursor from list_holiday_cards. Pass one unchanged with the same year and filter, or omit cursor for the first page.",
				}
			}
		}
		year := households.CurrentYear()
		if in.Year != nil {
			year = *in.Year
		}
		list, err := households.GetYear(ctx, year)
		if err != nil {
			return mcp.Page[holidayCardItem]{}, householdError(err, errHouseholdNotFound)
		}

		matched := make([]service.HolidayCardRow, 0, len(list.Rows))
		for _, row := range list.Rows {
			if matchesCardFilter(row, in.Filter) {
				matched = append(matched, row)
			}
		}
		if offset >= len(matched) {
			return mcp.Page[holidayCardItem]{Items: []holidayCardItem{}}, nil
		}
		size := in.Size()
		end := min(offset+size, len(matched))
		page := mcp.Page[holidayCardItem]{Items: make([]holidayCardItem, 0, end-offset)}
		if end < len(matched) {
			page.NextCursor = mcp.EncodeOffset(end)
		}
		for _, row := range matched[offset:end] {
			page.Items = append(page.Items, holidayCardItem{
				HouseholdID:      row.HouseholdID,
				EnvelopeName:     mcp.ListText(row.EnvelopeName),
				Members:          toMembers(row.Members, uuid.Nil),
				Address:          toAddress(row.Address),
				HasAddress:       row.HasAddress,
				Stale:            toStale(row.Stale),
				Sending:          row.Sending,
				Sent:             row.Sent,
				Received:         row.Received,
				LastYearSent:     row.LastYearSent,
				LastYearReceived: row.LastYearReceived,
			})
		}
		return page, nil
	}
}

type markAllSentInput struct {
	mcp.WriteCall
	Year *int `json:"year,omitempty" jsonschema:"Year from 1900 to the current year; omit for the current year."`
}

type markedHousehold struct {
	HouseholdID  uuid.UUID `json:"household_id"`
	EnvelopeName string    `json:"envelope_name"`
}

type markAllSentResult struct {
	Year        int               `json:"year"`
	MarkedCount int               `json:"marked_count"`
	Households  []markedHousehold `json:"households"`
}

func markAllCardsSent(households *service.HouseholdService) func(context.Context, mcp.WriteEnv, markAllSentInput) (markAllSentResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in markAllSentInput) (markAllSentResult, error) {
		year := households.CurrentYear()
		if in.Year != nil {
			year = *in.Year
		}
		marked, err := households.MarkAllSentTx(ctx, env.Tx, year)
		if err != nil {
			return markAllSentResult{}, householdError(err, errHouseholdNotFound)
		}
		f, t := false, true
		out := markAllSentResult{
			Year:        year,
			MarkedCount: len(marked),
			Households:  make([]markedHousehold, 0, len(marked)),
		}
		for _, m := range marked {
			if m.CardCreated {
				env.Record(mcp.Change{
					Entity:   mcp.EntityHolidayCard,
					EntityID: m.HouseholdID,
					Field:    mcp.FieldRow,
					Current:  mcp.CardRow{Year: year},
				})
			}
			env.Record(mcp.Change{
				Entity:   mcp.EntityHolidayCard,
				EntityID: m.HouseholdID,
				Field:    mcp.FieldHolidayCardSent,
				Previous: mcp.CardValue{Year: year, Value: &f},
				Current:  mcp.CardValue{Year: year, Value: &t},
			})
			out.Households = append(out.Households, markedHousehold{
				HouseholdID:  m.HouseholdID,
				EnvelopeName: m.EnvelopeName,
			})
		}
		return out, nil
	}
}

type exportCardsInput struct {
	mcp.Call
	Year *int `json:"year,omitempty" jsonschema:"Year from 1900 to the current year; omit for the current year."`
}

type exportOmission struct {
	HouseholdID  uuid.UUID `json:"household_id"`
	EnvelopeName string    `json:"envelope_name"`
	Reason       string    `json:"reason"`
}

type exportWarning struct {
	HouseholdID  uuid.UUID       `json:"household_id"`
	EnvelopeName string          `json:"envelope_name"`
	Stale        []staleLocation `json:"stale"`
}

type exportCardsResult struct {
	Year     int              `json:"year"`
	Filename string           `json:"filename"`
	Exported int              `json:"exported"`
	CSV      string           `json:"csv"`
	LeftOut  []exportOmission `json:"left_out"`
	Warnings []exportWarning  `json:"warnings"`
}

func exportHolidayCards(households *service.HouseholdService) func(context.Context, mcp.ReadEnv, exportCardsInput) (exportCardsResult, error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in exportCardsInput) (exportCardsResult, error) {
		year := households.CurrentYear()
		if in.Year != nil {
			year = *in.Year
		}
		exp, err := households.Export(ctx, year)
		if err != nil {
			return exportCardsResult{}, householdError(err, errHouseholdNotFound)
		}
		leftOut := make([]exportOmission, len(exp.LeftOut))
		for i, o := range exp.LeftOut {
			leftOut[i] = exportOmission{HouseholdID: o.HouseholdID, EnvelopeName: o.EnvelopeName, Reason: o.Reason}
		}
		warnings := make([]exportWarning, len(exp.Warnings))
		for i, w := range exp.Warnings {
			warnings[i] = exportWarning{HouseholdID: w.HouseholdID, EnvelopeName: w.EnvelopeName, Stale: toStale(w.Stale)}
		}
		return exportCardsResult{
			Year:     year,
			Filename: exp.Filename,
			Exported: exp.Exported,
			CSV:      exp.CSV,
			LeftOut:  leftOut,
			Warnings: warnings,
		}, nil
	}
}

type searchHouseholdsInput struct {
	mcp.Call
	mcp.PageInput
	Query string `json:"query" jsonschema:"A household envelope name or member name, or part of one."`
}

type searchedHousehold struct {
	ID            uuid.UUID `json:"id"`
	EnvelopeName  mcp.Text  `json:"envelope_name"`
	Members       []member  `json:"members"`
	LocationLabel string    `json:"location_label,omitempty"`
}

func searchHouseholds(households *service.HouseholdService) func(context.Context, mcp.ReadEnv, searchHouseholdsInput) (mcp.Page[searchedHousehold], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in searchHouseholdsInput) (mcp.Page[searchedHousehold], error) {
		if strings.TrimSpace(in.Query) == "" {
			return mcp.Page[searchedHousehold]{}, &mcp.ToolError{
				Code:    "empty_query",
				Message: "query is empty. Give a household envelope name or member name to search for.",
			}
		}
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
				return mcp.Page[searchedHousehold]{}, &mcp.ToolError{
					Code:    "invalid_cursor",
					Message: "cursor is not a next_cursor from search_households. Pass one unchanged with the same query, or omit cursor for the first page.",
				}
			}
		}
		size := in.Size()
		rows, err := households.SearchHouseholds(ctx, in.Query, int32(size+1), int32(offset))
		if err != nil {
			return mcp.Page[searchedHousehold]{}, err
		}
		page := mcp.Page[searchedHousehold]{Items: make([]searchedHousehold, 0, min(len(rows), size))}
		if len(rows) > size {
			rows = rows[:size]
			page.NextCursor = mcp.EncodeOffset(offset + size)
		}
		for _, h := range rows {
			page.Items = append(page.Items, searchedHousehold{
				ID:            h.ID,
				EnvelopeName:  mcp.ListText(h.EnvelopeName),
				Members:       toMembers(h.Members, uuid.Nil),
				LocationLabel: h.LocationLabel,
			})
		}
		return page, nil
	}
}
