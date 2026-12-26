package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"strings"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Holiday card and household errors. Handlers map each to a status.
var (
	// ErrHolidayCardYearOutOfRange: the year is after the current year or
	// before 1900.
	ErrHolidayCardYearOutOfRange = errors.New("holiday card year out of range")
	// ErrHolidayCardNotSending: I sent was set on a household that is not
	// Sending for the year.
	ErrHolidayCardNotSending = errors.New("household is not sending a card this year")
	// ErrEnvelopeNameRequired: a household's envelope name is blank.
	ErrEnvelopeNameRequired = errors.New("envelope name is required")
	// ErrHouseholdUnknownContacts: a listed contact does not exist or is
	// deleted.
	ErrHouseholdUnknownContacts = errors.New("unknown or deleted contact")
	// ErrHouseholdNoCity: the household's address has no city to offer as a
	// Location.
	ErrHouseholdNoCity = errors.New("household address has no city")
	// ErrNotHouseholdMember: the contact is not a member of the household.
	ErrNotHouseholdMember = errors.New("contact is not a member of the household")
	// ErrLocationOfferChanged: the Location the editor offered is no longer
	// the household address's city.
	ErrLocationOfferChanged = errors.New("the household address's city changed since the Location was offered")
	// ErrLogCardTarget: a logged card names neither or both of a household
	// and a contact.
	ErrLogCardTarget = errors.New("name exactly one of household_id or contact_id")
)

const (
	minHolidayCardYear = 1900
	householdSearchMax = 8
)

// HolidayCardCSVHeader is the export's header row, in order.
var HolidayCardCSVHeader = []string{"Name on Envelope", "Address 1", "Address 2", "City", "State", "Zip", "Country", "Email", "Phone"}

// contactLocationWriter sets a contact's Location through the contact
// knowledge write path. Satisfied by *ContactService.
type contactLocationWriter interface {
	SetLocation(ctx context.Context, contactID uuid.UUID, location string) error
}

// HouseholdService owns households, the mailing address each one holds, and
// per-year holiday card state. Nothing here logs an interaction or touches
// cadence.
type HouseholdService struct {
	database  *db.Database
	locations contactLocationWriter
	now       func() time.Time
}

// NewHouseholdService constructs the service. Every dependency is required.
func NewHouseholdService(database *db.Database, locations contactLocationWriter, now func() time.Time) *HouseholdService {
	if database == nil || locations == nil || now == nil {
		panic("NewHouseholdService: database, locations and now are required")
	}
	return &HouseholdService{database: database, locations: locations, now: now}
}

// Address is a structured mailing address.
type Address struct {
	Address1 string
	Address2 string
	City     string
	State    string
	Zip      string
	Country  string
}

func (a Address) trimmed() Address {
	return Address{
		Address1: strings.TrimSpace(a.Address1), Address2: strings.TrimSpace(a.Address2),
		City: strings.TrimSpace(a.City), State: strings.TrimSpace(a.State),
		Zip: strings.TrimSpace(a.Zip), Country: strings.TrimSpace(a.Country),
	}
}

func (a Address) isEmpty() bool { return a.trimmed() == Address{} }

// cityLabel is the Location the household editor offers for this address:
// "City, State", the city alone when there is no state, and empty when there
// is no city.
func (a Address) cityLabel() string {
	if a.City == "" {
		return ""
	}
	if a.State == "" {
		return a.City
	}
	return a.City + ", " + a.State
}

func addressOf(h *db.Household) Address {
	return Address{Address1: h.Address1, Address2: h.Address2, City: h.City, State: h.State, Zip: h.Zip, Country: h.Country}
}

// Household is a household's envelope name and mailing address.
type Household struct {
	ID           uuid.UUID
	EnvelopeName string
	Address      Address
}

// HouseholdOf is the household h stores.
func HouseholdOf(h *db.Household) Household { return householdOf(h) }

func householdOf(h *db.Household) Household {
	return Household{ID: h.ID, EnvelopeName: h.EnvelopeName, Address: addressOf(h)}
}

// HouseholdMember is a live contact in a household.
type HouseholdMember struct {
	ContactID uuid.UUID
	FullName  string
	Location  string
}

// StaleLocation is a member whose Location names a different city than the
// household's address.
type StaleLocation struct {
	ContactID uuid.UUID
	FullName  string
	Location  string
}

// staleLocations lists the members whose Location does not name the
// address's city. A Location is "City", "City, Region" or a street address
// such as "123 Example St, City, Region"; it names the city when any of its
// comma-separated parts but the last equals the city (the only part, when
// there is one), ignoring case and surrounding space. The last part is the
// region, so a region that matches the address's city never hides a different
// city. A member with no Location, or an address with no city, is never stale.
func staleLocations(city string, members []HouseholdMember) []StaleLocation {
	city = strings.TrimSpace(city)
	if city == "" {
		return nil
	}
	var stale []StaleLocation
	for _, m := range members {
		if strings.TrimSpace(m.Location) == "" || locationNamesCity(m.Location, city) {
			continue
		}
		stale = append(stale, StaleLocation(m))
	}
	return stale
}

func locationNamesCity(location, city string) bool {
	parts := strings.Split(location, ",")
	if len(parts) > 1 {
		parts = parts[:len(parts)-1]
	}
	for _, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part), city) {
			return true
		}
	}
	return false
}

// RelatedContact is a contact outside a household related to one of its
// members. Relation is what the contact is to the member: partner_of,
// parent_of or child_of.
type RelatedContact struct {
	ContactID  uuid.UUID
	FullName   string
	Relation   string
	MemberID   uuid.UUID
	MemberName string
	// HouseholdEnvelopeName names the household the contact belongs to now,
	// which adding it here moves it out of; nil when it belongs to none.
	HouseholdEnvelopeName *string
}

// CardYear is a household's effective card state for one year.
type CardYear struct {
	Year     int
	Sending  bool
	Sent     bool
	Received bool
}

// HouseholdDetail is what the household editor and the contact page read.
type HouseholdDetail struct {
	Household
	HasAddress    bool
	Members       []HouseholdMember
	Stale         []StaleLocation
	LocationLabel string
	Suggestions   []RelatedContact
	History       []CardYear
}

// HouseholdInput is a household as the editor saves it. ContactIDs is the
// whole membership.
type HouseholdInput struct {
	EnvelopeName string
	Address      Address
	ContactIDs   []uuid.UUID
	// SendingYear makes the household Sending for that year in the
	// transaction that creates or saves it.
	SendingYear *int
}

// HolidayCardRow is one household on a year's list.
type HolidayCardRow struct {
	HouseholdID      uuid.UUID
	EnvelopeName     string
	Members          []HouseholdMember
	Address          Address
	HasAddress       bool
	Stale            []StaleLocation
	LastYearSent     bool
	LastYearReceived bool
	Sending          bool
	Sent             bool
	Received         bool
}

// HolidayCardTotals are the year's counts. Addressed counts the Sending
// households that have an address, which is also how many Mark all sent marks.
type HolidayCardTotals struct {
	Sending   int
	Addressed int
	Sent      int
	Received  int
}

// HolidayCardYear is one year's list.
type HolidayCardYear struct {
	Year        int
	CurrentYear int
	Totals      HolidayCardTotals
	Rows        []HolidayCardRow
}

// HolidayCardExportOmission is a Sending household the export left out.
type HolidayCardExportOmission struct {
	HouseholdID  uuid.UUID
	EnvelopeName string
	Reason       string
}

// HolidayCardExportWarning is an exported household with a stale address.
type HolidayCardExportWarning struct {
	HouseholdID  uuid.UUID
	EnvelopeName string
	Stale        []StaleLocation
}

// HolidayCardExport is the CSV and the report the export dialog shows.
type HolidayCardExport struct {
	Filename string
	CSV      string
	Exported int
	LeftOut  []HolidayCardExportOmission
	Warnings []HolidayCardExportWarning
}

// ExportReasonNoAddress is the one reason a Sending household is left out.
const ExportReasonNoAddress = "no_mailing_address"

// CardPatch changes a household's card state for a year. A nil field keeps
// its value.
type CardPatch struct {
	Sending  *bool
	Sent     *bool
	Received *bool
}

// HouseholdSearchResult is what the household and contact search returns.
type HouseholdSearchResult struct {
	Households []HouseholdMatch
	Contacts   []ContactHouseholdMatch
}

// HouseholdMatch is a household the search matched. LocationLabel is its
// address's "City, State", empty when the address has no city.
type HouseholdMatch struct {
	ID            uuid.UUID
	EnvelopeName  string
	LocationLabel string
	Members       []HouseholdMember
}

// ContactHousehold is what the contact page reads: the contact's household,
// nil when it belongs to none, and that household's effective card state for
// the current year. A contact with no household is not Sending, Sent or
// Received.
type ContactHousehold struct {
	Household *HouseholdDetail
	Card      CardYear
}

// ContactHouseholdMatch is a contact the search matched, with its household.
type ContactHouseholdMatch struct {
	ID           uuid.UUID
	FullName     string
	HouseholdID  *uuid.UUID
	EnvelopeName *string
}

func (s *HouseholdService) currentYear() int { return s.now().Year() }

// CurrentYear is the current calendar year in the CRM's timezone.
func (s *HouseholdService) CurrentYear() int { return s.currentYear() }

func (s *HouseholdService) checkYear(year int) error {
	if year < minHolidayCardYear || year > s.currentYear() {
		return fmt.Errorf("%w: %d (current year %d)", ErrHolidayCardYearOutOfRange, year, s.currentYear())
	}
	return nil
}

func (s *HouseholdService) inTx(ctx context.Context, fn func(repo *repository.HouseholdRepository) error) error {
	return pgx.BeginTxFunc(ctx, s.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return fn(repository.NewHouseholdRepository(db.New(tx)))
	})
}

func (s *HouseholdService) reader() *repository.HouseholdRepository {
	return repository.NewHouseholdRepository(s.database.Queries)
}

func membersByHousehold(rows []*db.ListHouseholdMembersRow) map[uuid.UUID][]HouseholdMember {
	out := make(map[uuid.UUID][]HouseholdMember)
	for _, r := range rows {
		loc := ""
		if r.Location != nil {
			loc = *r.Location
		}
		out[r.HouseholdID] = append(out[r.HouseholdID], HouseholdMember{ContactID: r.ContactID, FullName: r.FullName, Location: loc})
	}
	return out
}

// GetYear reads one year's list.
func (s *HouseholdService) GetYear(ctx context.Context, year int) (*HolidayCardYear, error) {
	if err := s.checkYear(year); err != nil {
		return nil, err
	}
	repo := s.reader()
	rows, err := repo.ListYear(ctx, int32(year))
	if err != nil {
		return nil, fmt.Errorf("list holiday card year: %w", err)
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	memberRows, err := repo.ListMembers(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list household members: %w", err)
	}
	members := membersByHousehold(memberRows)

	out := &HolidayCardYear{Year: year, CurrentYear: s.currentYear(), Rows: make([]HolidayCardRow, 0, len(rows))}
	for _, r := range rows {
		addr := Address{Address1: r.Address1, Address2: r.Address2, City: r.City, State: r.State, Zip: r.Zip, Country: r.Country}
		row := HolidayCardRow{
			HouseholdID: r.ID, EnvelopeName: r.EnvelopeName, Members: members[r.ID],
			Address: addr, HasAddress: r.HasAddress, Stale: staleLocations(r.City, members[r.ID]),
			LastYearSent: r.LastYearSent, LastYearReceived: r.LastYearReceived,
			Sending: r.Sending, Sent: r.Sent, Received: r.Received,
		}
		out.Rows = append(out.Rows, row)
		if row.Sending {
			out.Totals.Sending++
			if row.HasAddress {
				out.Totals.Addressed++
			}
		}
		if row.Sent {
			out.Totals.Sent++
		}
		if row.Received {
			out.Totals.Received++
		}
	}
	return out, nil
}

// SetCard applies a patch to a household's card state for a year and returns
// the new state. A Sending patch sets the user's switch, and turning it off
// clears I sent. Marking I sent records no switch choice; it is refused unless
// the household is planned (its switch, or else last year's I sent) for the
// year. Effective Sending is I sent or planned.
func (s *HouseholdService) SetCard(ctx context.Context, householdID uuid.UUID, year int, patch CardPatch) (CardYear, error) {
	if err := s.checkYear(year); err != nil {
		return CardYear{}, err
	}
	var result CardYear
	err := s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		var err error
		result, err = setCardTx(ctx, repo, householdID, year, patch)
		return err
	})
	return result, err
}

// setCardTx is SetCard's write, for a caller that already holds a transaction
// and has checked the year. The patch lands in one statement. A patch that
// newly marks I sent on a household that is not planned then rolls the
// transaction back; repeating an existing I sent is always allowed, so a mark
// survives a later correction of last year.
func setCardTx(ctx context.Context, repo *repository.HouseholdRepository, householdID uuid.UUID, year int, patch CardPatch) (CardYear, error) {
	before, _, err := repo.GetCard(ctx, householdID, int32(year))
	if err != nil {
		return CardYear{}, err
	}
	if err := repo.PatchCard(ctx, householdID, int32(year), patch.Sending, patch.Sent, patch.Received); err != nil {
		return CardYear{}, err
	}
	card, _, err := repo.GetCard(ctx, householdID, int32(year))
	if err != nil {
		return CardYear{}, err
	}
	if patch.Sent != nil && *patch.Sent && !before.Sent && !card.Planned {
		return CardYear{}, ErrHolidayCardNotSending
	}
	return CardYear{Year: year, Sending: card.Sending, Sent: card.Sent, Received: card.Received}, nil
}

// MarkAllSent marks I sent on every household that is Sending for the year
// and has an address. It returns how many it marked.
func (s *HouseholdService) MarkAllSent(ctx context.Context, year int) (int64, error) {
	if err := s.checkYear(year); err != nil {
		return 0, err
	}
	rows, err := s.reader().MarkAllSent(ctx, int32(year))
	if err != nil {
		return 0, err
	}
	return int64(len(rows)), nil
}

// LogReceived marks They sent for the year on a household, or on a contact's
// household. A contact in no household gets a one-person household named for
// the contact. It returns the household's id.
func (s *HouseholdService) LogReceived(ctx context.Context, year int, householdID, contactID *uuid.UUID) (uuid.UUID, error) {
	if (householdID == nil) == (contactID == nil) {
		return uuid.Nil, ErrLogCardTarget
	}
	if err := s.checkYear(year); err != nil {
		return uuid.Nil, err
	}
	target := uuid.Nil
	t := true
	err := s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		if householdID != nil {
			target = *householdID
		} else {
			h, _, err := householdForContact(ctx, repo, *contactID)
			if err != nil {
				return err
			}
			target = h.ID
		}
		_, err := setCardTx(ctx, repo, target, year, CardPatch{Received: &t})
		return err
	})
	if err != nil {
		return uuid.Nil, err
	}
	return target, nil
}

// householdForContact returns a live contact's household, creating a
// one-person household named for the contact when it has none; created says
// whether it did. It locks the contact first, so two first writes for one
// contact make one household.
func householdForContact(ctx context.Context, repo *repository.HouseholdRepository, contactID uuid.UUID) (h *db.Household, created bool, err error) {
	contact, err := repo.LockLiveContact(ctx, contactID)
	if err != nil {
		return nil, false, err
	}
	h, err = repo.GetForContact(ctx, contactID)
	if !errors.Is(err, db.ErrNotFound) {
		return h, false, err
	}
	h, err = repo.Create(ctx, repository.HouseholdFields{EnvelopeName: contact.FullName})
	if err != nil {
		return nil, false, fmt.Errorf("create household: %w", err)
	}
	if err := repo.SetMembers(ctx, h.ID, []uuid.UUID{contactID}); err != nil {
		return nil, false, fmt.Errorf("add household member: %w", err)
	}
	return h, true, nil
}

// Export builds the year's mailing list: one CSV row per household that is
// Sending and has an address, and the report of what it left out and what it
// exported with a stale address.
func (s *HouseholdService) Export(ctx context.Context, year int) (*HolidayCardExport, error) {
	list, err := s.GetYear(ctx, year)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write(HolidayCardCSVHeader); err != nil {
		return nil, err
	}
	out := &HolidayCardExport{Filename: fmt.Sprintf("holiday-cards-%d.csv", year)}
	for _, row := range list.Rows {
		if !row.Sending {
			continue
		}
		if !row.HasAddress {
			out.LeftOut = append(out.LeftOut, HolidayCardExportOmission{HouseholdID: row.HouseholdID, EnvelopeName: row.EnvelopeName, Reason: ExportReasonNoAddress})
			continue
		}
		a := row.Address
		if err := w.Write([]string{row.EnvelopeName, a.Address1, a.Address2, a.City, a.State, a.Zip, a.Country, "", ""}); err != nil {
			return nil, err
		}
		out.Exported++
		if len(row.Stale) > 0 {
			out.Warnings = append(out.Warnings, HolidayCardExportWarning{HouseholdID: row.HouseholdID, EnvelopeName: row.EnvelopeName, Stale: row.Stale})
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	out.CSV = buf.String()
	return out, nil
}

// escapeLike makes a search term match literally inside ILIKE '%…%'.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Search finds households by envelope name or member name, and contacts by
// name with the household each belongs to.
func (s *HouseholdService) Search(ctx context.Context, term string) (*HouseholdSearchResult, error) {
	term = strings.TrimSpace(term)
	out := &HouseholdSearchResult{Households: []HouseholdMatch{}, Contacts: []ContactHouseholdMatch{}}
	if term == "" {
		return out, nil
	}
	repo := s.reader()
	pattern := escapeLike(term)
	households, err := s.searchHouseholds(ctx, repo, pattern, householdSearchMax, 0)
	if err != nil {
		return nil, err
	}
	out.Households = households
	contacts, err := repo.SearchContacts(ctx, pattern, householdSearchMax)
	if err != nil {
		return nil, fmt.Errorf("search contacts: %w", err)
	}
	for _, c := range contacts {
		out.Contacts = append(out.Contacts, ContactHouseholdMatch{ID: c.ID, FullName: c.FullName, HouseholdID: c.HouseholdID, EnvelopeName: c.EnvelopeName})
	}
	return out, nil
}

// SearchHouseholds finds households by envelope name or member name, ordered
// deterministically by envelope name then id, paged by limit and offset.
func (s *HouseholdService) SearchHouseholds(ctx context.Context, term string, limit, offset int32) ([]HouseholdMatch, error) {
	term = strings.TrimSpace(term)
	if term == "" {
		return []HouseholdMatch{}, nil
	}
	return s.searchHouseholds(ctx, s.reader(), escapeLike(term), limit, offset)
}

func (s *HouseholdService) searchHouseholds(ctx context.Context, repo *repository.HouseholdRepository, pattern string, limit, offset int32) ([]HouseholdMatch, error) {
	households, err := repo.SearchHouseholds(ctx, pattern, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("search households: %w", err)
	}
	ids := make([]uuid.UUID, len(households))
	for i, h := range households {
		ids[i] = h.ID
	}
	memberRows, err := repo.ListMembers(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list household members: %w", err)
	}
	members := membersByHousehold(memberRows)
	out := make([]HouseholdMatch, 0, len(households))
	for _, h := range households {
		out = append(out, HouseholdMatch{
			ID: h.ID, EnvelopeName: h.EnvelopeName, Members: members[h.ID],
			LocationLabel: Address{City: h.City, State: h.State}.cityLabel(),
		})
	}
	return out, nil
}

// GetHousehold reads one household for the editor.
func (s *HouseholdService) GetHousehold(ctx context.Context, id uuid.UUID) (*HouseholdDetail, error) {
	h, err := s.reader().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.detail(ctx, h)
}

func (s *HouseholdService) detail(ctx context.Context, h *db.Household) (*HouseholdDetail, error) {
	repo := s.reader()
	memberRows, err := repo.ListMembers(ctx, []uuid.UUID{h.ID})
	if err != nil {
		return nil, fmt.Errorf("list household members: %w", err)
	}
	members := membersByHousehold(memberRows)[h.ID]
	related, err := repo.ListRelatedContacts(ctx, h.ID, s.now())
	if err != nil {
		return nil, fmt.Errorf("list related contacts: %w", err)
	}
	history, err := repo.ListHistory(ctx, h.ID, int32(s.currentYear()))
	if err != nil {
		return nil, fmt.Errorf("list card history: %w", err)
	}
	household := householdOf(h)
	d := &HouseholdDetail{
		Household: household, HasAddress: h.HasAddress,
		Members: members, Stale: staleLocations(h.City, members),
		Suggestions: make([]RelatedContact, 0, len(related)), History: make([]CardYear, 0, len(history)),
		LocationLabel: household.Address.cityLabel(),
	}
	for _, r := range related {
		d.Suggestions = append(d.Suggestions, RelatedContact{
			ContactID: r.ContactID, FullName: r.FullName, Relation: r.Relation, MemberID: r.MemberID, MemberName: r.MemberName,
			HouseholdEnvelopeName: r.OtherEnvelopeName,
		})
	}
	for _, c := range history {
		d.History = append(d.History, CardYear{Year: int(c.Year), Sending: c.Sending, Sent: c.Sent, Received: c.Received})
	}
	return d, nil
}

func (in HouseholdInput) fields() (repository.HouseholdFields, error) {
	name := strings.TrimSpace(in.EnvelopeName)
	if name == "" {
		return repository.HouseholdFields{}, ErrEnvelopeNameRequired
	}
	a := in.Address.trimmed()
	return repository.HouseholdFields{
		EnvelopeName: name, Address1: a.Address1, Address2: a.Address2,
		City: a.City, State: a.State, Zip: a.Zip, Country: a.Country,
	}, nil
}

func uniqueIDs(ids []uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// liveMembers returns the distinct contact ids, refusing any that does not
// name a live contact.
func liveMembers(ctx context.Context, repo *repository.HouseholdRepository, contactIDs []uuid.UUID) ([]uuid.UUID, error) {
	ids := uniqueIDs(contactIDs)
	live, err := repo.CountLiveContacts(ctx, ids)
	if err != nil {
		return nil, err
	}
	if live != int64(len(ids)) {
		return nil, ErrHouseholdUnknownContacts
	}
	return ids, nil
}

// checkInput validates a household save: its fields, and its SendingYear
// against the years a card can be written for.
func (s *HouseholdService) checkInput(in HouseholdInput) (repository.HouseholdFields, error) {
	f, err := in.fields()
	if err != nil {
		return repository.HouseholdFields{}, err
	}
	if in.SendingYear != nil {
		if err := s.checkYear(*in.SendingYear); err != nil {
			return repository.HouseholdFields{}, err
		}
	}
	return f, nil
}

// markSendingTx sets the saved household's Sending switch on for the input's
// SendingYear, when it names one.
func (in HouseholdInput) markSendingTx(ctx context.Context, repo *repository.HouseholdRepository, householdID uuid.UUID) error {
	if in.SendingYear == nil {
		return nil
	}
	t := true
	_, err := setCardTx(ctx, repo, householdID, *in.SendingYear, CardPatch{Sending: &t})
	return err
}

// CreateHousehold creates a household with its members. A listed contact that
// belonged to another household moves to this one.
func (s *HouseholdService) CreateHousehold(ctx context.Context, in HouseholdInput) (*HouseholdDetail, error) {
	f, err := s.checkInput(in)
	if err != nil {
		return nil, err
	}
	var created *db.Household
	err = s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		h, err := repo.Create(ctx, f)
		if err != nil {
			return fmt.Errorf("create household: %w", err)
		}
		created = h
		ids, err := liveMembers(ctx, repo, in.ContactIDs)
		if err != nil {
			return err
		}
		if err := repo.SetMembers(ctx, h.ID, ids); err != nil {
			return err
		}
		return in.markSendingTx(ctx, repo, h.ID)
	})
	if err != nil {
		return nil, err
	}
	return s.GetHousehold(ctx, created.ID)
}

// UpdateHousehold rewrites a household's envelope name, address and whole
// membership. A listed contact that belonged to another household moves to
// this one; a member left off the list leaves it.
func (s *HouseholdService) UpdateHousehold(ctx context.Context, id uuid.UUID, in HouseholdInput) (*HouseholdDetail, error) {
	f, err := s.checkInput(in)
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		ids, err := liveMembers(ctx, repo, in.ContactIDs)
		if err != nil {
			return err
		}
		if _, err := repo.Update(ctx, id, f); err != nil {
			return err
		}
		if err := repo.SetMembers(ctx, id, ids); err != nil {
			return err
		}
		return in.markSendingTx(ctx, repo, id)
	})
	if err != nil {
		return nil, err
	}
	return s.GetHousehold(ctx, id)
}

// GetContactHousehold reads the household a contact belongs to, nil when it
// belongs to none, with its card state for the current year.
func (s *HouseholdService) GetContactHousehold(ctx context.Context, contactID uuid.UUID) (*ContactHousehold, error) {
	if _, err := repository.NewContactRepository(s.database.Queries).GetContact(ctx, contactID); err != nil {
		return nil, err
	}
	h, err := s.reader().GetForContact(ctx, contactID)
	if errors.Is(err, db.ErrNotFound) {
		return s.contactHousehold(ctx, nil)
	}
	if err != nil {
		return nil, err
	}
	return s.contactHousehold(ctx, h)
}

// GetContactsHouseholds batch-loads the household each given live contact
// belongs to, keyed by contact ID. Contacts in no household are absent.
func (s *HouseholdService) GetContactsHouseholds(ctx context.Context, contactIDs []uuid.UUID) (map[uuid.UUID]Household, error) {
	out := make(map[uuid.UUID]Household, len(contactIDs))
	if len(contactIDs) == 0 {
		return out, nil
	}
	rows, err := s.database.Queries.ListHouseholdsForContacts(ctx, contactIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.ContactID] = Household{
			ID:           row.ID,
			EnvelopeName: row.EnvelopeName,
			Address: Address{
				Address1: row.Address1,
				Address2: row.Address2,
				City:     row.City,
				State:    row.State,
				Zip:      row.Zip,
				Country:  row.Country,
			},
		}
	}
	return out, nil
}

// contactHousehold reads the contact page's view of household h, or of no
// household when h is nil. The card is the current year's entry of the
// household's history, which lists every year the household is on the list.
func (s *HouseholdService) contactHousehold(ctx context.Context, h *db.Household) (*ContactHousehold, error) {
	out := &ContactHousehold{Card: CardYear{Year: s.currentYear()}}
	if h == nil {
		return out, nil
	}
	d, err := s.detail(ctx, h)
	if err != nil {
		return nil, err
	}
	out.Household = d
	for _, c := range d.History {
		if c.Year == out.Card.Year {
			out.Card = c
		}
	}
	return out, nil
}

// SetContactMailingAddress writes a contact's mailing address, which is its
// household's address. A contact in no household gets a one-person household
// named for the contact, unless the address is empty, in which case nothing
// is written and the result has no household.
func (s *HouseholdService) SetContactMailingAddress(ctx context.Context, contactID uuid.UUID, addr Address) (*ContactHousehold, error) {
	a := addr.trimmed()
	var householdID uuid.UUID
	err := s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		var h *db.Household
		var err error
		if a.isEmpty() {
			h, err = repo.GetForContact(ctx, contactID)
			if errors.Is(err, db.ErrNotFound) {
				// No household and nothing to store: only check the contact.
				_, err = repository.NewContactRepository(s.database.Queries).GetContact(ctx, contactID)
				return err
			}
		} else {
			h, _, err = householdForContact(ctx, repo, contactID)
		}
		if err != nil {
			return err
		}
		if _, err := repo.UpdateAddress(ctx, h.ID, repository.HouseholdFields{
			Address1: a.Address1, Address2: a.Address2, City: a.City, State: a.State, Zip: a.Zip, Country: a.Country,
		}); err != nil {
			return err
		}
		householdID = h.ID
		return nil
	})
	if err != nil {
		return nil, err
	}
	if householdID == uuid.Nil {
		return s.contactHousehold(ctx, nil)
	}
	h, err := s.reader().Get(ctx, householdID)
	if err != nil {
		return nil, err
	}
	return s.contactHousehold(ctx, h)
}

// AdoptAddressCity sets a member's Location to the household address's city
// ("City, State"), through the contact knowledge write path. It is the only
// way this feature changes a Location, and only when the user asks. offered
// is the Location the user was shown; when the address's city has changed
// since, nothing is written.
func (s *HouseholdService) AdoptAddressCity(ctx context.Context, householdID, contactID uuid.UUID, offered string) (*HouseholdDetail, error) {
	d, err := s.GetHousehold(ctx, householdID)
	if err != nil {
		return nil, err
	}
	if d.LocationLabel != offered {
		return nil, ErrLocationOfferChanged
	}
	if d.LocationLabel == "" {
		return nil, ErrHouseholdNoCity
	}
	member := false
	for _, m := range d.Members {
		member = member || m.ContactID == contactID
	}
	if !member {
		return nil, ErrNotHouseholdMember
	}
	if err := s.locations.SetLocation(ctx, contactID, d.LocationLabel); err != nil {
		return nil, fmt.Errorf("set contact location: %w", err)
	}
	return s.GetHousehold(ctx, householdID)
}
