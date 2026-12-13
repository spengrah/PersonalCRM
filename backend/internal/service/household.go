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
// "City, State", or the city alone when there is no state.
func (a Address) cityLabel() string {
	if a.State == "" {
		return a.City
	}
	return a.City + ", " + a.State
}

func addressOf(h *db.Household) Address {
	return Address{Address1: h.Address1, Address2: h.Address2, City: h.City, State: h.State, Zip: h.Zip, Country: h.Country}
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

// staleLocations lists the members whose Location does not name the address's
// city. A Location names the city when one of its comma-separated parts equals
// the city, ignoring case and surrounding space, so "Taos, NM" names Taos and
// a full street address in Location names its own city. A member with no
// Location, or an address with no city, is never stale.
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
	for _, part := range strings.Split(location, ",") {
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
	ID            uuid.UUID
	EnvelopeName  string
	Address       Address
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
	// SendingYear, read by CreateHousehold only, makes the new household
	// Sending for that year in the transaction that creates it.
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

// HouseholdMatch is a household the search matched.
type HouseholdMatch struct {
	ID           uuid.UUID
	EnvelopeName string
	Members      []HouseholdMember
}

// ContactHouseholdMatch is a contact the search matched, with its household.
type ContactHouseholdMatch struct {
	ID           uuid.UUID
	FullName     string
	HouseholdID  *uuid.UUID
	EnvelopeName *string
}

func (s *HouseholdService) currentYear() int { return s.now().Year() }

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
// the new state. Turning Sending off clears I sent. Setting I sent on a
// household that is not Sending is refused; setting it stores Sending as an
// explicit choice, since I sent implies Sending.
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
// and has checked the year.
func setCardTx(ctx context.Context, repo *repository.HouseholdRepository, householdID uuid.UUID, year int, patch CardPatch) (CardYear, error) {
	if err := repo.Lock(ctx, householdID); err != nil {
		return CardYear{}, err
	}
	card, _, err := repo.GetCard(ctx, householdID, int32(year))
	if err != nil {
		return CardYear{}, err
	}
	choice, sending, sent, received := card.SendingChoice, card.Sending, card.Sent, card.Received
	if patch.Sending != nil {
		v := *patch.Sending
		choice, sending = &v, v
		if !v {
			sent = false
		}
	}
	if patch.Sent != nil {
		if *patch.Sent && !sending {
			return CardYear{}, ErrHolidayCardNotSending
		}
		sent = *patch.Sent
		if sent {
			t := true
			choice = &t
		}
	}
	if patch.Received != nil {
		received = *patch.Received
	}
	if err := repo.UpsertCard(ctx, householdID, int32(year), choice, sent, received); err != nil {
		return CardYear{}, fmt.Errorf("upsert holiday card: %w", err)
	}
	return CardYear{Year: year, Sending: sending, Sent: sent, Received: received}, nil
}

// MarkAllSent marks I sent on every household that is Sending for the year
// and has an address. It returns how many it marked.
func (s *HouseholdService) MarkAllSent(ctx context.Context, year int) (int64, error) {
	if err := s.checkYear(year); err != nil {
		return 0, err
	}
	var marked int64
	err := s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		var err error
		marked, err = repo.MarkAllSent(ctx, int32(year))
		return err
	})
	return marked, err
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
			h, err := householdForContact(ctx, repo, *contactID)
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

// householdForContact returns the contact's household, creating a one-person
// household named for the contact when it has none. It locks the contact
// first, so two first writes for one contact cannot each create a household.
func householdForContact(ctx context.Context, repo *repository.HouseholdRepository, contactID uuid.UUID) (*db.Household, error) {
	locked, err := repo.LockLiveContacts(ctx, []uuid.UUID{contactID})
	if err != nil {
		return nil, err
	}
	if len(locked) == 0 {
		return nil, db.ErrNotFound
	}
	h, err := repo.GetForContact(ctx, contactID)
	if err == nil {
		return h, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	h, err = repo.Create(ctx, repository.HouseholdFields{EnvelopeName: locked[0].FullName})
	if err != nil {
		return nil, fmt.Errorf("create household: %w", err)
	}
	if err := repo.SetMembers(ctx, h.ID, []uuid.UUID{contactID}); err != nil {
		return nil, fmt.Errorf("add household member: %w", err)
	}
	return h, nil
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
	households, err := repo.SearchHouseholds(ctx, pattern, householdSearchMax)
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
	for _, h := range households {
		out.Households = append(out.Households, HouseholdMatch{ID: h.ID, EnvelopeName: h.EnvelopeName, Members: members[h.ID]})
	}
	contacts, err := repo.SearchContacts(ctx, pattern, householdSearchMax)
	if err != nil {
		return nil, fmt.Errorf("search contacts: %w", err)
	}
	for _, c := range contacts {
		out.Contacts = append(out.Contacts, ContactHouseholdMatch{ID: c.ID, FullName: c.FullName, HouseholdID: c.HouseholdID, EnvelopeName: c.EnvelopeName})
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
	addr := addressOf(h)
	d := &HouseholdDetail{
		ID: h.ID, EnvelopeName: h.EnvelopeName, Address: addr, HasAddress: h.HasAddress,
		Members: members, Stale: staleLocations(h.City, members),
		Suggestions: make([]RelatedContact, 0, len(related)), History: make([]CardYear, 0, len(history)),
	}
	if addr.City != "" {
		d.LocationLabel = addr.cityLabel()
	}
	for _, r := range related {
		d.Suggestions = append(d.Suggestions, RelatedContact{ContactID: r.ContactID, FullName: r.FullName, Relation: r.Relation, MemberID: r.MemberID, MemberName: r.MemberName})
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

// lockMembers locks the contacts a membership write names, together with
// the household's current members (none for a new household), in id order,
// and refuses a named contact that is not live. Every transaction that locks
// both a contact and a household locks the contact first, as soft delete,
// merge and card logging do, so a member being removed is held too.
func lockMembers(ctx context.Context, repo *repository.HouseholdRepository, householdID *uuid.UUID, contactIDs []uuid.UUID) ([]uuid.UUID, error) {
	ids := uniqueIDs(contactIDs)
	all := ids
	if householdID != nil {
		current, err := repo.ListMembers(ctx, []uuid.UUID{*householdID})
		if err != nil {
			return nil, fmt.Errorf("list household members: %w", err)
		}
		for _, m := range current {
			all = append(all, m.ContactID)
		}
		all = uniqueIDs(all)
	}
	live, err := repo.LockLiveContacts(ctx, all)
	if err != nil {
		return nil, err
	}
	locked := make(map[uuid.UUID]bool, len(live))
	for _, c := range live {
		locked[c.ID] = true
	}
	for _, id := range ids {
		if !locked[id] {
			return nil, ErrHouseholdUnknownContacts
		}
	}
	return ids, nil
}

// CreateHousehold creates a household with its members. A listed contact that
// belonged to another household moves to this one.
func (s *HouseholdService) CreateHousehold(ctx context.Context, in HouseholdInput) (*HouseholdDetail, error) {
	f, err := in.fields()
	if err != nil {
		return nil, err
	}
	if in.SendingYear != nil {
		if err := s.checkYear(*in.SendingYear); err != nil {
			return nil, err
		}
	}
	var created *db.Household
	err = s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		h, err := repo.Create(ctx, f)
		if err != nil {
			return fmt.Errorf("create household: %w", err)
		}
		created = h
		ids, err := lockMembers(ctx, repo, nil, in.ContactIDs)
		if err != nil {
			return err
		}
		if err := repo.SetMembers(ctx, h.ID, ids); err != nil {
			return err
		}
		if in.SendingYear == nil {
			return nil
		}
		t := true
		_, err = setCardTx(ctx, repo, h.ID, *in.SendingYear, CardPatch{Sending: &t})
		return err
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
	f, err := in.fields()
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		ids, err := lockMembers(ctx, repo, &id, in.ContactIDs)
		if err != nil {
			return err
		}
		if err := repo.Lock(ctx, id); err != nil {
			return err
		}
		if _, err := repo.Update(ctx, id, f); err != nil {
			return err
		}
		return repo.SetMembers(ctx, id, ids)
	})
	if err != nil {
		return nil, err
	}
	return s.GetHousehold(ctx, id)
}

// GetContactHousehold reads the household a contact belongs to. It returns
// nil when the contact belongs to none.
func (s *HouseholdService) GetContactHousehold(ctx context.Context, contactID uuid.UUID) (*HouseholdDetail, error) {
	if _, err := repository.NewContactRepository(s.database.Queries).GetContact(ctx, contactID); err != nil {
		return nil, err
	}
	h, err := s.reader().GetForContact(ctx, contactID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.detail(ctx, h)
}

// SetContactMailingAddress writes a contact's mailing address, which is its
// household's address. A contact in no household gets a one-person household
// named for the contact, unless the address is empty, in which case nothing
// is written and the result is nil.
func (s *HouseholdService) SetContactMailingAddress(ctx context.Context, contactID uuid.UUID, addr Address) (*HouseholdDetail, error) {
	a := addr.trimmed()
	if _, err := repository.NewContactRepository(s.database.Queries).GetContact(ctx, contactID); err != nil {
		return nil, err
	}
	var householdID uuid.UUID
	err := s.inTx(ctx, func(repo *repository.HouseholdRepository) error {
		// The contact's lock keeps its membership still until the write commits.
		locked, err := repo.LockLiveContacts(ctx, []uuid.UUID{contactID})
		if err != nil {
			return err
		}
		if len(locked) == 0 {
			return db.ErrNotFound
		}
		h, err := repo.GetForContact(ctx, contactID)
		switch {
		case errors.Is(err, db.ErrNotFound) && a.isEmpty():
			return nil
		case errors.Is(err, db.ErrNotFound):
			h, err = householdForContact(ctx, repo, contactID)
			if err != nil {
				return err
			}
		case err != nil:
			return err
		}
		if err := repo.Lock(ctx, h.ID); err != nil {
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
	if err != nil || householdID == uuid.Nil {
		return nil, err
	}
	return s.GetHousehold(ctx, householdID)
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
