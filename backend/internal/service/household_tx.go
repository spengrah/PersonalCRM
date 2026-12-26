package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The household fields an overwrite names (arc section 4): the envelope name
// and each address line.
const (
	HouseholdFieldEnvelopeName = "envelope_name"
	HouseholdFieldAddress1     = "address_1"
	HouseholdFieldAddress2     = "address_2"
	HouseholdFieldCity         = "city"
	HouseholdFieldState        = "state"
	HouseholdFieldZip          = "zip"
	HouseholdFieldCountry      = "country"
)

// The holiday card fields an overwrite names: the stored Sending choice, I
// sent and They sent.
const (
	CardFieldSending  = "sending"
	CardFieldSent     = "sent"
	CardFieldReceived = "received"
)

// ErrSendingOffWhileSent: a card change turns Sending off while I sent is
// stored and does not also set I sent false.
var ErrSendingOffWhileSent = errors.New("sending cannot be turned off while I sent is recorded unless I sent is set false too")

// BlankHouseholdFieldError: a household change gives a field a value that is
// empty once trimmed. The caller-transaction variants clear no field.
type BlankHouseholdFieldError struct {
	Field string
}

func (e *BlankHouseholdFieldError) Error() string {
	return fmt.Sprintf("household field %s is blank", e.Field)
}

// AddressPatch changes some of a household's address lines; a nil field keeps
// its value.
type AddressPatch struct {
	Address1, Address2, City, State, Zip, Country *string
}

// HouseholdPatch changes some of a household's fields; a nil field keeps its
// value.
type HouseholdPatch struct {
	EnvelopeName *string
	Address      AddressPatch
}

// FieldChange is one household field a write changed, with its value before
// and after, read under the household's row lock.
type FieldChange struct {
	Field             string
	Previous, Current string
}

// MembershipChange is a contact a write put in a household. Previous is the
// household it left, read under its membership's row lock, or nil when it
// belonged to none.
type MembershipChange struct {
	ContactID uuid.UUID
	Previous  *uuid.UUID
	Current   uuid.UUID
}

// HouseholdWrite is what a caller-transaction household write did: the
// household and its live members after it, whether it created the household,
// each field it changed on a household that existed before it, and each
// contact it put in the household.
type HouseholdWrite struct {
	Household   Household
	Members     []HouseholdMember
	Created     bool
	Fields      []FieldChange
	Memberships []MembershipChange
}

// apply returns h's fields with the patch applied and each field whose value
// it changes. A value is trimmed, and a blank one is a
// *BlankHouseholdFieldError.
func (p HouseholdPatch) apply(h *db.Household) (repository.HouseholdFields, []FieldChange, error) {
	f := fieldsOf(h)
	values := householdFieldValues(&f)
	fields := []struct {
		name  string
		value *string
		patch *string
	}{
		{HouseholdFieldEnvelopeName, values[HouseholdFieldEnvelopeName], p.EnvelopeName},
		{HouseholdFieldAddress1, values[HouseholdFieldAddress1], p.Address.Address1},
		{HouseholdFieldAddress2, values[HouseholdFieldAddress2], p.Address.Address2},
		{HouseholdFieldCity, values[HouseholdFieldCity], p.Address.City},
		{HouseholdFieldState, values[HouseholdFieldState], p.Address.State},
		{HouseholdFieldZip, values[HouseholdFieldZip], p.Address.Zip},
		{HouseholdFieldCountry, values[HouseholdFieldCountry], p.Address.Country},
	}
	var changes []FieldChange
	for _, field := range fields {
		if field.patch == nil {
			continue
		}
		v := strings.TrimSpace(*field.patch)
		if v == "" {
			return repository.HouseholdFields{}, nil, &BlankHouseholdFieldError{Field: field.name}
		}
		if v != *field.value {
			changes = append(changes, FieldChange{Field: field.name, Previous: *field.value, Current: v})
			*field.value = v
		}
	}
	return f, changes, nil
}

// fieldsOf is h's user-editable fields.
func fieldsOf(h *db.Household) repository.HouseholdFields {
	return repository.HouseholdFields{
		EnvelopeName: h.EnvelopeName, Address1: h.Address1, Address2: h.Address2,
		City: h.City, State: h.State, Zip: h.Zip, Country: h.Country,
	}
}

// householdFieldValues maps each household field an overwrite names to its
// value in f: the one mapping from field names to columns.
func householdFieldValues(f *repository.HouseholdFields) map[string]*string {
	return map[string]*string{
		HouseholdFieldEnvelopeName: &f.EnvelopeName, HouseholdFieldAddress1: &f.Address1,
		HouseholdFieldAddress2: &f.Address2, HouseholdFieldCity: &f.City,
		HouseholdFieldState: &f.State, HouseholdFieldZip: &f.Zip, HouseholdFieldCountry: &f.Country,
	}
}

// HouseholdFieldValue is the value h stores in the named household field,
// and whether the name is a household field.
func HouseholdFieldValue(h *db.Household, field string) (string, bool) {
	f := fieldsOf(h)
	v, ok := householdFieldValues(&f)[field]
	if !ok {
		return "", false
	}
	return *v, true
}

// RestoreHouseholdFieldTx sets one household field to value inside tx, an
// empty address line included, as the GUI's household editor may, and
// returns the value it replaced, read under the household's row lock.
// revert_call restores a field an agent's write changed with it. It returns
// db.ErrNotFound for an unknown household.
func (s *HouseholdService) RestoreHouseholdFieldTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, field, value string) (string, error) {
	repo := repository.NewHouseholdRepository(db.New(tx))
	h, err := repo.Lock(ctx, id)
	if err != nil {
		return "", err
	}
	f := fieldsOf(h)
	target, ok := householdFieldValues(&f)[field]
	if !ok {
		return "", fmt.Errorf("unknown household field %q", field)
	}
	previous := *target
	if previous == value {
		return previous, nil
	}
	*target = value
	if _, err := repo.Update(ctx, id, f); err != nil {
		return "", err
	}
	return previous, nil
}

// maxMembershipPasses bounds addMembersTx's passes. A pass after the first
// runs only when the pass before it left out a contact that another
// transaction deleted, which the pass refuses, or gave a first membership.
const maxMembershipPasses = 3

// addMembersTx puts the listed contacts in the household, moving each out of
// any other household, and removes no member. It refuses any id that does
// not name a live contact with ErrHouseholdUnknownContacts, and returns each
// contact whose household changed, with the household it left read under the
// lock of the membership it replaced. A contact in no household joins only
// while it still has no membership: when another transaction commits the
// contact's first membership meanwhile, the next pass locks, reads and moves
// that membership like any other, so no move goes unreported. Each pass first
// checks that the contacts it adds are live, so a contact deleted meanwhile is
// refused, not retried.
func addMembersTx(ctx context.Context, repo *repository.HouseholdRepository, householdID uuid.UUID, contactIDs []uuid.UUID) ([]MembershipChange, error) {
	pending := contactIDs
	var changes []MembershipChange
	for pass := 1; len(pending) > 0; pass++ {
		if pass > maxMembershipPasses {
			return nil, fmt.Errorf("add household members: another transaction changed the memberships of %d contacts on each of %d passes", len(pending), maxMembershipPasses)
		}
		ids, err := liveMembers(ctx, repo, pending)
		if err != nil {
			return nil, err
		}
		before, err := repo.LockMemberships(ctx, ids)
		if err != nil {
			return nil, err
		}
		var members, absent []uuid.UUID
		for _, id := range ids {
			if _, ok := before[id]; ok {
				members = append(members, id)
			} else {
				absent = append(absent, id)
			}
		}
		if len(members) > 0 {
			if err := repo.AddMembers(ctx, householdID, members); err != nil {
				return nil, err
			}
		}
		for _, id := range members {
			if previous := before[id]; previous != householdID {
				changes = append(changes, MembershipChange{ContactID: id, Previous: &previous, Current: householdID})
			}
		}
		if len(absent) == 0 {
			break
		}
		added, err := repo.AddFirstMembers(ctx, householdID, absent)
		if err != nil {
			return nil, err
		}
		for _, id := range added {
			changes = append(changes, MembershipChange{ContactID: id, Current: householdID})
		}
		// The insert left out each contact that gained a first membership
		// after the lock above found none, or that was deleted after the
		// check above. The next pass refuses a deleted one, and locks and
		// reads the other's membership.
		pending = slices.DeleteFunc(absent, func(id uuid.UUID) bool { return slices.Contains(added, id) })
	}
	return changes, nil
}

// written reads back the household a write left, with its live members.
func written(ctx context.Context, repo *repository.HouseholdRepository, id uuid.UUID, w *HouseholdWrite) (*HouseholdWrite, error) {
	h, err := repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	rows, err := repo.ListMembers(ctx, []uuid.UUID{id})
	if err != nil {
		return nil, fmt.Errorf("list household members: %w", err)
	}
	w.Household = householdOf(h)
	w.Members = membersByHousehold(rows)[id]
	return w, nil
}

// CreateHouseholdTx creates a household inside tx with an envelope name, the
// address lines given and the listed contacts, moving each out of any other
// household. A blank envelope name or address line is a
// *BlankHouseholdFieldError; an id that names no live contact is
// ErrHouseholdUnknownContacts.
func (s *HouseholdService) CreateHouseholdTx(ctx context.Context, tx pgx.Tx, envelopeName string, address AddressPatch, contactIDs []uuid.UUID) (*HouseholdWrite, error) {
	f, _, err := HouseholdPatch{EnvelopeName: &envelopeName, Address: address}.apply(&db.Household{})
	if err != nil {
		return nil, err
	}
	repo := repository.NewHouseholdRepository(db.New(tx))
	h, err := repo.Create(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("create household: %w", err)
	}
	moves, err := addMembersTx(ctx, repo, h.ID, contactIDs)
	if err != nil {
		return nil, err
	}
	return written(ctx, repo, h.ID, &HouseholdWrite{Created: true, Memberships: moves})
}

// PatchHouseholdTx changes, inside tx, the household fields the patch gives
// and adds the listed contacts, moving each out of any other household. It
// clears no field and removes no member. The values it replaces are read
// under the household's row lock. It returns db.ErrNotFound for an unknown
// household, a *BlankHouseholdFieldError for a blank value and
// ErrHouseholdUnknownContacts for an id that names no live contact.
func (s *HouseholdService) PatchHouseholdTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, patch HouseholdPatch, addContactIDs []uuid.UUID) (*HouseholdWrite, error) {
	repo := repository.NewHouseholdRepository(db.New(tx))
	h, err := repo.Lock(ctx, id)
	if err != nil {
		return nil, err
	}
	f, changes, err := patch.apply(h)
	if err != nil {
		return nil, err
	}
	if len(changes) > 0 {
		if _, err := repo.Update(ctx, id, f); err != nil {
			return nil, err
		}
	}
	moves, err := addMembersTx(ctx, repo, id, addContactIDs)
	if err != nil {
		return nil, err
	}
	return written(ctx, repo, id, &HouseholdWrite{Fields: changes, Memberships: moves})
}

// SetContactMailingAddressTx sets, inside tx, the address lines the patch
// gives on a live contact's household, which every member shares. A contact
// in no household gets a one-person household named for the contact. It
// clears no line, and leaves the contact's Location alone. The values it
// replaces are read under the household's row lock. It returns db.ErrNotFound
// for a contact that is not live and a *BlankHouseholdFieldError for a blank
// value.
func (s *HouseholdService) SetContactMailingAddressTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, address AddressPatch) (*HouseholdWrite, error) {
	repo := repository.NewHouseholdRepository(db.New(tx))
	h, created, err := householdForContact(ctx, repo, contactID)
	if err != nil {
		return nil, err
	}
	locked, err := repo.Lock(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	f, changes, err := HouseholdPatch{Address: address}.apply(locked)
	if err != nil {
		return nil, err
	}
	if len(changes) > 0 {
		if _, err := repo.UpdateAddress(ctx, h.ID, f); err != nil {
			return nil, err
		}
	}
	w := &HouseholdWrite{Created: created, Fields: changes}
	if created {
		w.Fields = nil
		w.Memberships = []MembershipChange{{ContactID: contactID, Current: h.ID}}
	}
	return written(ctx, repo, h.ID, w)
}

// CardState is a household's card state for a year: the stored Sending
// choice (nil when never set), and the effective Sending, I sent and They
// sent.
type CardState struct {
	Year          int
	SendingChoice *bool
	Sending       bool
	Sent          bool
	Received      bool
}

// CardChange is one stored card field a write changed, with its value before
// and after, read under the card row's lock. The Sending choice may be nil.
type CardChange struct {
	Field             string
	Previous, Current *bool
}

// CardWrite is what a caller-transaction card write did: the household and
// its card state after it, whether it inserted the year's card row, each
// stored field it changed, and, when it created a one-person household, that
// household as created and the contact it put there. Created is nil when the
// household existed.
type CardWrite struct {
	HouseholdID uuid.UUID
	Card        CardState
	CardCreated bool
	Changes     []CardChange
	Created     *Household
	Memberships []MembershipChange
}

// SetCardTx applies a patch to a household's card state for a year inside
// tx. Unlike SetCard, it never clears I sent implicitly: a patch turning
// Sending off while I sent is stored is refused with ErrSendingOffWhileSent
// unless it also sets Sent false. Marking I sent follows SetCard's rule. The
// values it replaces are read under the card row's lock. It returns
// db.ErrNotFound for an unknown household.
func (s *HouseholdService) SetCardTx(ctx context.Context, tx pgx.Tx, householdID uuid.UUID, year int, patch CardPatch) (CardWrite, error) {
	if err := s.checkYear(year); err != nil {
		return CardWrite{}, err
	}
	repo := repository.NewHouseholdRepository(db.New(tx))
	if _, err := repo.Get(ctx, householdID); err != nil {
		return CardWrite{}, err
	}
	return patchCardTx(ctx, repo, householdID, year, patch)
}

// LogReceivedTx marks They sent for the year on a live contact's household
// inside tx. A contact in no household gets a one-person household named for
// the contact. It returns db.ErrNotFound for a contact that is not live.
func (s *HouseholdService) LogReceivedTx(ctx context.Context, tx pgx.Tx, year int, contactID uuid.UUID) (CardWrite, error) {
	if err := s.checkYear(year); err != nil {
		return CardWrite{}, err
	}
	repo := repository.NewHouseholdRepository(db.New(tx))
	h, created, err := householdForContact(ctx, repo, contactID)
	if err != nil {
		return CardWrite{}, err
	}
	t := true
	w, err := patchCardTx(ctx, repo, h.ID, year, CardPatch{Received: &t})
	if err != nil {
		return CardWrite{}, err
	}
	if created {
		household := householdOf(h)
		w.Created = &household
		w.Memberships = []MembershipChange{{ContactID: contactID, Current: h.ID}}
	}
	return w, nil
}

// patchCardTx is SetCardTx's write for a household known to exist.
func patchCardTx(ctx context.Context, repo *repository.HouseholdRepository, householdID uuid.UUID, year int, patch CardPatch) (CardWrite, error) {
	before, cardCreated, err := repo.LockCard(ctx, householdID, int32(year))
	if err != nil {
		return CardWrite{}, err
	}
	if patch.Sending != nil && !*patch.Sending && before.Sent && (patch.Sent == nil || *patch.Sent) {
		return CardWrite{}, ErrSendingOffWhileSent
	}
	card, err := setCardTx(ctx, repo, householdID, year, patch)
	if err != nil {
		return CardWrite{}, err
	}
	after, _, err := repo.LockCard(ctx, householdID, int32(year))
	if err != nil {
		return CardWrite{}, err
	}
	w := CardWrite{
		HouseholdID: householdID,
		CardCreated: cardCreated,
		Card:        CardState{Year: year, SendingChoice: after.Sending, Sending: card.Sending, Sent: card.Sent, Received: card.Received},
	}
	for _, field := range cardFields {
		if previous, current := field.get(before), field.get(after); !equalBool(previous, current) {
			w.Changes = append(w.Changes, CardChange{Field: field.name, Previous: previous, Current: current})
		}
	}
	return w, nil
}

// cardFields are the card fields a CardChange names, in the order a write
// reports them, each with how it is read from and written to a card row: the
// one definition of the card's fields, which recording, reading, restoring
// and the empty-card test all use. Sending is nil when no Sending choice is
// stored.
var cardFields = []struct {
	name string
	get  func(*db.HolidayCard) *bool
	set  func(*db.HolidayCard, *bool)
}{
	{CardFieldSending, func(c *db.HolidayCard) *bool { return c.Sending }, func(c *db.HolidayCard, v *bool) { c.Sending = v }},
	{CardFieldSent, func(c *db.HolidayCard) *bool { return &c.Sent }, func(c *db.HolidayCard, v *bool) { c.Sent = v != nil && *v }},
	{CardFieldReceived, func(c *db.HolidayCard) *bool { return &c.Received }, func(c *db.HolidayCard, v *bool) { c.Received = v != nil && *v }},
}

// CardFieldValue is the value card stores in the named card field, and
// whether the name is a card field.
func CardFieldValue(card *db.HolidayCard, field string) (*bool, bool) {
	for _, f := range cardFields {
		if f.name == field {
			return f.get(card), true
		}
	}
	return nil, false
}

// CardStoresNothing reports whether card stores no value: no Sending choice,
// and neither I sent nor They sent.
func CardStoresNothing(card *db.HolidayCard) bool {
	for _, f := range cardFields {
		if v := f.get(card); v != nil && *v {
			return false
		}
	}
	return card.Sending == nil
}

// RestoreCardFieldTx sets one field of the household's existing card row
// for year to value inside tx, an unset Sending choice included, which no
// GUI path stores, and returns the value it replaced. revert_call restores a
// card value an agent's write changed with it. It returns db.ErrNotFound
// when the household has no card row for year.
func (s *HouseholdService) RestoreCardFieldTx(ctx context.Context, tx pgx.Tx, householdID uuid.UUID, year int, field string, value *bool) (*bool, error) {
	repo := repository.NewHouseholdRepository(db.New(tx))
	card, err := repo.LockExistingCard(ctx, householdID, int32(year))
	if err != nil {
		return nil, err
	}
	for _, f := range cardFields {
		if f.name != field {
			continue
		}
		stored := f.get(card)
		if equalBool(stored, value) {
			return stored, nil
		}
		if stored != nil {
			v := *stored
			stored = &v
		}
		restored := *card
		f.set(&restored, value)
		if err := repo.SetCardStored(ctx, householdID, int32(year), restored.Sending, restored.Sent, restored.Received); err != nil {
			return nil, err
		}
		return stored, nil
	}
	return nil, fmt.Errorf("unknown holiday card field %q", field)
}

func equalBool(a, b *bool) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// HouseholdCards is a household and its card state for some years, as
// get_holiday_cards reads it. Household is nil for a contact in no
// household, which has no card state.
type HouseholdCards struct {
	Household *Household
	Cards     []CardState
}

// GetHouseholdCards reads a household's card state for each of the years.
// It returns db.ErrNotFound for an unknown household.
func (s *HouseholdService) GetHouseholdCards(ctx context.Context, householdID uuid.UUID, years []int) (*HouseholdCards, error) {
	if err := s.checkYears(years); err != nil {
		return nil, err
	}
	h, err := s.reader().Get(ctx, householdID)
	if err != nil {
		return nil, err
	}
	return s.householdCards(ctx, h, years)
}

// GetContactCards reads a live contact's household and its card state for
// each of the years: no household and no card state when the contact
// belongs to none. It returns db.ErrNotFound for a contact that is not live.
func (s *HouseholdService) GetContactCards(ctx context.Context, contactID uuid.UUID, years []int) (*HouseholdCards, error) {
	if err := s.checkYears(years); err != nil {
		return nil, err
	}
	if _, err := repository.NewContactRepository(s.database.Queries).GetContact(ctx, contactID); err != nil {
		return nil, err
	}
	h, err := s.reader().GetForContact(ctx, contactID)
	if errors.Is(err, db.ErrNotFound) {
		return &HouseholdCards{}, nil
	}
	if err != nil {
		return nil, err
	}
	return s.householdCards(ctx, h, years)
}

func (s *HouseholdService) checkYears(years []int) error {
	for _, y := range years {
		if err := s.checkYear(y); err != nil {
			return err
		}
	}
	return nil
}

func (s *HouseholdService) householdCards(ctx context.Context, h *db.Household, years []int) (*HouseholdCards, error) {
	history, err := s.reader().ListHistory(ctx, h.ID, int32(s.currentYear()))
	if err != nil {
		return nil, fmt.Errorf("list card history: %w", err)
	}
	byYear := make(map[int]*db.HolidayCardEffective, len(history))
	for _, c := range history {
		byYear[int(c.Year)] = c
	}
	household := householdOf(h)
	out := &HouseholdCards{Household: &household, Cards: make([]CardState, len(years))}
	for i, y := range years {
		out.Cards[i] = CardState{Year: y}
		if c, ok := byYear[y]; ok {
			out.Cards[i] = CardState{Year: y, SendingChoice: c.SendingChoice, Sending: c.Sending, Sent: c.Sent, Received: c.Received}
		}
	}
	return out, nil
}

// RecentCardYears are the years get_holiday_cards reads when none is named:
// the current year and the two before it, newest first.
func (s *HouseholdService) RecentCardYears() []int {
	y := s.currentYear()
	return []int{y, y - 1, y - 2}
}

// MarkedCard is one household whose holiday card was marked I sent by
// MarkAllSentTx, with whether its card row for the year was newly inserted.
type MarkedCard struct {
	HouseholdID  uuid.UUID
	EnvelopeName string
	CardCreated  bool
}

// MarkAllSentTx marks I sent on every household that is Sending for year,
// has an address and is not yet marked, inside tx. It returns every changed
// household in deterministic order (envelope name, then id), with whether
// its card row for the year was newly inserted.
func (s *HouseholdService) MarkAllSentTx(ctx context.Context, tx pgx.Tx, year int) ([]MarkedCard, error) {
	if err := s.checkYear(year); err != nil {
		return nil, err
	}
	rows, err := repository.NewHouseholdRepository(db.New(tx)).MarkAllSentReturning(ctx, int32(year))
	if err != nil {
		return nil, err
	}
	out := make([]MarkedCard, 0, len(rows))
	for _, r := range rows {
		out = append(out, MarkedCard{
			HouseholdID:  r.HouseholdID,
			EnvelopeName: r.EnvelopeName,
			CardCreated:  r.CardCreated,
		})
	}
	return out, nil
}
