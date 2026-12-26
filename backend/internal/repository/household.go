package repository

import (
	"context"
	"errors"
	"time"

	"personal-crm/backend/internal/db"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// HouseholdRepository reads and writes households, their members, and their
// per-year holiday card rows. Construct it over db.New(tx) to run inside a
// transaction.
type HouseholdRepository struct {
	queries db.Querier
}

// NewHouseholdRepository constructs the repository.
func NewHouseholdRepository(queries db.Querier) *HouseholdRepository {
	return &HouseholdRepository{queries: queries}
}

// HouseholdFields are the user-editable columns of a household.
type HouseholdFields struct {
	EnvelopeName string
	Address1     string
	Address2     string
	City         string
	State        string
	Zip          string
	Country      string
}

func noRowsAsNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return db.ErrNotFound
	}
	return err
}

// Create inserts a household.
func (r *HouseholdRepository) Create(ctx context.Context, f HouseholdFields) (*db.Household, error) {
	return r.queries.CreateHousehold(ctx, db.CreateHouseholdParams{
		EnvelopeName: f.EnvelopeName, Address1: f.Address1, Address2: f.Address2,
		City: f.City, State: f.State, Zip: f.Zip, Country: f.Country,
	})
}

// Update rewrites a household's envelope name and address.
func (r *HouseholdRepository) Update(ctx context.Context, id uuid.UUID, f HouseholdFields) (*db.Household, error) {
	h, err := r.queries.UpdateHousehold(ctx, db.UpdateHouseholdParams{
		ID: id, EnvelopeName: f.EnvelopeName, Address1: f.Address1, Address2: f.Address2,
		City: f.City, State: f.State, Zip: f.Zip, Country: f.Country,
	})
	return h, noRowsAsNotFound(err)
}

// UpdateAddress rewrites a household's address and keeps its envelope name.
func (r *HouseholdRepository) UpdateAddress(ctx context.Context, id uuid.UUID, f HouseholdFields) (*db.Household, error) {
	h, err := r.queries.UpdateHouseholdAddress(ctx, db.UpdateHouseholdAddressParams{
		ID: id, Address1: f.Address1, Address2: f.Address2,
		City: f.City, State: f.State, Zip: f.Zip, Country: f.Country,
	})
	return h, noRowsAsNotFound(err)
}

// Get reads one household.
func (r *HouseholdRepository) Get(ctx context.Context, id uuid.UUID) (*db.Household, error) {
	h, err := r.queries.GetHousehold(ctx, id)
	return h, noRowsAsNotFound(err)
}

// GetForContact reads the household a live contact belongs to, or
// db.ErrNotFound when it belongs to none.
func (r *HouseholdRepository) GetForContact(ctx context.Context, contactID uuid.UUID) (*db.Household, error) {
	h, err := r.queries.GetHouseholdForContact(ctx, contactID)
	return h, noRowsAsNotFound(err)
}

// ListMembers reads the live members of the given households.
func (r *HouseholdRepository) ListMembers(ctx context.Context, householdIDs []uuid.UUID) ([]*db.ListHouseholdMembersRow, error) {
	return r.queries.ListHouseholdMembers(ctx, householdIDs)
}

// CountLiveContacts counts how many of the ids name live contacts.
func (r *HouseholdRepository) CountLiveContacts(ctx context.Context, contactIDs []uuid.UUID) (int64, error) {
	return r.queries.CountLiveContacts(ctx, contactIDs)
}

// LockLiveContact locks a live contact for the rest of the transaction and
// returns it, or db.ErrNotFound when it is not live.
func (r *HouseholdRepository) LockLiveContact(ctx context.Context, contactID uuid.UUID) (*db.LockLiveContactRow, error) {
	c, err := r.queries.LockLiveContact(ctx, contactID)
	return c, noRowsAsNotFound(err)
}

// SetMembers makes contactIDs the household's whole membership. A listed
// contact that belonged to another household moves to this one.
func (r *HouseholdRepository) SetMembers(ctx context.Context, householdID uuid.UUID, contactIDs []uuid.UUID) error {
	if err := r.queries.RemoveHouseholdMembersNotIn(ctx, db.RemoveHouseholdMembersNotInParams{
		HouseholdID: householdID, ContactIds: contactIDs,
	}); err != nil {
		return err
	}
	return r.queries.AddHouseholdMembers(ctx, db.AddHouseholdMembersParams{
		HouseholdID: householdID, ContactIds: contactIDs,
	})
}

// SearchHouseholds finds households by envelope name or member name.
func (r *HouseholdRepository) SearchHouseholds(ctx context.Context, term string, limit int32) ([]*db.SearchHouseholdsRow, error) {
	return r.queries.SearchHouseholds(ctx, db.SearchHouseholdsParams{Term: term, RowLimit: limit})
}

// SearchHouseholdsPage finds households by envelope name or member name,
// ordered deterministically by envelope name then id, paged by limit and offset.
func (r *HouseholdRepository) SearchHouseholdsPage(ctx context.Context, term string, limit, offset int32) ([]*db.SearchHouseholdsPageRow, error) {
	return r.queries.SearchHouseholdsPage(ctx, db.SearchHouseholdsPageParams{Term: term, RowLimit: limit, RowOffset: offset})
}

// SearchContacts finds live contacts by name, with each one's household.
func (r *HouseholdRepository) SearchContacts(ctx context.Context, term string, limit int32) ([]*db.SearchContactsWithHouseholdRow, error) {
	return r.queries.SearchContactsWithHousehold(ctx, db.SearchContactsWithHouseholdParams{Term: term, RowLimit: limit})
}

// ListRelatedContacts reads the live contacts outside the household that a
// member is related to by partner_of, parent_of or child_of at now.
func (r *HouseholdRepository) ListRelatedContacts(ctx context.Context, householdID uuid.UUID, now time.Time) ([]*db.ListRelatedContactsForHouseholdRow, error) {
	return r.queries.ListRelatedContactsForHousehold(ctx, db.ListRelatedContactsForHouseholdParams{HouseholdID: householdID, Now: &now})
}

// ListYear reads the households on one year's list.
func (r *HouseholdRepository) ListYear(ctx context.Context, year int32) ([]*db.ListHolidayCardYearRow, error) {
	return r.queries.ListHolidayCardYear(ctx, year)
}

// GetCard reads a household's effective card state for a year. ok is false
// when the household is not on that year's list.
func (r *HouseholdRepository) GetCard(ctx context.Context, householdID uuid.UUID, year int32) (card db.HolidayCardEffective, ok bool, err error) {
	row, err := r.queries.GetHolidayCardEffective(ctx, db.GetHolidayCardEffectiveParams{HouseholdID: householdID, Year: year})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.HolidayCardEffective{HouseholdID: householdID, Year: year}, false, nil
	}
	if err != nil {
		return db.HolidayCardEffective{}, false, err
	}
	return *row, true, nil
}

// ListHistory reads a household's card state for every year through
// throughYear, newest first.
func (r *HouseholdRepository) ListHistory(ctx context.Context, householdID uuid.UUID, throughYear int32) ([]*db.HolidayCardEffective, error) {
	return r.queries.ListHouseholdCardHistory(ctx, db.ListHouseholdCardHistoryParams{HouseholdID: householdID, ThroughYear: throughYear})
}

// PatchCard applies a patch to a household's card row for a year in one
// statement. A nil field is left as it is; turning Sending off clears I sent.
// It returns db.ErrNotFound when the household does not exist.
func (r *HouseholdRepository) PatchCard(ctx context.Context, householdID uuid.UUID, year int32, sending, sent, received *bool) error {
	err := r.queries.PatchHolidayCard(ctx, db.PatchHolidayCardParams{
		HouseholdID: householdID, Year: year, Sending: sending, Sent: sent, Received: received,
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.ForeignKeyViolation {
		return db.ErrNotFound
	}
	return err
}

// MarkAllSent marks I sent on every Sending household with an address and
// returns how many it marked.
func (r *HouseholdRepository) MarkAllSent(ctx context.Context, year int32) (int64, error) {
	return r.queries.MarkAllHolidayCardsSent(ctx, year)
}

// MarkAllSentReturning marks I sent on every Sending household with an
// address and returns each changed household with whether its card row for
// the year was newly inserted.
func (r *HouseholdRepository) MarkAllSentReturning(ctx context.Context, year int32) ([]*db.MarkAllHolidayCardsSentReturningRow, error) {
	return r.queries.MarkAllHolidayCardsSentReturning(ctx, year)
}

// TransferMembershipForMerge carries a merge source's membership to the
// target when the target has none.
func (r *HouseholdRepository) TransferMembershipForMerge(ctx context.Context, sourceID, targetID uuid.UUID) error {
	return r.queries.TransferHouseholdMembershipForMerge(ctx, db.TransferHouseholdMembershipForMergeParams{
		SourceContactID: sourceID, TargetContactID: targetID,
	})
}

// Lock locks a household for the rest of the transaction and returns it, or
// db.ErrNotFound.
func (r *HouseholdRepository) Lock(ctx context.Context, id uuid.UUID) (*db.Household, error) {
	h, err := r.queries.LockHousehold(ctx, id)
	return h, noRowsAsNotFound(err)
}

// LockMemberships locks the memberships of the given contacts for the rest
// of the transaction and returns the household each belongs to. A contact in
// no household is absent from the map.
func (r *HouseholdRepository) LockMemberships(ctx context.Context, contactIDs []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	rows, err := r.queries.LockHouseholdMemberships(ctx, contactIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		out[row.ContactID] = row.HouseholdID
	}
	return out, nil
}

// AddMembers puts each listed live contact in the household, moving it out
// of any other household, and removes no member.
func (r *HouseholdRepository) AddMembers(ctx context.Context, householdID uuid.UUID, contactIDs []uuid.UUID) error {
	return r.queries.AddHouseholdMembers(ctx, db.AddHouseholdMembersParams{HouseholdID: householdID, ContactIds: contactIDs})
}

// AddFirstMembers puts each listed live contact that belongs to no household
// in the household and returns the contacts it put there. A contact whose
// first membership another transaction committed meanwhile is skipped, not
// moved.
func (r *HouseholdRepository) AddFirstMembers(ctx context.Context, householdID uuid.UUID, contactIDs []uuid.UUID) ([]uuid.UUID, error) {
	return r.queries.AddFirstHouseholdMemberships(ctx, db.AddFirstHouseholdMembershipsParams{HouseholdID: householdID, ContactIds: contactIDs})
}

// LockCard locks a household's card row for a year, inserting one with
// nothing stored when it has none, and returns its stored values and
// whether it inserted the row.
func (r *HouseholdRepository) LockCard(ctx context.Context, householdID uuid.UUID, year int32) (*db.HolidayCard, bool, error) {
	inserted, err := r.queries.EnsureHolidayCard(ctx, db.EnsureHolidayCardParams{HouseholdID: householdID, Year: year})
	if err != nil {
		return nil, false, err
	}
	card, err := r.queries.LockHolidayCard(ctx, db.LockHolidayCardParams{HouseholdID: householdID, Year: year})
	return card, inserted > 0, err
}

// LockExistingCard locks a household's card row for a year without
// inserting one, and returns db.ErrNotFound when it has none.
func (r *HouseholdRepository) LockExistingCard(ctx context.Context, householdID uuid.UUID, year int32) (*db.HolidayCard, error) {
	card, err := r.queries.LockHolidayCard(ctx, db.LockHolidayCardParams{HouseholdID: householdID, Year: year})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, db.ErrNotFound
	}
	return card, err
}

// DeleteCard deletes the household's card row for a year.
func (r *HouseholdRepository) DeleteCard(ctx context.Context, householdID uuid.UUID, year int32) error {
	return r.queries.DeleteHolidayCard(ctx, db.DeleteHolidayCardParams{HouseholdID: householdID, Year: year})
}

// RemoveMember takes the contact out of the household and reports whether it
// belonged to it.
func (r *HouseholdRepository) RemoveMember(ctx context.Context, householdID, contactID uuid.UUID) (bool, error) {
	n, err := r.queries.RemoveHouseholdMember(ctx, db.RemoveHouseholdMemberParams{ContactID: contactID, HouseholdID: householdID})
	return n > 0, err
}

// CountMemberships counts the contacts, live or not, that belong to the
// household.
func (r *HouseholdRepository) CountMemberships(ctx context.Context, householdID uuid.UUID) (int64, error) {
	return r.queries.CountHouseholdMemberships(ctx, householdID)
}

// ListCardYears returns the years for which the household has a card row.
func (r *HouseholdRepository) ListCardYears(ctx context.Context, householdID uuid.UUID) ([]int32, error) {
	return r.queries.ListHolidayCardYears(ctx, householdID)
}

// Delete deletes the household with its card rows and memberships.
func (r *HouseholdRepository) Delete(ctx context.Context, id uuid.UUID) error {
	return r.queries.DeleteHousehold(ctx, id)
}

// SetCardStored sets the stored values of the household's card row for a
// year, which LockCard ensures, exactly as given; a nil sending stores no
// Sending choice.
func (r *HouseholdRepository) SetCardStored(ctx context.Context, householdID uuid.UUID, year int32, sending *bool, sent, received bool) error {
	return r.queries.SetHolidayCardStored(ctx, db.SetHolidayCardStoredParams{
		HouseholdID: householdID, Year: year, Sending: sending, Sent: sent, Received: received,
	})
}
