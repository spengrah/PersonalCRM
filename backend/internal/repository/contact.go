package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/config"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/logger"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ContactRepository struct {
	queries db.Querier
	// pool is optional; when non-nil it enables own-tx methods like
	// SnapshotContactCadenceFields that need to run a SELECT outside
	// the caller's tx. Nil in most test constructors — methods that
	// require it return an error when pool == nil.
	pool *pgxpool.Pool
}

// NewContactRepository constructs the repository with the sqlc queries
// querier. Callers that need own-tx methods must separately call SetPool.
func NewContactRepository(queries db.Querier) *ContactRepository {
	return &ContactRepository{queries: queries}
}

// SetPool injects the pgxpool used by own-tx methods. Optional; safe to
// leave unset for code paths that don't need SnapshotContactCadenceFields.
func (r *ContactRepository) SetPool(pool *pgxpool.Pool) {
	r.pool = pool
}

// ContactCadenceFields is the five-cadence-column snapshot carried on
// the interaction.recorded V2 payload (spec §3.4.2). It captures the
// pre-image of the cadence columns so CadenceUpdater can replay
// forward-only math against a deterministic prev state.
//
// Timestamps are UTC; ContactBy is day-precision (DATE column).
type ContactCadenceFields struct {
	LastContacted      *time.Time
	LastOutreachAt     *time.Time
	LastResponseAt     *time.Time
	ContactBy          *time.Time
	AwaitingReplyUntil *time.Time
}

// CadenceApplyFlagsByDirection returns the three per-column apply flags
// derived from the interaction direction: outbound → only
// last_outreach_at; inbound → last_contacted + last_response_at (but NOT
// last_outreach_at — inbound interactions are responses to outreach we've
// already recorded, not new outreach); mutual → all three. Unknown / empty
// direction returns all-false. contact_by is rescheduled exactly when an
// interaction advances last_contacted (CadenceUpdater.buildInteractionWrite).
func CadenceApplyFlagsByDirection(direction string) (applyLastContacted, applyLastOutreachAt, applyLastResponseAt bool) {
	switch direction {
	case InteractionDirectionOutbound:
		return false, true, false
	case InteractionDirectionInbound:
		// Inbound does NOT bump last_outreach_at: it's the response, not
		// the outreach.
		return true, false, true
	case InteractionDirectionMutual:
		return true, true, true
	default:
		return false, false, false
	}
}

// ForwardMax returns the strictly-forward max of prev and incoming.
// Mirrors the "last_X IS NULL OR incoming > last_X" semantics used by
// the forward-only cadence UPDATE. Strict `>` — equal timestamps do
// NOT advance.
func ForwardMax(prev *time.Time, incoming time.Time) time.Time {
	if prev == nil {
		return incoming
	}
	if incoming.After(*prev) {
		return incoming
	}
	return *prev
}

// InteractionTimestampsAt returns the contact's last_outreach_at and
// last_response_at as of cutOff: each is the latest effective participation
// at or before cutOff in a direction CadenceApplyFlagsByDirection applies to
// that column, and nil when there is none.
func (r *ContactRepository) InteractionTimestampsAt(ctx context.Context, contactID uuid.UUID, cutOff time.Time) (lastOutreachAt, lastResponseAt *time.Time, err error) {
	rows, err := r.queries.ListLatestParticipationByDirectionAt(ctx, db.ListLatestParticipationByDirectionAtParams{
		ContactID: contactID,
		CutOff:    cutOff,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("list latest participation by direction: %w", err)
	}
	for _, row := range rows {
		_, applyOutreach, applyResponse := CadenceApplyFlagsByDirection(row.Direction)
		at := row.OccurredAt.UTC()
		if applyOutreach {
			t := ForwardMax(lastOutreachAt, at)
			lastOutreachAt = &t
		}
		if applyResponse {
			t := ForwardMax(lastResponseAt, at)
			lastResponseAt = &t
		}
	}
	return lastOutreachAt, lastResponseAt, nil
}

// ContactCadenceFieldsFromContact extracts the four cadence columns from
// an in-memory Contact row. Used by any path that needs to snapshot the
// pre-cadence state without a DB round-trip (e.g. the InteractionRecorder
// path that populates the V2 interaction.recorded payload). Returns a
// value (not pointer) so callers can embed it in closures by value.
func ContactCadenceFieldsFromContact(c *Contact) ContactCadenceFields {
	if c == nil {
		return ContactCadenceFields{}
	}
	return ContactCadenceFields{
		LastContacted:      c.LastContacted,
		LastOutreachAt:     c.LastOutreachAt,
		LastResponseAt:     c.LastResponseAt,
		ContactBy:          c.ContactBy,
		AwaitingReplyUntil: c.AwaitingReplyUntil,
	}
}

// Contact represents a contact entity
type Contact struct {
	ID                   uuid.UUID       `json:"id"`
	FullName             string          `json:"full_name"`
	Methods              []ContactMethod `json:"methods,omitempty"`
	PrimaryMethod        *ContactMethod  `json:"primary_method,omitempty"`
	Location             *string         `json:"location,omitempty"`
	Birthday             *time.Time      `json:"birthday,omitempty"`
	HowMet               *string         `json:"how_met,omitempty"`
	Cadence              *string         `json:"cadence,omitempty"`
	LastContacted        *time.Time      `json:"last_contacted,omitempty"`
	ContactBy            *time.Time      `json:"contact_by,omitempty"`
	LastInteractionAt    *time.Time      `json:"last_interaction_at,omitempty"`
	LastOutreachAt       *time.Time      `json:"last_outreach_at,omitempty"`
	LastResponseAt       *time.Time      `json:"last_response_at,omitempty"`
	AwaitingReplyUntil   *time.Time      `json:"awaiting_reply_until,omitempty"`
	LastSkippedAt        *time.Time      `json:"last_skipped_at,omitempty"`
	LastSkippedContactBy *time.Time      `json:"last_skipped_contact_by,omitempty"`
	LastSkipReason       *string         `json:"last_skip_reason,omitempty"`
	// ContactByDirectSetAt and ContactByDirectSetValue are the latest due date
	// the user set directly (a Todoist deadline edit) and when it was set.
	// The correction recompute reads them (CAD-047); no wire carries them.
	ContactByDirectSetAt    *time.Time `json:"-"`
	ContactByDirectSetValue *time.Time `json:"-"`
	ProfilePhoto            *string    `json:"profile_photo,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
}

// CreateContactRequest represents the request to create a contact
type CreateContactRequest struct {
	FullName      string     `json:"full_name"`
	Location      *string    `json:"location,omitempty"`
	Birthday      *time.Time `json:"birthday,omitempty"`
	HowMet        *string    `json:"how_met,omitempty"`
	Cadence       *string    `json:"cadence,omitempty"`
	LastContacted *time.Time `json:"last_contacted,omitempty"`
	ProfilePhoto  *string    `json:"profile_photo,omitempty"`
	// CreatedAt overrides the creation timestamp. Set only by the synthetic
	// seed to backdate a contact into the simulated past; production paths
	// leave it nil so creation stamps the current accelerated time.
	CreatedAt *time.Time `json:"-"`
}

// UpdateContactRequest represents the request to update a contact
type UpdateContactRequest struct {
	FullName     string     `json:"full_name"`
	Location     *string    `json:"location,omitempty"`
	Birthday     *time.Time `json:"birthday,omitempty"`
	HowMet       *string    `json:"how_met,omitempty"`
	Cadence      *string    `json:"cadence,omitempty"`
	ContactBy    *time.Time `json:"contact_by,omitempty"`
	ProfilePhoto *string    `json:"profile_photo,omitempty"`
}

// ListContactsParams represents parameters for listing contacts. Query is an
// optional search over full_name + contact-method values (CON-023, CON-068);
// blank means no search.
type ListContactsParams struct {
	Query          string    `json:"query,omitempty"`
	AsOfDate       time.Time `json:"as_of_date,omitempty"`
	Limit          int32     `json:"limit"`
	Offset         int32     `json:"offset"`
	Sort           string    `json:"sort,omitempty"`
	Order          string    `json:"order,omitempty"`
	CadenceFilter  string    `json:"cadence_filter,omitempty"`
	FollowupFilter string    `json:"followup_filter,omitempty"`
	DueFilter      string    `json:"due_filter,omitempty"`
	DueThrough     time.Time `json:"due_through,omitempty"`
}

// convertDbContact converts a database contact to a repository contact
func convertDbContact(dbContact *db.Contact) Contact {
	contact := Contact{
		FullName: dbContact.FullName,
	}

	// Convert UUID
	contact.ID = dbContact.ID

	// Convert timestamps
	if dbContact.CreatedAt != nil {
		contact.CreatedAt = *dbContact.CreatedAt
	}
	if dbContact.UpdatedAt != nil {
		contact.UpdatedAt = *dbContact.UpdatedAt
	}

	// Convert nullable fields
	contact.Location = dbContact.Location
	contact.Birthday = dbContact.Birthday
	contact.HowMet = dbContact.HowMet
	contact.Cadence = dbContact.Cadence
	contact.LastContacted = utcPtr(dbContact.LastContacted)
	contact.ProfilePhoto = dbContact.ProfilePhoto
	contact.ContactBy = dbContact.ContactBy
	contact.LastInteractionAt = utcPtr(dbContact.LastInteractionAt)
	contact.LastOutreachAt = utcPtr(dbContact.LastOutreachAt)
	contact.LastResponseAt = utcPtr(dbContact.LastResponseAt)
	contact.AwaitingReplyUntil = utcPtr(dbContact.AwaitingReplyUntil)
	contact.LastSkippedAt = utcPtr(dbContact.LastSkippedAt)
	contact.LastSkippedContactBy = dbContact.LastSkippedContactBy
	contact.LastSkipReason = dbContact.LastSkipReason
	contact.ContactByDirectSetAt = utcPtr(dbContact.ContactByDirectSetAt)
	contact.ContactByDirectSetValue = dbContact.ContactByDirectSetValue

	return contact
}

// GetContact retrieves a contact by ID
func (r *ContactRepository) GetContact(ctx context.Context, id uuid.UUID) (*Contact, error) {
	dbContact, err := r.queries.GetContact(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	contact := convertDbContact(dbContact)
	return &contact, nil
}

// GetContactTx is the tx-threaded variant of GetContact. Used by the
// InteractionRecorder consumer to verify the contact exists inside the
// caller's tx before the interaction insert runs. Returns db.ErrNotFound
// for a missing row so the consumer can propagate it as a clean 404-style
// error rather than an opaque FK violation.
func (r *ContactRepository) GetContactTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*Contact, error) {
	dbContact, err := db.New(tx).GetContact(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}
	contact := convertDbContact(dbContact)
	return &contact, nil
}

// ListContacts retrieves a paginated list of contacts, optionally searched
// via params.Query.
func (r *ContactRepository) ListContacts(ctx context.Context, params ListContactsParams) ([]Contact, error) {
	asOf := asOfDate(params.AsOfDate)
	dbContacts, err := r.queries.ListContacts(ctx, db.ListContactsParams{
		CadenceFilter:  params.CadenceFilter,
		FollowupFilter: params.FollowupFilter,
		DueFilter:      params.DueFilter,
		DueThrough:     dueThrough(params.DueThrough, asOf),
		SearchQuery:    searchQuery(params.Query),
		SortField:      params.Sort,
		SortOrder:      params.Order,
		PageOffset:     params.Offset,
		PageLimit:      params.Limit,
		AsOfDate:       asOf,
	})
	if err != nil {
		return nil, err
	}

	contacts := make([]Contact, len(dbContacts))
	for i, dbContact := range dbContacts {
		contacts[i] = convertDbContact(dbContact)
	}

	return contacts, nil
}

// GetContactsByIDs retrieves live contacts matching any of ids. Soft-deleted
// and unknown IDs are omitted from the result.
func (r *ContactRepository) GetContactsByIDs(ctx context.Context, ids []uuid.UUID) ([]Contact, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	dbContacts, err := r.queries.GetContactsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	contacts := make([]Contact, len(dbContacts))
	for i, dbContact := range dbContacts {
		contacts[i] = convertDbContact(dbContact)
	}
	return contacts, nil
}

// UpcomingBirthday is one contact whose upcoming birthday falls within a
// requested lookahead window.
type UpcomingBirthday struct {
	ContactID    uuid.UUID
	FullName     string
	Birthday     time.Time
	NextBirthday time.Time
	DaysUntil    int
}

// ListUpcomingBirthdays returns live contacts whose next birthday falls within
// [today, today + withinDays], ordered by days_until, full_name, and id.
func (r *ContactRepository) ListUpcomingBirthdays(ctx context.Context, today time.Time, withinDays, limit, offset int32) ([]UpcomingBirthday, error) {
	rows, err := r.queries.ListUpcomingBirthdays(ctx, db.ListUpcomingBirthdaysParams{
		Today:      today,
		WithinDays: withinDays,
		PageLimit:  limit,
		PageOffset: offset,
	})
	if err != nil {
		return nil, err
	}
	out := make([]UpcomingBirthday, 0, len(rows))
	for _, row := range rows {
		if row.Birthday == nil {
			continue
		}
		out = append(out, UpcomingBirthday{
			ContactID:    row.ID,
			FullName:     row.FullName,
			Birthday:     *row.Birthday,
			NextBirthday: row.NextBirthday,
			DaysUntil:    int(row.DaysUntil),
		})
	}
	return out, nil
}

// ListContactNamesByIDs resolves a set of contact IDs to display names in one
// round trip. IDs with no live contact are simply absent from the map, so a
// caller renders its own fallback rather than an empty name.
func (r *ContactRepository) ListContactNamesByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	names := map[uuid.UUID]string{}
	if len(ids) == 0 {
		return names, nil
	}
	rows, err := r.queries.ListContactNamesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		names[row.ID] = row.FullName
	}
	return names, nil
}

// CreateContact creates a new contact
func (r *ContactRepository) CreateContact(ctx context.Context, req CreateContactRequest) (*Contact, error) {
	// Use accelerated time for created_at to ensure consistency with time acceleration
	createdAt := accelerated.GetCurrentTime()
	if req.CreatedAt != nil {
		createdAt = *req.CreatedAt
	}

	// Calculate contact_by if cadence is set
	var contactBy *time.Time
	if req.Cadence != nil && *req.Cadence != "" {
		if cadenceType, err := cadence.ParseCadence(*req.Cadence); err == nil {
			// Use created_at as base since last_contacted is typically nil for new contacts
			base := createdAt
			if req.LastContacted != nil {
				base = *req.LastContacted
			}
			contactByTime := cadence.CalculateContactBy(base, cadenceType)
			contactBy = &contactByTime
		}
	}

	// The person node and the contact are inserted by one statement (the
	// CreateContactWithNode CTE), so the id must be generated here rather than
	// left to the contact table's DEFAULT — the node insert needs it first.
	dbContact, err := r.queries.CreateContactWithNode(ctx, db.CreateContactWithNodeParams{
		ID:            uuid.New(),
		FullName:      req.FullName,
		Cadence:       req.Cadence,
		LastContacted: req.LastContacted,
		ProfilePhoto:  req.ProfilePhoto,
		CreatedAt:     &createdAt,
		ContactBy:     contactBy,
	})
	if err != nil {
		return nil, err
	}

	contact := convertDbContact(dbContact)
	return &contact, nil
}

// UpdateContact updates an existing contact's profile fields (name, cadence,
// profile_photo). This path NEVER writes last_contacted,
// last_outreach_at, last_response_at, contact_by, OR the location/birthday/
// how_met cache columns — those flow from the assertion store via the
// knowledge-cache consumer (the req.Location/Birthday/HowMet fields are consumed
// by the service's knowledge writer, not by this SQL). Cadence-change side
// effects on contact_by are the caller's responsibility (ContactService routes
// them through CadenceUpdater.ApplyContactByOverride).
//
// The req.ContactBy field is preserved on the DTO for call-site
// convenience (service layer still wants to pass it through so it can
// be handed to CadenceUpdater) but is intentionally NOT threaded into
// the SQL parameters below.
func (r *ContactRepository) UpdateContact(ctx context.Context, id uuid.UUID, req UpdateContactRequest) (*Contact, error) {
	dbContact, err := r.queries.UpdateContact(ctx, db.UpdateContactParams{
		ID:           id,
		FullName:     req.FullName,
		Cadence:      req.Cadence,
		ProfilePhoto: req.ProfilePhoto,
	})
	if err != nil {
		return nil, err
	}

	contact := convertDbContact(dbContact)
	return &contact, nil
}

// UpdateContactLocationCacheTx refreshes the derived location cache column from
// the knowledge store (nil clears it to NULL). The knowledge-cache consumer is
// the sole writer of this column; it recomputes the value from the
// current-accepted lives_in edge's place-node label.
func (r *ContactRepository) UpdateContactLocationCacheTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, location *string) error {
	if err := SetDerivedWriterTx(ctx, tx, DerivedWriterKnowledgeCache); err != nil {
		return err
	}
	return db.New(tx).UpdateContactLocationCache(ctx, db.UpdateContactLocationCacheParams{
		ID:       id,
		Location: location,
	})
}

// UpdateContactBirthdayCacheTx refreshes the derived birthday cache column from
// the knowledge store (nil clears it to NULL). Sole-writer consumer path.
func (r *ContactRepository) UpdateContactBirthdayCacheTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, birthday *time.Time) error {
	if err := SetDerivedWriterTx(ctx, tx, DerivedWriterKnowledgeCache); err != nil {
		return err
	}
	return db.New(tx).UpdateContactBirthdayCache(ctx, db.UpdateContactBirthdayCacheParams{
		ID:       id,
		Birthday: birthday,
	})
}

// UpdateContactHowMetCacheTx refreshes the derived how_met cache column from the
// knowledge store (nil clears it to NULL). Sole-writer consumer path.
func (r *ContactRepository) UpdateContactHowMetCacheTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, howMet *string) error {
	if err := SetDerivedWriterTx(ctx, tx, DerivedWriterKnowledgeCache); err != nil {
		return err
	}
	return db.New(tx).UpdateContactHowMetCache(ctx, db.UpdateContactHowMetCacheParams{
		ID:     id,
		HowMet: howMet,
	})
}

// SnapshotContactCadenceFields returns the four cadence columns
// (last_contacted, last_outreach_at, last_response_at, contact_by) for
// the given contact. Opens a short-lived own-tx on the configured pool
// — callers MUST NOT be inside an existing tx that they'd starve by
// taking another pool connection. Intended for any path that needs a
// post-image read outside a caller's tx. Returns db.ErrNotFound when
// the contact is soft-deleted.
//
// Requires SetPool to have been called. Returns an error otherwise.
func (r *ContactRepository) SnapshotContactCadenceFields(
	ctx context.Context, id uuid.UUID,
) (*ContactCadenceFields, error) {
	if r.pool == nil {
		return nil, errors.New("contact repo: SnapshotContactCadenceFields requires SetPool (pool not configured)")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin snapshot tx: %w", err)
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			// Best-effort rollback on a read-only tx — swallow.
			_ = rbErr
		}
	}()

	row, err := db.New(tx).SnapshotContactCadenceFields(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, fmt.Errorf("snapshot cadence fields: %w", err)
	}
	return &ContactCadenceFields{
		LastContacted:      utcPtr(row.LastContacted),
		LastOutreachAt:     utcPtr(row.LastOutreachAt),
		LastResponseAt:     utcPtr(row.LastResponseAt),
		ContactBy:          utcPtr(row.ContactBy),
		AwaitingReplyUntil: utcPtr(row.AwaitingReplyUntil),
	}, nil
}

// SoftDeleteContact soft deletes a contact
func (r *ContactRepository) SoftDeleteContact(ctx context.Context, id uuid.UUID) error {
	return r.queries.SoftDeleteContact(ctx, id)
}

// SoftDeleteContactTx is the tx-bound variant of SoftDeleteContact. The service
// soft-delete path uses it so the contact soft-delete and the person-node
// deleted_at propagation (node.id == contact.id) commit atomically.
func (r *ContactRepository) SoftDeleteContactTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	return db.New(tx).SoftDeleteContact(ctx, id)
}

// HardDeleteContact permanently deletes a contact and, in the same statement,
// its person node (guarded: a node an assertion still references survives).
// Test-cleanup only — zero production callers.
func (r *ContactRepository) HardDeleteContact(ctx context.Context, id uuid.UUID) error {
	return r.queries.TestHardDeleteContactWithNode(ctx, id)
}

// CountContacts returns the total number of active contacts matching the
// same filters (and optional search) as ListContacts. Limit/Offset/Sort/Order
// are ignored.
func (r *ContactRepository) CountContacts(ctx context.Context, params ListContactsParams) (int64, error) {
	asOf := asOfDate(params.AsOfDate)
	return r.queries.CountContacts(ctx, db.CountContactsParams{
		CadenceFilter:  params.CadenceFilter,
		FollowupFilter: params.FollowupFilter,
		DueFilter:      params.DueFilter,
		DueThrough:     dueThrough(params.DueThrough, asOf),
		SearchQuery:    searchQuery(params.Query),
		AsOfDate:       asOf,
	})
}

// searchQuery is the contact-list queries' search_query: the term without
// surrounding whitespace, or nil (no search) when nothing else remains. The
// substring match takes the term whole, so a blank term would match every
// contact whose name or method value holds a space.
func searchQuery(term string) *string {
	return nilIfEmpty(strings.TrimSpace(term))
}

func asOfDate(t time.Time) time.Time {
	if t.IsZero() {
		return cadence.Today(accelerated.GetCurrentTime())
	}
	return t
}

func dueThrough(t, fallback time.Time) time.Time {
	if t.IsZero() {
		return fallback
	}
	return t
}

// ListContactIDsParams represents parameters for listing contact IDs
type ListContactIDsParams struct {
	Sort           string    `json:"sort,omitempty"`
	Order          string    `json:"order,omitempty"`
	Search         string    `json:"search,omitempty"`
	CadenceFilter  string    `json:"cadence_filter,omitempty"`
	FollowupFilter string    `json:"followup_filter,omitempty"`
	AsOfDate       time.Time `json:"as_of_date,omitempty"`
}

// ListContactIDs retrieves a list of contact IDs with optional sorting and search.
// This is a lightweight method for navigation purposes.
func (r *ContactRepository) ListContactIDs(ctx context.Context, params ListContactIDsParams) ([]uuid.UUID, error) {
	asOf := asOfDate(params.AsOfDate)
	dbIDs, err := r.queries.ListContactIDs(ctx, db.ListContactIDsParams{
		CadenceFilter:  params.CadenceFilter,
		FollowupFilter: params.FollowupFilter,
		DueFilter:      "",
		DueThrough:     asOf,
		SearchQuery:    searchQuery(params.Search),
		SortField:      params.Sort,
		SortOrder:      params.Order,
		AsOfDate:       asOf,
	})
	if err != nil {
		return nil, err
	}

	return dbIDs, nil
}

// ContactMatch represents a potential contact match with similarity score
type ContactMatch struct {
	Contact    Contact
	Similarity float64
}

// FindSimilarContacts finds contacts with similar names using fuzzy matching
// Returns contacts with similarity above the threshold, ordered by similarity (highest first)
func (r *ContactRepository) FindSimilarContacts(ctx context.Context, name string, threshold float64, limit int32) ([]ContactMatch, error) {
	rows, err := r.queries.FindSimilarContacts(ctx, db.FindSimilarContactsParams{
		SearchName:  name,
		Threshold:   float32(threshold),
		ResultLimit: limit,
	})
	if err != nil {
		return nil, err
	}

	matches := make([]ContactMatch, 0, len(rows))
	for _, row := range rows {
		// Convert UUID
		contactID := row.ID

		// Parse contact methods from JSON
		var methods []ContactMethod
		if len(row.MethodsJson) > 0 {
			// Unmarshal JSON into temporary struct
			var methodData []struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			}
			if err := json.Unmarshal(row.MethodsJson, &methodData); err != nil {
				logger.Warn().Err(err).Str("contact_id", contactID.String()).Msg("failed to unmarshal contact methods JSON")
			} else {
				methods = make([]ContactMethod, len(methodData))
				for i, m := range methodData {
					methods[i] = ContactMethod{
						Type:  m.Type,
						Value: m.Value,
					}
				}
			}
		}

		matches = append(matches, ContactMatch{
			Contact: Contact{
				ID:       contactID,
				FullName: row.FullName,
				Methods:  methods,
			},
			Similarity: float64(row.NameSimilarity),
		})
	}

	return matches, nil
}

// BatchContactInput represents input for batch matching
type BatchContactInput struct {
	CandidateID   string // External contact ID for result grouping
	CandidateName string // Name to match against
}

// BatchContactMatch represents matches for a single candidate
type BatchContactMatch struct {
	CandidateID string         // External contact ID
	Matches     []ContactMatch // Matching contacts ordered by similarity
}

// FindSimilarContactsBatch finds similar contacts for multiple names in one query.
// Returns matches grouped by candidate ID, preserving order of inputs.
// Candidates with empty names should be filtered out before calling this method.
func (r *ContactRepository) FindSimilarContactsBatch(
	ctx context.Context,
	inputs []BatchContactInput,
	threshold float64,
	limitPerCandidate int32,
) ([]BatchContactMatch, error) {
	if len(inputs) == 0 {
		return []BatchContactMatch{}, nil
	}

	// Build input arrays
	names := make([]string, len(inputs))
	ids := make([]string, len(inputs))
	for i, input := range inputs {
		names[i] = input.CandidateName
		ids[i] = input.CandidateID
	}

	rows, err := r.queries.FindSimilarContactsBatch(ctx, db.FindSimilarContactsBatchParams{
		CandidateNames:    names,
		CandidateIds:      ids,
		Threshold:         float32(threshold),
		LimitPerCandidate: limitPerCandidate,
	})
	if err != nil {
		return nil, err
	}

	// Group results by candidate ID
	resultMap := make(map[string][]ContactMatch)
	for _, row := range rows {
		// Convert UUID
		contactID := row.ContactID

		// Parse contact methods from JSON
		var methods []ContactMethod
		if len(row.MethodsJson) > 0 {
			var methodData []struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			}
			if err := json.Unmarshal(row.MethodsJson, &methodData); err != nil {
				logger.Warn().Err(err).Str("contact_id", contactID.String()).Str("candidate_id", row.CandidateID).Msg("failed to unmarshal contact methods JSON in batch")
			} else {
				methods = make([]ContactMethod, len(methodData))
				for i, m := range methodData {
					methods[i] = ContactMethod{
						Type:  m.Type,
						Value: m.Value,
					}
				}
			}
		}

		match := ContactMatch{
			Contact: Contact{
				ID:       contactID,
				FullName: row.ContactName,
				Methods:  methods,
			},
			Similarity: float64(row.NameSimilarity),
		}

		resultMap[row.CandidateID] = append(resultMap[row.CandidateID], match)
	}

	// Preserve input order and include empty results for candidates with no matches
	results := make([]BatchContactMatch, len(inputs))
	for i, input := range inputs {
		matches := resultMap[input.CandidateID]
		if matches == nil {
			matches = []ContactMatch{}
		}
		results[i] = BatchContactMatch{
			CandidateID: input.CandidateID,
			Matches:     matches,
		}
	}

	return results, nil
}

// ListOverdueContacts retrieves contacts whose contact_by date is before today.
// The today parameter should be the current date in server timezone (use cadence.Today()).
func (r *ContactRepository) ListOverdueContacts(ctx context.Context, today time.Time, limit int32) ([]Contact, error) {
	dbContacts, err := r.queries.ListOverdueContacts(ctx, db.ListOverdueContactsParams{
		Today:      today,
		LimitCount: limit,
	})
	if err != nil {
		return nil, err
	}

	contacts := make([]Contact, len(dbContacts))
	for i, dbContact := range dbContacts {
		contacts[i] = convertDbContact(dbContact)
	}

	return contacts, nil
}

// ListContactsWithContactBy retrieves contacts that have a contact_by date set.
// Used primarily in testing mode to do in-memory timestamp filtering.
func (r *ContactRepository) ListContactsWithContactBy(ctx context.Context, limit int32) ([]Contact, error) {
	dbContacts, err := r.queries.ListContactsWithContactBy(ctx, limit)
	if err != nil {
		return nil, err
	}

	contacts := make([]Contact, len(dbContacts))
	for i, dbContact := range dbContacts {
		contacts[i] = convertDbContact(dbContact)
	}

	return contacts, nil
}

// ContactKnowledgeColumns is one non-deleted contact's location/birthday/how_met
// cache values plus its created_at, the source for the knowledge-column backfill.
type ContactKnowledgeColumns struct {
	ContactID uuid.UUID
	Location  *string
	Birthday  *time.Time
	HowMet    *string
	CreatedAt time.Time
}

// ListContactsWithKnowledgeColumns returns every non-deleted contact whose
// location/birthday/how_met cache column still holds a value — the backfill
// source for --migrate-contact-knowledge-columns.
func (r *ContactRepository) ListContactsWithKnowledgeColumns(ctx context.Context) ([]ContactKnowledgeColumns, error) {
	rows, err := r.queries.ListContactsWithKnowledgeColumns(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ContactKnowledgeColumns, 0, len(rows))
	for _, row := range rows {
		// contact.id is a non-null PK, so an invalid id is unreachable; skip it
		// defensively rather than emit a uuid.Nil-keyed row a caller would then
		// assert against the wrong (nil) subject node.
		if row.ID == uuid.Nil {
			continue
		}
		rec := ContactKnowledgeColumns{
			ContactID: row.ID,
			Birthday:  utcPtr(row.Birthday),
			CreatedAt: deref(row.CreatedAt),
		}
		rec.Location = row.Location
		rec.HowMet = row.HowMet
		out = append(out, rec)
	}
	return out, nil
}

// RecomputeContactDatesAfterDeleteTx surgically rolls back the contact's
// date columns after a derived interaction at `deletedAt` was soft-deleted.
// It is the REMOVAL counterpart to CadenceUpdater's additive forward path:
// a timestamp column is touched ONLY when the removed interaction was its
// source (column == deletedAt), rolling to MAX(remaining live interactions
// of its direction subset) or NULL when none remain — preserving creation-
// set values and still-live later interactions. contact_by is decided in Go
// via cadence.CalculateContactBy (environment-aware) so it matches the
// forward writer exactly and never clobbers a Todoist/user override.
//
// Orchestration (all on the caller's tx): LockContactForDateRecompute
// (FOR UPDATE on the contact row, as a separate statement) →
// ComputeContactDatesAfterDelete (interaction aggregate + contact read, now at
// a snapshot that includes any writer that committed while we waited for the
// lock) → Go contact_by decision → WriteContactDatesAfterDelete. The lock is
// held across the write so a concurrent cadence/interaction writer on the same
// contact cannot interleave a stale overwrite, and the aggregate cannot miss a
// concurrently-inserted interaction.
//
// Returns db.ErrNotFound when the contact was soft-deleted between the
// decline publish and consume (the read filters deleted_at IS NULL); the
// caller treats that as a benign no-op (the interaction is already
// soft-deleted; a deleted contact needs no recompute).
func (r *ContactRepository) RecomputeContactDatesAfterDeleteTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, deletedAt time.Time, watchdog config.WatchdogConfig) error {
	return recomputeContactDatesAfterDelete(ctx, tx, contactID, deletedAt, watchdog)
}

// LockContactForDateRecomputeTx acquires the contact-row FOR UPDATE lock
// inside the caller's tx (LockContactCadenceTx). Returns db.ErrNotFound when
// the contact is soft-deleted.
func (r *ContactRepository) LockContactForDateRecomputeTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) error {
	return LockContactCadenceTx(ctx, tx, contactID)
}

// LockContactCadenceTx takes the contact's cadence row lock (FOR UPDATE on
// the contact row) in the caller's tx and holds it until the tx ends. Every
// cadence write that decides its values from the contact's current cadence
// state takes it before that read, and after any correction lock its tx
// takes: a correction recompute holds the same lock, so the read sees either
// the state before the correction, with the correction waiting for this tx,
// or the state the committed correction left. Returns db.ErrNotFound when
// the contact is soft-deleted.
func LockContactCadenceTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) error {
	if _, err := db.New(tx).LockContactForDateRecompute(ctx, contactID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.ErrNotFound
		}
		return err
	}
	return nil
}

// TestLockContactForUpdateNoWaitTx is a TEST-ONLY probe: it reads the contact
// row with FOR UPDATE NOWAIT inside the caller's tx, returning a lock-conflict
// error immediately (without blocking) when another tx holds a conflicting
// lock on the row. Used by the recompute lock-ordering regression test.
// Production code must NOT call this. Returns db.ErrNotFound when no row.
func (r *ContactRepository) TestLockContactForUpdateNoWaitTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) error {
	if _, err := db.New(tx).TestLockContactForUpdateNoWait(ctx, contactID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.ErrNotFound
		}
		return err
	}
	return nil
}

// TestCadenceSeed is the field set for the cadence test fixtures. A nil field
// leaves its column unchanged; a non-nil field overwrites it unconditionally.
// There is deliberately no way to write NULL — no fixture needs it, and adding
// one would mean distinguishing "absent" from "explicitly null" in a struct
// whose whole job is brevity at 20 call sites.
type TestCadenceSeed struct {
	LastContacted      *time.Time
	LastInteractionAt  *time.Time
	LastOutreachAt     *time.Time
	LastResponseAt     *time.Time
	ContactBy          *time.Time
	AwaitingReplyUntil *time.Time
}

// params maps the seed onto the PRODUCTION unconditional cadence query. The
// fixture reuses UpdateContactCadenceUnconditional rather than minting a
// near-identical test query, so fixture semantics cannot drift from the
// writer whose behavior they stand in for.
func (s TestCadenceSeed) params(id uuid.UUID) db.UpdateContactCadenceUnconditionalParams {
	return db.UpdateContactCadenceUnconditionalParams{
		ApplyLastContacted:      s.LastContacted != nil,
		LastContacted:           s.LastContacted,
		ApplyLastInteractionAt:  s.LastInteractionAt != nil,
		LastInteractionAt:       s.LastInteractionAt,
		ApplyLastOutreachAt:     s.LastOutreachAt != nil,
		LastOutreachAt:          s.LastOutreachAt,
		ApplyLastResponseAt:     s.LastResponseAt != nil,
		LastResponseAt:          s.LastResponseAt,
		ApplyContactBy:          s.ContactBy != nil,
		ContactBy:               s.ContactBy,
		ApplyAwaitingReplyUntil: s.AwaitingReplyUntil != nil,
		AwaitingReplyUntil:      s.AwaitingReplyUntil,
		ApplyClearSkipState:     false,
		ID:                      id,
	}
}

// TestKnowledgeSeed is the knowledge-column counterpart. Same nil semantics.
type TestKnowledgeSeed struct {
	Location *string
	Birthday *time.Time
	HowMet   *string
}

// TestSeedContactCadenceFieldsTx is a TEST-ONLY fixture writer: it declares the
// cadence owner on the caller's tx and writes the requested columns.
// Production code must NOT call it; both sole-writer guards inventory this
// symbol and will fail the build if it appears outside the allowlist.
func (r *ContactRepository) TestSeedContactCadenceFieldsTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, seed TestCadenceSeed) error {
	if err := SetDerivedWriterTx(ctx, tx, DerivedWriterCadence); err != nil {
		return err
	}
	return db.New(tx).UpdateContactCadenceUnconditional(ctx, seed.params(id))
}

// TestSeedContactCadenceFields is the pool-level variant, for the 19 fixture
// sites that have no transaction of their own. It opens a short-lived tx so the
// SET LOCAL and the UPDATE share one, mirroring SnapshotContactCadenceFields.
// Requires SetPool. Production code must NOT call it.
func (r *ContactRepository) TestSeedContactCadenceFields(ctx context.Context, id uuid.UUID, seed TestCadenceSeed) error {
	if r.pool == nil {
		return errors.New("contact repo: TestSeedContactCadenceFields requires SetPool (pool not configured)")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin cadence seed tx: %w", err)
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			_ = rbErr
		}
	}()
	if err := r.TestSeedContactCadenceFieldsTx(ctx, tx, id, seed); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// TestSeedContactSkipState is a TEST-ONLY fixture writer for the active skip
// projection. It uses the production skip query so migration tests can verify
// that historical repairs leave skip state untouched.
func (r *ContactRepository) TestSeedContactSkipState(ctx context.Context, id uuid.UUID, nextContactBy, skippedAt time.Time, reason string) error {
	if r.pool == nil {
		return errors.New("contact repo: TestSeedContactSkipState requires SetPool (pool not configured)")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin skip seed tx: %w", err)
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			_ = rbErr
		}
	}()
	if err := SetDerivedWriterTx(ctx, tx, DerivedWriterCadence); err != nil {
		return err
	}
	if err := db.New(tx).ApplyContactSkip(ctx, db.ApplyContactSkipParams{
		NextContactBy: nextContactBy,
		SkippedAt:     skippedAt,
		Reason:        reason,
		ID:            id,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// TestWriteCadenceColumnsWithoutGUCTx deliberately writes cadence columns
// WITHOUT declaring an owner. It exists solely so the derived-writer trigger's
// rejection tests can attempt an unauthorized write: raw SQL in Go is banned
// (raw_sql_static_test.go) and every other path now declares an owner, so
// without this there would be no legal way to observe a rejection. It also
// serves the wrong-owner tests, where the caller declares some OTHER value
// earlier in the same tx and this call leaves that declaration in force.
// Production code must NOT call it.
func (r *ContactRepository) TestWriteCadenceColumnsWithoutGUCTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, seed TestCadenceSeed) error {
	return db.New(tx).UpdateContactCadenceUnconditional(ctx, seed.params(id))
}

// TestWriteKnowledgeColumnsWithoutGUCTx is the knowledge-side counterpart.
// Writes only the non-nil fields, each through its existing cache query, with
// no owner declared. Same rationale, same prohibition.
func (r *ContactRepository) TestWriteKnowledgeColumnsWithoutGUCTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, seed TestKnowledgeSeed) error {
	q := db.New(tx)
	if seed.Location != nil {
		if err := q.UpdateContactLocationCache(ctx, db.UpdateContactLocationCacheParams{
			ID: id, Location: seed.Location,
		}); err != nil {
			return err
		}
	}
	if seed.Birthday != nil {
		if err := q.UpdateContactBirthdayCache(ctx, db.UpdateContactBirthdayCacheParams{
			ID: id, Birthday: seed.Birthday,
		}); err != nil {
			return err
		}
	}
	if seed.HowMet != nil {
		if err := q.UpdateContactHowMetCache(ctx, db.UpdateContactHowMetCacheParams{
			ID: id, HowMet: seed.HowMet,
		}); err != nil {
			return err
		}
	}
	return nil
}

// recomputeContactDatesAfterDelete is the shared orchestration body for
// RecomputeContactDatesAfterDeleteTx. Declares the cadence owner, locks the
// contact row, reads the recomputed timestamps + the fields the contact_by
// decision needs, decides contact_by in Go, then writes — all inside the
// caller's tx, which is what lets the lock-then-aggregate serialization and
// the derived-writer declaration share one transaction.
func recomputeContactDatesAfterDelete(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, deletedAt time.Time, watchdog config.WatchdogConfig) error {
	if err := SetDerivedWriterTx(ctx, tx, DerivedWriterCadence); err != nil {
		return err
	}
	q := db.New(tx)
	// Acquire the contact-row lock as a SEPARATE statement first: once held
	// (waiting out any concurrent interaction/cadence writer), the subsequent
	// ComputeContactDatesAfterDelete runs at a fresh snapshot that includes
	// that writer's just-committed interaction rows, so the aggregate cannot
	// miss a concurrently-inserted interaction.
	if _, err := q.LockContactForDateRecompute(ctx, contactID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.ErrNotFound
		}
		return err
	}

	row, err := q.ComputeContactDatesAfterDelete(ctx, contactID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.ErrNotFound
		}
		return err
	}

	// The query can no longer type the four recomputed columns itself: sqlc's
	// static analyzer types a cast aggregate as NOT NULL and an uncast
	// CASE/aggregate as interface{}, and "NULL when none remain" is this
	// query's documented contract. So it returns only the two raw aggregates
	// (new_non_outbound / new_outreach, each NULL when no live interaction of
	// that direction subset remains) plus the pre-image columns, and the
	// per-column CASE that used to run in SQL runs here instead.
	nonOutbound, err := scanNullableTime(row.NewNonOutbound)
	if err != nil {
		return fmt.Errorf("scan new_non_outbound: %w", err)
	}
	outreach, err := scanNullableTime(row.NewOutreach)
	if err != nil {
		return fmt.Errorf("scan new_outreach: %w", err)
	}
	nonOutbound, outreach = utcPtr(nonOutbound), utcPtr(outreach)

	newLastContacted := recomputeColumn(row.OldLastContacted, deletedAt, nonOutbound)
	newLastInteractionAt := recomputeColumn(row.OldLastInteractionAt, deletedAt, nonOutbound)
	newLastResponseAt := recomputeColumn(row.OldLastResponseAt, deletedAt, nonOutbound)
	newLastOutreachAt := recomputeColumn(row.OldLastOutreachAt, deletedAt, outreach)

	newContactBy := decideContactByAfterDelete(row, newLastContacted)
	var newAwaitingReplyUntil *time.Time
	if newLastOutreachAt != nil && row.Cadence != nil && *row.Cadence != "" {
		if days := watchdog.DaysForCadence(*row.Cadence); days > 0 {
			deadline := cadence.AwaitingReplyUntil(*newLastOutreachAt, days)
			newAwaitingReplyUntil = &deadline
		}
	}

	return q.WriteContactDatesAfterDelete(ctx, db.WriteContactDatesAfterDeleteParams{
		NewLastContacted:      newLastContacted,
		NewLastInteractionAt:  newLastInteractionAt,
		NewLastResponseAt:     newLastResponseAt,
		NewLastOutreachAt:     newLastOutreachAt,
		NewContactBy:          newContactBy,
		NewAwaitingReplyUntil: newAwaitingReplyUntil,
		ID:                    contactID,
	})
}

// recomputeColumn reproduces the removed SQL "CASE WHEN column =
// deleted_at_ts THEN <agg> ELSE column END": a date column is touched ONLY
// when the just-deleted interaction was its recorded source — i.e. the
// pre-image value exactly equals deletedAt — in which case it rolls forward
// to agg (nil when no live interaction of that direction subset remains);
// otherwise the existing value is preserved untouched.
func recomputeColumn(old *time.Time, deletedAt time.Time, agg *time.Time) *time.Time {
	if old != nil && old.Equal(deletedAt) {
		return agg
	}
	return utcPtr(old)
}

// decideContactByAfterDelete computes the contact_by value to write after a
// removal, mirroring the forward writer's environment-aware
// cadence.CalculateContactBy. It NEVER clobbers a Todoist/user override:
//
//   - If last_contacted did not move (new == old) or there is no cadence,
//     contact_by is preserved as-is.
//   - Else, if the existing contact_by differs from what the cadence would
//     have produced for old_last_contacted, a Todoist/user override landed
//     since the interaction; contact_by is preserved.
//   - Else (override-free), contact_by is re-derived from the new base
//     (new_last_contacted, or created_at when it rolled to NULL) so the
//     removed interaction's own contribution is undone exactly.
//
// newLastContacted is the already-recomputed last_contacted value (see
// recomputeColumn) — the row itself no longer carries it, since that
// computation now happens in Go rather than in the query.
func decideContactByAfterDelete(row *db.ComputeContactDatesAfterDeleteRow, newLastContacted *time.Time) *time.Time {
	oldContactBy := row.OldContactBy

	cadenceStr := ""
	if row.Cadence != nil {
		cadenceStr = *row.Cadence
	}
	if cadenceStr == "" {
		return oldContactBy
	}

	oldLastContacted := utcPtr(row.OldLastContacted)

	// last_contacted did not move → contact_by is not implicated; preserve.
	if !lastContactedMoved(oldLastContacted, newLastContacted) {
		return oldContactBy
	}

	cadenceType, err := cadence.ParseCadence(cadenceStr)
	if err != nil {
		return oldContactBy
	}

	// Override guard: if the stored contact_by differs from what the cadence
	// would have produced for the old last_contacted, a Todoist/user override
	// landed since the interaction; preserve it.
	if oldLastContacted != nil && row.OldContactBy != nil &&
		!ContactByIsDerived(*row.OldContactBy, oldLastContacted.Add(cadence.GetCadenceDuration(cadenceType)), row.LastSkippedAt != nil, row.ContactByDirectSetValue) {
		return oldContactBy
	}

	// Override-free: re-derive contact_by from the new base. When
	// last_contacted rolled to NULL, fall back to created_at so a cadence
	// contact is never dropped from due tracking.
	base := newLastContacted
	if base == nil {
		createdAt := utcPtr(row.CreatedAt)
		base = createdAt
	}
	if base == nil {
		// No base to compute from (should not happen — created_at is NOT
		// NULL). Preserve rather than write a garbage value.
		return oldContactBy
	}
	newCb := cadence.CalculateContactBy(*base, cadenceType)
	return &newCb
}

// lastContactedMoved reports whether last_contacted changed between the
// pre- and post-recompute values (including NULL transitions).
func lastContactedMoved(old, new *time.Time) bool {
	if old == nil && new == nil {
		return false
	}
	if old == nil || new == nil {
		return true
	}
	return !old.Equal(*new)
}

// ContactByIsDerived reports whether the stored contact_by DATE is the date
// the cadence gives for due, the instant the contact's base (last_contacted,
// else created_at) plus the cadence interval, compared at DATE precision;
// otherwise the user set it (a Todoist deadline edit, a skip). The forward
// writer stores due's date in time.Local (cadence.CalculateContactBy). A
// contact_by written while the CRM read calendar days in UTC, before the
// backend image set TZ, holds due's UTC date instead, which differs when due
// falls between midnight UTC and midnight in time.Local, so the UTC date also
// reads as derived. It does not when the contact's skip is in effect or
// contact_by is the date the user set directly (directSetValue): either one
// is an override, even on the day the UTC date names. The delete recompute
// and the recording of an interaction (CadenceUpdater.buildInteractionWrite)
// both decide with it.
func ContactByIsDerived(contactBy, due time.Time, skipInEffect bool, directSetValue *time.Time) bool {
	stored := cadence.CalendarDate(contactBy)
	if stored.Equal(cadence.CalendarDate(cadence.DateOnly(due))) {
		return true
	}
	if skipInEffect || (directSetValue != nil && stored.Equal(cadence.CalendarDate(*directSetValue))) {
		return false
	}
	return stored.Equal(cadence.CalendarDate(due.UTC()))
}

// ContactHoldings counts what a contact holds beyond its own row.
type ContactHoldings = db.CountContactHoldingsRow

// CountHoldings counts the contact's methods, notes, live interactions,
// household memberships, accepted or proposed removals of it from an
// interaction, and its other accepted or proposed assertions that name it.
func (r *ContactRepository) CountHoldings(ctx context.Context, id uuid.UUID) (ContactHoldings, error) {
	row, err := r.queries.CountContactHoldings(ctx, id)
	if err != nil {
		return ContactHoldings{}, err
	}
	return *row, nil
}
