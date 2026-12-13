package repository

import (
	"fmt"
	"context"
	"errors"
	"time"

	"personal-crm/backend/internal/db"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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

// Lock takes the household's row lock for the rest of the transaction.
func (r *HouseholdRepository) Lock(ctx context.Context, id uuid.UUID) error {
	_, err := r.queries.LockHousehold(ctx, id)
	return noRowsAsNotFound(err)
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

// LockLiveContacts locks the live contacts among the ids, in id order, and
// returns them. Hold it in the transaction that writes their membership.
func (r *HouseholdRepository) LockLiveContacts(ctx context.Context, contactIDs []uuid.UUID) ([]*db.LockLiveContactsRow, error) {
	return r.queries.LockLiveContacts(ctx, contactIDs)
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

// UpsertCard writes a household's card row for a year. A nil sending stores no
// explicit choice.
func (r *HouseholdRepository) UpsertCard(ctx context.Context, householdID uuid.UUID, year int32, sending *bool, sent, received bool) error {
	return r.queries.UpsertHolidayCard(ctx, db.UpsertHolidayCardParams{
		HouseholdID: householdID, Year: year, Sending: sending, Sent: sent, Received: received,
	})
}

// MarkAllSent marks I sent on every Sending household with an address. It
// first locks every household Mark all sent can change, the lock SetCard
// takes, so run it in a transaction.
func (r *HouseholdRepository) MarkAllSent(ctx context.Context, year int32) (int64, error) {
	locked, err := r.queries.LockHolidayCardYearHouseholds(ctx, year)
	if err != nil {
		return 0, fmt.Errorf("lock households: %w", err)
	}
	// Only the locked households: one that became Sending after the lock waits
	// for the next Mark all sent rather than being written without its lock.
	return r.queries.MarkAllHolidayCardsSent(ctx, db.MarkAllHolidayCardsSentParams{Year: year, HouseholdIds: locked})
}

// TransferMembershipForMerge carries a merge source's membership to the
// target when the target has none.
func (r *HouseholdRepository) TransferMembershipForMerge(ctx context.Context, sourceID, targetID uuid.UUID) error {
	return r.queries.TransferHouseholdMembershipForMerge(ctx, db.TransferHouseholdMembershipForMergeParams{
		SourceContactID: sourceID, TargetContactID: targetID,
	})
}
