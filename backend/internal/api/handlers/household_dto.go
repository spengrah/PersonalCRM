package handlers

// Wire types for households and holiday cards. tygo generates the frontend's
// types from this file (backend/tygo.yaml).

// MailingAddress is a structured mailing address. A household has an address
// when Address1 and City are both set.
type MailingAddress struct {
	Address1 string `json:"address_1" validate:"max=255"`
	Address2 string `json:"address_2" validate:"max=255"`
	City     string `json:"city" validate:"max=255"`
	State    string `json:"state" validate:"max=100"`
	Zip      string `json:"zip" validate:"max=50"`
	Country  string `json:"country" validate:"max=100"`
}

// HouseholdMemberResponse is a contact in a household.
type HouseholdMemberResponse struct {
	ContactID string `json:"contact_id"`
	FullName  string `json:"full_name"`
	Location  string `json:"location"`
}

// StaleLocationResponse is a member whose Location names a different city
// than the household's address.
type StaleLocationResponse struct {
	ContactID string `json:"contact_id"`
	FullName  string `json:"full_name"`
	Location  string `json:"location"`
}

// RelatedContactResponse is a contact outside the household related to a
// member. Relation is what the contact is to the member.
type RelatedContactResponse struct {
	ContactID  string `json:"contact_id"`
	FullName   string `json:"full_name"`
	Relation   string `json:"relation" tstype:"'partner_of' | 'parent_of' | 'child_of'"`
	MemberID   string `json:"member_id"`
	MemberName string `json:"member_name"`
	// EnvelopeName names the household the contact belongs to now, which
	// adding it moves it out of; null when it belongs to none.
	EnvelopeName *string `json:"envelope_name"`
}

// HolidayCardStateResponse is a household's card state for one year.
type HolidayCardStateResponse struct {
	Year     int  `json:"year"`
	Sending  bool `json:"sending"`
	Sent     bool `json:"sent"`
	Received bool `json:"received"`
}

// HouseholdResponse is a household as the editor and the contact page read
// it. LocationLabel is the Location the editor offers ("City, State"), empty
// when the address has no city. History is newest first.
type HouseholdResponse struct {
	ID            string                     `json:"id"`
	EnvelopeName  string                     `json:"envelope_name"`
	Address       MailingAddress             `json:"address"`
	HasAddress    bool                       `json:"has_address"`
	Contacts      []HouseholdMemberResponse  `json:"contacts"`
	Stale         []StaleLocationResponse    `json:"stale"`
	LocationLabel string                     `json:"location_label"`
	Suggestions   []RelatedContactResponse   `json:"suggestions"`
	History       []HolidayCardStateResponse `json:"history"`
}

// HouseholdRequest creates or rewrites a household. ContactIDs is the whole
// membership; a listed contact in another household moves to this one.
type HouseholdRequest struct {
	EnvelopeName string         `json:"envelope_name" validate:"required,max=255"`
	Address      MailingAddress `json:"address"`
	ContactIDs   []string       `json:"contact_ids" validate:"max=50,dive,uuid"`
	// SendingYear makes the household Sending for that year in the same
	// transaction that creates or saves it.
	SendingYear *int `json:"sending_year,omitempty"`
}

// AdoptLocationRequest names the Location the editor offered. The server sets
// it only while it is still the household address's city.
type AdoptLocationRequest struct {
	Location string `json:"location" validate:"required"`
}

// ContactHouseholdResponse is the household a contact belongs to, null when
// it belongs to none. Card is that household's effective card state for the
// server's current year, the contact page's card year; a contact with no
// household is not Sending, Sent or Received.
type ContactHouseholdResponse struct {
	Household *HouseholdResponse      `json:"household"`
	Card      HolidayCardStateResponse `json:"card"`
}

// HolidayCardRowResponse is one household on a year's list.
type HolidayCardRowResponse struct {
	HouseholdID      string                    `json:"household_id"`
	EnvelopeName     string                    `json:"envelope_name"`
	Contacts         []HouseholdMemberResponse `json:"contacts"`
	Address          MailingAddress            `json:"address"`
	HasAddress       bool                      `json:"has_address"`
	Stale            []StaleLocationResponse   `json:"stale"`
	LastYearSent     bool                      `json:"last_year_sent"`
	LastYearReceived bool                      `json:"last_year_received"`
	Sending          bool                      `json:"sending"`
	Sent             bool                      `json:"sent"`
	Received         bool                      `json:"received"`
}

// HolidayCardTotalsResponse are the year's counts. Addressed counts Sending
// households with an address, which is how many Mark all sent marks.
type HolidayCardTotalsResponse struct {
	Sending   int `json:"sending"`
	Addressed int `json:"addressed"`
	Sent      int `json:"sent"`
	Received  int `json:"received"`
}

// HolidayCardYearResponse is one year's list.
type HolidayCardYearResponse struct {
	Year        int                       `json:"year"`
	CurrentYear int                       `json:"current_year"`
	Totals      HolidayCardTotalsResponse `json:"totals"`
	Rows        []HolidayCardRowResponse  `json:"rows"`
}

// HolidayCardPatchRequest changes a household's card state for a year. An
// omitted field keeps its value.
type HolidayCardPatchRequest struct {
	Sending  *bool `json:"sending,omitempty"`
	Sent     *bool `json:"sent,omitempty"`
	Received *bool `json:"received,omitempty"`
}

// HolidayCardLogReceivedRequest logs a card someone sent. Name exactly one of
// a household or a contact.
type HolidayCardLogReceivedRequest struct {
	HouseholdID *string `json:"household_id,omitempty" validate:"omitempty,uuid"`
	ContactID   *string `json:"contact_id,omitempty" validate:"omitempty,uuid"`
}

// HolidayCardLogReceivedResponse names the household the card was logged on.
type HolidayCardLogReceivedResponse struct {
	HouseholdID string `json:"household_id"`
}

// HolidayCardMarkAllSentResponse reports how many households were marked.
type HolidayCardMarkAllSentResponse struct {
	Marked int64 `json:"marked"`
}

// HolidayCardExportOmissionResponse is a Sending household the export left out.
type HolidayCardExportOmissionResponse struct {
	HouseholdID  string `json:"household_id"`
	EnvelopeName string `json:"envelope_name"`
	Reason       string `json:"reason" tstype:"'no_mailing_address'"`
}

// HolidayCardExportWarningResponse is an exported household with a stale
// address.
type HolidayCardExportWarningResponse struct {
	HouseholdID  string                  `json:"household_id"`
	EnvelopeName string                  `json:"envelope_name"`
	Stale        []StaleLocationResponse `json:"stale"`
}

// HolidayCardExportResponse carries the CSV and the export report.
type HolidayCardExportResponse struct {
	Filename string                              `json:"filename"`
	CSV      string                              `json:"csv"`
	Exported int                                 `json:"exported"`
	LeftOut  []HolidayCardExportOmissionResponse `json:"left_out"`
	Warnings []HolidayCardExportWarningResponse  `json:"warnings"`
}

// HouseholdMatchResponse is a household the search matched. LocationLabel is
// its address's "City, State", empty when the address has no city.
type HouseholdMatchResponse struct {
	ID            string                    `json:"id"`
	EnvelopeName  string                    `json:"envelope_name"`
	LocationLabel string                    `json:"location_label"`
	Contacts      []HouseholdMemberResponse `json:"contacts"`
}

// ContactHouseholdMatchResponse is a contact the search matched, with the
// household it belongs to, if any.
type ContactHouseholdMatchResponse struct {
	ID           string  `json:"id"`
	FullName     string  `json:"full_name"`
	HouseholdID  *string `json:"household_id"`
	EnvelopeName *string `json:"envelope_name"`
}

// HouseholdSearchResponse is the household and contact search result.
type HouseholdSearchResponse struct {
	Households []HouseholdMatchResponse        `json:"households"`
	Contacts   []ContactHouseholdMatchResponse `json:"contacts"`
}
