package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/consumer/consumerjobs"
	"personal-crm/backend/internal/contacttask"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/events"
	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/todoist"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

type ContactMethodInput struct {
	Type      string
	Value     string
	IsPrimary bool
}

type OverdueContact struct {
	Contact         repository.Contact
	DaysOverdue     int
	NextDueDate     time.Time
	SuggestedAction string
}

// FollowUpConsumer is the subset of *consumer.FollowUpManager that
// ContactService depends on. ApplyInteraction is the
// direct-invoke path for non-bus callers (Todoist completion wrapper,
// Promote/ExtendInteraction). All remote effects leave via
// todoist_task_op jobs enqueued in the caller's tx, so no post-commit
// closure is returned.
//
// Interface lives here (not on the consumer) so tests can stub
// follow-up behavior without building the full consumer graph.
type FollowUpConsumer interface {
	ApplyInteraction(ctx context.Context, tx pgx.Tx, req repository.ApplyInteractionRequest) error
	correctionFollowUp
}

// cadenceWriter abstracts the direct-invoke write surface of
// *consumer.CadenceUpdater that ContactService needs.
// Defined as a narrow interface so tests can stub it without importing
// the consumer package graph, and so the service layer's dependency
// stays unambiguous.
type cadenceWriter interface {
	// ApplyInteraction applies the cadence side-effects of
	// ExtendInteraction + PromoteInteractionToMutual (direction-conditional
	// and forward-only, whatever the source).
	ApplyInteraction(ctx context.Context, tx pgx.Tx, req repository.ApplyInteractionRequest) error
	// BulkApply applies per-field forward-max cadence writes for merge.
	BulkApply(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, fields repository.ContactCadenceFields) error
	// ApplyContactByOverride applies a user-driven cadence edit. Takes
	// the unconditional branch so cadence clears or backdates work.
	ApplyContactByOverride(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, contactBy *time.Time) error
	ApplyAwaitingReplyUntilOverride(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, until *time.Time) error
	ApplySkip(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, nextContactBy, skippedAt time.Time, reason string) error
	ApplyUndoSkip(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) error
	ApplyRestoredSkip(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, contactBy, skippedAt time.Time, skippedContactBy *time.Time, reason string) error
	correctionCadence
}

// SkipReasonUI is the only skip reason the CRM writes (#212).
const SkipReasonUI = "ui"

var (
	ErrSkipRequiresCadence = errors.New("skip cycle: contact has no cadence")
	ErrUndoSkipUnavailable = errors.New("undo skip: no skip is in effect")
)

type ContactService struct {
	database          *db.Database
	contactRepo       *repository.ContactRepository
	contactMethodRepo *repository.ContactMethodRepository
	interactionRepo   *repository.InteractionRepository
	contactTaskRepo   *repository.ContactTaskRepository
	// followUp is the FollowUpManager consumer — the sole writer of
	// contact_task.kind='follow_up' lifecycle. Passed to
	// NewContactService. Nil-tolerant: when nil, applyFollowUpInlineTx
	// no-ops and non-bus follow-up work is silently skipped. Non-bus
	// callers (Todoist completion path, Promote/Extend) route through
	// followUp.ApplyInteraction inline in the caller's tx via
	// applyFollowUpInlineTx.
	followUp FollowUpConsumer
	// bus is the event bus used to publish contact_methods.added on
	// method-adding mutations. Required in production wiring (main.go).
	// Nil-safe for tests that don't exercise the rematch dispatch path —
	// the publisher short-circuits when nil and leaves rematchJobID as
	// uuid.Nil in the response.
	bus *events.Bus
	// rematchRegistry is the narrow contract for registering an in-memory
	// job entry synchronously so GET /rematch/jobs/:id works immediately
	// after publish. Implemented by *RematchService. Required alongside
	// bus in production; nil-safe for tests.
	rematchRegistry RematchRegistry
	// cadence is the direct-invoke writer, the sole writer of the four
	// cadence columns. Passed to NewContactService.
	// When nil, MergeContacts / ExtendInteraction /
	// PromoteInteractionToMutual / cadence-edit UpdateContact paths
	// return an error rather than silently no-op-ing on a code path
	// that was supposed to mutate cadence state.
	cadence cadenceWriter
	// knowledge emits the lives_in/birthday/how_met assertions for
	// location/birthday/how_met and refreshes the derived cache columns
	// inline (the authority flip — the assertion store is the source of
	// truth, the columns are a cache). Built by NewContactService from the
	// (assertSvc, knowledgeCache) pair when both are provided; left nil
	// when neither is (a half-set pair is a constructor-time panic). When
	// nil, CreateContact / UpdateContact / MergeContacts return an error
	// rather than silently dropping a location/birthday/how_met write (the
	// columns are no longer written by the contact SQL).
	knowledge *knowledgeWriter
	// corrections recomputes a merge survivor's cadence fields and follow-up
	// tasks from its effective participation, as a correction of interactions
	// does, when the merge makes a correction cover an observation it did not
	// cover before (MergeContacts). Only its participation reads and recompute
	// are used, so it holds only their dependencies.
	corrections *InteractionCorrectionService
	// commsRepo carries the savepoint-wrapped comms_message merge repoint
	// (dedup soft-delete + repoint with one scoped retry). Constructed
	// internally from database.Queries — no new constructor arg.
	commsRepo *repository.CommsMessageRepository
	// taskCloseEnqueuer inserts the durable Todoist close job for automated
	// contact_task rows the merge closes with a REAL external id. Injected
	// via SetTaskCloseEnqueuer after construction (a cross-block dependency:
	// the river client is decided later). taskCloseConfigured tracks "setter called"
	// separately from taskCloseRemoteEnabled: setter never called + eligible
	// refs exist → error (wiring bug); called with remoteEnabled=false
	// (follow-up mode 'off', the documented completion-disabled emergency
	// override) → WARN + skip enqueue; enabled → enqueue.
	taskCloseEnqueuer      repository.JobEnqueuer
	taskCloseConfigured    bool
	taskCloseRemoteEnabled bool
	// mergeCommitBarrier, when non-nil, is invoked after the in-tx
	// attribution repoints and immediately before the merge tx commit.
	// Test-only hook (InjectMergeCommitBarrierForTest) that makes the
	// concurrent-ingest race deterministic: a test commits a raced
	// source-attributed row from a second connection inside the hook, and
	// the post-commit second pass must repoint it. Nil in production.
	mergeCommitBarrier func()
}

// NewContactService constructs a ContactService. bus and rematchRegistry
// are required for the event-bus rematch path in production:
// CreateContact / UpdateContact / RescanRematch publish
// contact_methods.added through bus and seed the in-memory job entry via
// rematchRegistry. Tests that don't exercise rematch may pass nil for
// both — the publisher silently skips when bus is nil.
//
// The promoted consumer dependencies (cadence, assertSvc+knowledgeCache,
// followUp) carry the nil semantics their former setters had:
//   - cadence: nil ⇒ Merge/Extend/Promote/cadence-edit paths error (they
//     must mutate cadence state; a nil writer is a wiring bug on those paths).
//   - assertSvc + knowledgeCache: both-or-neither. Both non-nil ⇒ the
//     knowledge writer is built; both nil ⇒ knowledge stays nil and the
//     create/update/merge knowledge guards error. A HALF-set pair is a
//     wiring bug and panics at construction (the writer needs both).
//   - followUp: nil-tolerant ⇒ non-bus follow-up work is silently skipped.
func NewContactService(
	database *db.Database,
	contactRepo *repository.ContactRepository,
	contactMethodRepo *repository.ContactMethodRepository,
	interactionRepo *repository.InteractionRepository,
	contactTaskRepo *repository.ContactTaskRepository,
	bus *events.Bus,
	rematchRegistry RematchRegistry,
	cadence cadenceWriter,
	assertSvc *AssertService,
	knowledgeCache knowledgeCacheRefresher,
	followUp FollowUpConsumer,
) *ContactService {
	return &ContactService{
		database:          database,
		contactRepo:       contactRepo,
		contactMethodRepo: contactMethodRepo,
		interactionRepo:   interactionRepo,
		contactTaskRepo:   contactTaskRepo,
		commsRepo:         repository.NewCommsMessageRepository(database.Queries),
		bus:               bus,
		rematchRegistry:   rematchRegistry,
		cadence:           cadence,
		knowledge:         buildKnowledgeWriter(assertSvc, knowledgeCache),
		followUp:          followUp,
		corrections: &InteractionCorrectionService{
			interactions: interactionRepo,
			contacts:     contactRepo,
			cadence:      cadence,
			followUp:     followUp,
		},
	}
}

// buildKnowledgeWriter enforces the both-or-neither knowledge-pair rule shared
// by NewContactService and NewEnrichmentService: both non-nil builds the
// writer, both nil leaves it nil (the "not wired" guards fire), a half-set pair
// panics loudly at construction (a wiring bug — the writer cannot persist
// location/birthday/how_met without both the assert service and the cache).
func buildKnowledgeWriter(assertSvc *AssertService, knowledgeCache knowledgeCacheRefresher) *knowledgeWriter {
	switch {
	case assertSvc != nil && knowledgeCache != nil:
		return newKnowledgeWriter(assertSvc, knowledgeCache)
	case assertSvc == nil && knowledgeCache == nil:
		return nil
	default:
		panic("service: knowledge writer requires both assertSvc and knowledgeCache (or neither)")
	}
}

// SetTaskCloseEnqueuer injects the river job enqueuer MergeContacts uses to
// schedule remote Todoist closes for the source contact's automated tasks.
// remoteCloseEnabled reflects the follow-up mode gate (cutover only): the
// close worker refuses to run outside cutover, so enqueuing in mode 'off'
// would only manufacture failing jobs — MergeContacts skips the enqueue with
// a WARN instead (that mode's documented contract is "completion disabled").
// Calling the setter at all marks the dependency as configured; a merge that
// closes an enqueue-eligible task without the setter ever being called
// errors, surfacing the wiring bug instead of stranding a remote task.
func (s *ContactService) SetTaskCloseEnqueuer(e repository.JobEnqueuer, remoteCloseEnabled bool) {
	s.taskCloseEnqueuer = e
	s.taskCloseConfigured = true
	s.taskCloseRemoteEnabled = remoteCloseEnabled
}

// InjectMergeCommitBarrierForTest installs the test-only pre-commit barrier
// for MergeContacts (see the mergeCommitBarrier field). Must only be called
// before the service is used concurrently; no synchronization is performed.
func (s *ContactService) InjectMergeCommitBarrierForTest(fn func()) {
	s.mergeCommitBarrier = fn
}

// InjectBusForTest swaps the event bus reference after construction.
// Integration tests have a chicken-and-egg dependency where the bus
// needs the ContactService (via InteractionRecorder) AND the
// ContactService needs the bus (to publish contact_methods.added).
// Production main.go resolves this by reordering construction — tests
// can't do that cleanly across many fixtures, so this setter exists
// for test-only bus injection. Must only be called before the
// service is used concurrently; no synchronization is performed.
func (s *ContactService) InjectBusForTest(bus *events.Bus) {
	s.bus = bus
}

func (s *ContactService) GetContact(ctx context.Context, id uuid.UUID) (*repository.Contact, error) {
	contact, err := s.contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, err
	}

	if err := s.attachMethods(ctx, contact); err != nil {
		return nil, err
	}

	return contact, nil
}

// GetContactsByIDs batch-loads live contacts for ids with their methods
// attached, keyed by contact ID. Unknown and soft-deleted IDs are absent.
func (s *ContactService) GetContactsByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*repository.Contact, error) {
	out := make(map[uuid.UUID]*repository.Contact, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	contacts, err := s.contactRepo.GetContactsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	if err := s.attachMethodsToContacts(ctx, contacts); err != nil {
		return nil, err
	}
	for i := range contacts {
		c := contacts[i]
		out[c.ID] = &c
	}
	return out, nil
}

// ListContacts returns one page of contacts matching params with methods
// attached, without running a separate total count query.
func (s *ContactService) ListContacts(ctx context.Context, params repository.ListContactsParams) ([]repository.Contact, error) {
	contacts, err := s.contactRepo.ListContacts(ctx, params)
	if err != nil {
		return nil, err
	}
	if err := s.attachMethodsToContacts(ctx, contacts); err != nil {
		return nil, err
	}
	return contacts, nil
}

// ListUpcomingBirthdays returns live contacts whose upcoming birthday falls
// within [today, today + withinDays] in the CRM timezone.
func (s *ContactService) ListUpcomingBirthdays(ctx context.Context, withinDays, limit, offset int32) ([]repository.UpcomingBirthday, error) {
	today := cadence.Today(accelerated.GetCurrentTime())
	return s.contactRepo.ListUpcomingBirthdays(ctx, today, withinDays, limit, offset)
}

// planSkip is the pure decision: the skipped-to date for a contact, or
// ErrSkipRequiresCadence / a ParseCadence error.
func planSkip(contact *repository.Contact, now time.Time) (time.Time, error) {
	if contact.Cadence == nil || *contact.Cadence == "" {
		return time.Time{}, ErrSkipRequiresCadence
	}
	cadenceType, err := cadence.ParseCadence(*contact.Cadence)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse cadence for skip: %w", err)
	}
	return cadence.NextAfterSkip(contact.ContactBy, cadenceType, now), nil
}

// SkipCycle skips the contact's current cadence cycle, ends any live
// follow-up thread, and records skip state atomically.
func (s *ContactService) SkipCycle(ctx context.Context, id uuid.UUID) (contact *repository.Contact, err error) {
	if s.cadence == nil {
		return nil, errors.New("skip cycle: cadence updater not wired")
	}
	tx, err := s.database.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) && err == nil {
			err = rollbackErr
		}
	}()

	contact, _, err = s.SkipCycleTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	if err = s.attachMethods(ctx, contact); err != nil {
		return nil, err
	}
	return contact, nil
}

// SkipCycleTx is SkipCycle inside the caller's transaction. It returns the
// updated contact and the overwrites recorded under the contact's cadence
// lock — ContactFieldClock, ContactFieldAwaitingReplyUntil when an active
// window was cleared, and ContactFieldFollowUpClosed when a pending follow-up
// reminder was completed — so MCP writes can log and revert or refuse cleanly.
func (s *ContactService) SkipCycleTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*repository.Contact, []ContactOverwrite, error) {
	if s.cadence == nil {
		return nil, nil, errors.New("skip cycle: cadence updater not wired")
	}
	// The skip is decided from the contact's current next-contact date, read
	// under its cadence row lock.
	if err := repository.LockContactCadenceTx(ctx, tx, id); err != nil {
		return nil, nil, err
	}
	contactRepo := repository.NewContactRepository(db.New(tx))
	existing, err := contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	now := accelerated.GetCurrentTime()
	next, err := planSkip(existing, now)
	if err != nil {
		return nil, nil, err
	}
	if err = s.cadence.ApplySkip(ctx, tx, id, next, now, SkipReasonUI); err != nil {
		return nil, nil, fmt.Errorf("apply contact skip: %w", err)
	}

	pending, findErr := s.contactTaskRepo.FindPendingFollowUpTx(ctx, tx, id)
	if findErr != nil && !errors.Is(findErr, db.ErrNotFound) {
		return nil, nil, fmt.Errorf("find pending follow-up for skip: %w", findErr)
	}
	if pending != nil {
		updated, updateErr := s.contactTaskRepo.UpdateContactTaskStateTx(ctx, tx, pending.ID, repository.ContactTaskStateCompleted)
		if updateErr != nil {
			return nil, nil, fmt.Errorf("mark follow-up completed for skip: %w", updateErr)
		}
		if updated.ExternalTaskID != "" {
			switch {
			case !s.taskCloseConfigured:
				return nil, nil, errors.New("skip cycle: task close enqueuer not wired (call SetTaskCloseEnqueuer)")
			case !s.taskCloseRemoteEnabled:
				logger.Warn().Str("contact_id", id.String()).Msg("skip: remote task close disabled (follow-up mode off); task closed locally only")
			default:
				if _, err = s.taskCloseEnqueuer.InsertTx(ctx, tx,
					consumerjobs.TodoistTaskOpArgs{ContactTaskID: updated.ID, Op: consumerjobs.TaskOpClose},
					&river.InsertOpts{MaxAttempts: 10}); err != nil {
					return nil, nil, fmt.Errorf("enqueue todoist close for skipped task: %w", err)
				}
			}
		}
	}

	contact, err := contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("refetch contact after skip: %w", err)
	}
	var overwrites []ContactOverwrite
	if previous, current := ContactClockOf(existing), ContactClockOf(contact); !reflect.DeepEqual(previous, current) {
		overwrites = append(overwrites, ContactOverwrite{Field: ContactFieldClock, Previous: previous, Current: current})
	}
	if existing.AwaitingReplyUntil != nil && contact.AwaitingReplyUntil == nil {
		overwrites = append(overwrites, ContactOverwrite{Field: ContactFieldAwaitingReplyUntil, Previous: UTCPtr(existing.AwaitingReplyUntil), Current: nil})
	}
	if pending != nil {
		overwrites = append(overwrites, ContactOverwrite{Field: ContactFieldFollowUpClosed, Previous: nil, Current: pending.ID})
	}
	return contact, overwrites, nil
}

// UndoSkip restores the next-contact date the last skip replaced. It does
// not reopen the awaiting-reply window or any follow-up reminder.
func (s *ContactService) UndoSkip(ctx context.Context, id uuid.UUID) (contact *repository.Contact, err error) {
	if s.cadence == nil {
		return nil, errors.New("undo skip: cadence updater not wired")
	}
	tx, err := s.database.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) && err == nil {
			err = rollbackErr
		}
	}()

	contact, _, err = s.UndoSkipTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	if err = s.attachMethods(ctx, contact); err != nil {
		return nil, err
	}
	return contact, nil
}

// UndoSkipTx is UndoSkip inside the caller's transaction. It returns the
// restored contact and the clock overwrite recorded under the contact's
// cadence lock so MCP writes can log and revert it atomically.
func (s *ContactService) UndoSkipTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*repository.Contact, []ContactOverwrite, error) {
	if s.cadence == nil {
		return nil, nil, errors.New("undo skip: cadence updater not wired")
	}
	// Undo is decided from the contact's current skip state, read under its
	// cadence row lock.
	if err := repository.LockContactCadenceTx(ctx, tx, id); err != nil {
		return nil, nil, err
	}
	contactRepo := repository.NewContactRepository(db.New(tx))
	existing, err := contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if !cadence.UndoSkipAvailable(existing.LastSkippedAt, existing.ContactBy, accelerated.GetCurrentTime()) {
		return nil, nil, ErrUndoSkipUnavailable
	}
	if err = s.cadence.ApplyUndoSkip(ctx, tx, id); err != nil {
		return nil, nil, err
	}
	contact, err := contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("refetch contact after undo skip: %w", err)
	}
	var overwrites []ContactOverwrite
	if previous, current := ContactClockOf(existing), ContactClockOf(contact); !reflect.DeepEqual(previous, current) {
		overwrites = append(overwrites, ContactOverwrite{Field: ContactFieldClock, Previous: previous, Current: current})
	}
	return contact, overwrites, nil
}

// ListContactsPage returns one page of contacts (optionally searched via
// params.Query) plus the total count for the same filters.
func (s *ContactService) ListContactsPage(ctx context.Context, params repository.ListContactsParams) ([]repository.Contact, int64, error) {
	contacts, err := s.contactRepo.ListContacts(ctx, params)
	if err != nil {
		return nil, 0, err
	}

	if err := s.attachMethodsToContacts(ctx, contacts); err != nil {
		return nil, 0, err
	}

	total, err := s.contactRepo.CountContacts(ctx, params)
	if err != nil {
		return nil, 0, err
	}

	return contacts, total, nil
}

// ListContactIDs retrieves a list of contact IDs with optional sorting and search.
// This is a lightweight method for navigation purposes (e.g., keyboard navigation between contacts).
func (s *ContactService) ListContactIDs(ctx context.Context, params repository.ListContactIDsParams) ([]uuid.UUID, error) {
	return s.contactRepo.ListContactIDs(ctx, params)
}

// ErrDuplicateMethodValue reports a contact creation whose methods include two
// of one type with one normalized value as the database normalizes it, which
// PrepareContactMethodInputs' duplicate check does not mirror: one phone
// number written with and without a leading "+", for example. The database's
// unique index refuses the second, and nothing is created.
var ErrDuplicateMethodValue = errors.New("two of the contact's methods have the same value once normalized")

// errCreateKnowledgeNotWired refuses a contact creation without the knowledge
// writer. Authority-flip invariant: location/birthday/how_met are no longer
// written by the contact SQL — they flow from the assertion store via the
// knowledge writer. Refusing to operate without it prevents a silent drop of
// those fields.
var errCreateKnowledgeNotWired = errors.New("create contact: knowledge writer not wired (pass assertSvc+knowledgeCache to NewContactService)")

func (s *ContactService) CreateContact(ctx context.Context, req repository.CreateContactRequest, methods []ContactMethodInput) (contact *repository.Contact, jobID uuid.UUID, err error) {
	if s.knowledge == nil {
		return nil, uuid.Nil, errCreateKnowledgeNotWired
	}
	tx, err := s.database.Pool.Begin(ctx)
	if err != nil {
		return nil, uuid.Nil, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			if err == nil {
				err = rollbackErr
			}
		}
	}()

	contact, jobID, err = s.CreateContactTx(ctx, tx, req, methods)
	if err != nil {
		return nil, uuid.Nil, err
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, uuid.Nil, err
	}

	// RegisterPending seeds the in-memory entry so GET
	// /rematch/jobs/:id returns it immediately. Idempotent; safe even
	// though the bus may have deduped a publisher retry. A job id is minted
	// only for eligible methods, so the same filter yields the methods the
	// event named.
	if jobID != uuid.Nil && s.rematchRegistry != nil {
		s.rematchRegistry.RegisterPending(jobID, contact.ID, s.rematchRegistry.EligibleMethods(toRematchMethods(contact.Methods)))
	}
	return contact, jobID, nil
}

// CreateContactTx creates a contact under CreateContact's rules (CON-002)
// inside the caller's transaction; it never begins, commits or rolls back one.
// Everything it writes, its rematch event and job included, commits or rolls
// back with tx. It registers no in-memory rematch job: the rematch consumer
// rehydrates the entry when the job runs.
func (s *ContactService) CreateContactTx(ctx context.Context, tx pgx.Tx, req repository.CreateContactRequest, methods []ContactMethodInput) (*repository.Contact, uuid.UUID, error) {
	if s.knowledge == nil {
		return nil, uuid.Nil, errCreateKnowledgeNotWired
	}

	txQueries := db.New(tx)
	contactRepo := repository.NewContactRepository(txQueries)
	contactMethodRepo := repository.NewContactMethodRepository(txQueries)

	// ContactRepository.CreateContact inserts the person node and the contact
	// in one statement (node.id == contact.id), so the pair commits or rolls
	// back together in this tx with no separate node insert here.
	contact, err := contactRepo.CreateContact(ctx, req)
	if err != nil {
		return nil, uuid.Nil, err
	}

	// Authority flip: persist location/birthday/how_met as user assertions in
	// the same tx (the contact SQL no longer writes those columns) and refresh
	// the derived cache columns inline so the returned contact reflects them on
	// commit. A live user create stamps knowledge_from = now (no override).
	if err = s.knowledge.assertCreate(ctx, tx, contact.ID,
		knowledgeFieldValues{Location: req.Location, Birthday: req.Birthday, HowMet: req.HowMet},
		knowledgeFieldProvenance{
			SourceKind:     repository.SourceKindUser,
			ProducerKind:   repository.ProducerKindUser,
			SourceIDPrefix: "edit",
		}); err != nil {
		return nil, uuid.Nil, fmt.Errorf("assert contact knowledge: %w", err)
	}

	// The cache refresh above is a second write on the contact row, so the
	// struct returned by CreateContact (which never carried location/birthday/
	// how_met) is stale for those columns. Re-fetch inside the tx so the caller
	// receives the committed values.
	contact, err = contactRepo.GetContact(ctx, contact.ID)
	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("refetch contact after knowledge assert: %w", err)
	}

	createdMethods, err := createContactMethods(ctx, contactMethodRepo, contact.ID, methods)
	if err != nil {
		return nil, uuid.Nil, err
	}

	// Publish contact_methods.added inside the tx so event row + river
	// consumer job land atomically with the method rows (spec §4). A tx
	// rollback rolls back all three.
	//
	// Filter to eligible methods first: if no registered rematch handler
	// matches any new method, we skip publishing entirely and return
	// uuid.Nil. Methods with no registered rematch handler produce no job id.
	var (
		jobID           uuid.UUID
		eligibleMethods []Method
	)
	if len(createdMethods) > 0 && s.rematchRegistry != nil {
		eligibleMethods = s.rematchRegistry.EligibleMethods(toRematchMethods(createdMethods))
	}
	if len(eligibleMethods) > 0 && s.bus != nil {
		jobID = uuid.New()
		env, marshalErr := buildContactMethodsAddedEnvelope("manual", contact.ID, rematchMethodsToRefs(eligibleMethods), jobID)
		if marshalErr != nil {
			return nil, uuid.Nil, marshalErr
		}
		if err := s.bus.PublishTx(ctx, tx, env); err != nil {
			return nil, uuid.Nil, fmt.Errorf("publish contact_methods.added: %w", err)
		}
	}

	assignMethods(contact, createdMethods)
	return contact, jobID, nil
}

// UpdateContact updates a contact's scalar profile fields.
//
// It does NOT touch contact methods. The method-replacing branch this function
// used to carry made absence mean "delete", so a client saving from a stale
// read destroyed every method it had never seen. Methods are mutated through
// ContactMethodService.ApplyOperations, which takes operations and therefore
// cannot express a removal the caller did not name.
func (s *ContactService) UpdateContact(ctx context.Context, id uuid.UUID, req repository.UpdateContactRequest) (contact *repository.Contact, err error) {
	if s.cadence == nil {
		// Sole-writer invariant: contact_by recomputation on cadence
		// edits must route through CadenceUpdater. Refusing to operate
		// without it prevents a silent rollback to the direct-path
		// behavior.
		return nil, errors.New("update contact: cadence updater not wired (pass cadence to NewContactService)")
	}
	if s.knowledge == nil {
		// Authority-flip invariant: location/birthday/how_met flow from the
		// assertion store, not the contact SQL.
		return nil, errors.New("update contact: knowledge writer not wired (pass assertSvc+knowledgeCache to NewContactService)")
	}
	tx, err := s.database.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			if err == nil {
				err = rollbackErr
			}
		}
	}()

	txQueries := db.New(tx)
	contactRepo := repository.NewContactRepository(txQueries)
	contactMethodRepo := repository.NewContactMethodRepository(txQueries)
	nodeRepo := repository.NewNodeRepository(txQueries)

	// contact_by below is derived from the contact's current last_contacted,
	// read under its cadence row lock.
	if err = repository.LockContactCadenceTx(ctx, tx, id); err != nil {
		return nil, err
	}
	existingContact, err := contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, err
	}

	// Contact_by recomputation is a user-cadence-preference edit and
	// must route through CadenceUpdater. The profile-only UpdateContact
	// query below writes the new cadence string; contact_by is then
	// recomputed from (new cadence, existing last_contacted ||
	// created_at) and applied via ApplyContactByOverride in the same
	// tx. The unconditional branch inside ApplyContactByOverride
	// accepts backdate/clear semantics, which is required for "user
	// switched from weekly to annual" or "user removed cadence
	// entirely".
	newContactBy := cadenceEditContactBy(req.Cadence, existingContact)
	// The DTO's ContactBy field is ignored — contact_by is
	// always recomputed from the cadence string to preserve the
	// invariant "cadence drives contact_by". Zero it explicitly on the
	// DTO so a future profile-only query extension can't accidentally
	// forward a stale value.
	req.ContactBy = nil

	if _, err = contactRepo.UpdateContact(ctx, id, req); err != nil {
		return nil, err
	}

	// Keep the person node's display label synced with the contact's name.
	// UpdateContact always writes full_name in this same tx, so we sync the
	// node to req.FullName UNCONDITIONALLY — gating on a pre-read name compare
	// would let a stale-read non-rename update leave node and contact divergent
	// under concurrency. A redundant no-op UPDATE on a non-rename edit is cheap.
	if err = nodeRepo.UpdateNodeCanonicalLabelTx(ctx, tx, id, req.FullName); err != nil {
		return nil, fmt.Errorf("sync person node label: %w", err)
	}

	// Authority flip: reconcile location/birthday/how_met against the contact's
	// pre-update cache values — assert a new/changed value, close a cleared
	// slot — then refresh the cache columns inline. existingContact's cache
	// columns reflect the current-accepted assertions, so the next/existing diff
	// drives the supersession-vs-closure decision.
	if err = s.knowledge.applyUpdate(ctx, tx, id,
		knowledgeFieldValues{Location: req.Location, Birthday: req.Birthday, HowMet: req.HowMet},
		knowledgeFieldValues{Location: existingContact.Location, Birthday: existingContact.Birthday, HowMet: existingContact.HowMet},
		knowledgeFieldProvenance{
			SourceKind:     repository.SourceKindUser,
			ProducerKind:   repository.ProducerKindUser,
			SourceIDPrefix: "edit",
		}); err != nil {
		return nil, fmt.Errorf("apply contact knowledge: %w", err)
	}

	if err := s.cadence.ApplyContactByOverride(ctx, tx, id, newContactBy); err != nil {
		return nil, fmt.Errorf("apply cadence contact_by override: %w", err)
	}
	// ApplyContactByOverride is a second UPDATE on the contact row, so
	// the profile-only UpdateContact's RETURNING values (notably
	// updated_at AND contact_by) are stale by the time we'd use them.
	// The knowledge cache refresh above is likewise a separate write on
	// location/birthday/how_met. Re-fetch inside the tx so the struct the
	// caller receives matches the committed row bit-for-bit.
	contact, err = contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("refetch contact after cadence override: %w", err)
	}

	// Methods are read back only so the returned contact carries them. Nothing
	// here writes a method, so there is no diff to publish and no rematch job to
	// mint: a rematch is triggered by newly-present method values, which now
	// arrive exclusively through ContactMethodService.ApplyOperations.
	updatedMethods, err := contactMethodRepo.ListContactMethodsByContact(ctx, id)
	if err != nil {
		return nil, err
	}
	sortContactMethods(updatedMethods)

	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}

	assignMethods(contact, updatedMethods)
	return contact, nil
}

// ContactPatch names the contact fields a patch changes. A nil field is left
// as stored.
//
// ClearCadence unsets the cadence, as the GUI's edit does when Spencer removes
// it; only revert_call sets it, to restore a cadence that was unset, since
// update_contact clears nothing. A patch sets Cadence or ClearCadence, not
// both.
type ContactPatch struct {
	FullName     *string
	Cadence      *string
	ClearCadence bool
}

// The contact fields a ContactOverwrite names. Package mcp's change fields for
// a contact are these constants, so the call log names a field as the service
// writes it.
const (
	ContactFieldFullName           = "full_name"
	ContactFieldCadence            = "cadence"
	ContactFieldClock              = "clock"
	ContactFieldAwaitingReplyUntil = "awaiting_reply_until"
	ContactFieldFollowUpClosed     = "follow_up_closed"
)

// ContactClock is the part of a contact's clock a cadence change rewrites:
// the due date and the skip state (CAD-045), which every writer of the clock
// but a skip clears. A cadence change never writes the awaiting-reply
// window, so it is not part of it.
type ContactClock struct {
	ContactBy            *time.Time `json:"contact_by"`
	LastSkippedAt        *time.Time `json:"last_skipped_at"`
	LastSkippedContactBy *time.Time `json:"last_skipped_contact_by"`
	LastSkipReason       *string    `json:"last_skip_reason"`
}

// ContactClockOf is c's clock, each time in UTC.
func ContactClockOf(c *repository.Contact) ContactClock {
	return ContactClock{
		ContactBy: UTCPtr(c.ContactBy), LastSkippedAt: UTCPtr(c.LastSkippedAt),
		LastSkippedContactBy: UTCPtr(c.LastSkippedContactBy), LastSkipReason: c.LastSkipReason,
	}
}

// RestoreClockTx sets the contact's clock back to clock inside tx through
// the cadence writer: the due date through ApplyContactByOverride, or a skip
// through ApplyRestoredSkip, exactly as it stood, so the restored skip can
// be undone as the GUI's own can. Neither touches the awaiting-reply window.
// It returns the clock it replaced.
// revert_call restores the clock a cadence change it reverts replaced.
func (s *ContactService) RestoreClockTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, clock ContactClock) (ContactClock, error) {
	if err := repository.LockContactCadenceTx(ctx, tx, id); err != nil {
		return ContactClock{}, err
	}
	existing, err := repository.NewContactRepository(db.New(tx)).GetContact(ctx, id)
	if err != nil {
		return ContactClock{}, err
	}
	stored := ContactClockOf(existing)
	if clock.LastSkippedAt == nil {
		return stored, s.cadence.ApplyContactByOverride(ctx, tx, id, clock.ContactBy)
	}
	if clock.ContactBy == nil || clock.LastSkipReason == nil {
		return ContactClock{}, errors.New("restore clock: a skip records its skipped-to date and reason")
	}
	return stored, s.cadence.ApplyRestoredSkip(ctx, tx, id, *clock.ContactBy, *clock.LastSkippedAt, clock.LastSkippedContactBy, *clock.LastSkipReason)
}

// RestoreAwaitingReplyUntilTx restores awaiting_reply_until inside tx through
// the cadence writer and returns the value it replaced. revert_call uses it
// when reversing a skip_cycle that cleared an active awaiting-reply window.
func (s *ContactService) RestoreAwaitingReplyUntilTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, until *time.Time) (*time.Time, error) {
	if err := repository.LockContactCadenceTx(ctx, tx, id); err != nil {
		return nil, err
	}
	existing, err := repository.NewContactRepository(db.New(tx)).GetContact(ctx, id)
	if err != nil {
		return nil, err
	}
	stored := UTCPtr(existing.AwaitingReplyUntil)
	return stored, s.cadence.ApplyAwaitingReplyUntilOverride(ctx, tx, id, until)
}

// ContactOverwrite is one contact field a patch or skip changed. Field is
// ContactFieldFullName, ContactFieldCadence, ContactFieldClock,
// ContactFieldAwaitingReplyUntil or ContactFieldFollowUpClosed. Previous is
// the stored value read under the contact row lock the update takes, and
// Current the value written: a string, nil for a cadence or window that is
// unset, a ContactClock, a *time.Time for awaiting_reply_until, or the closed
// follow-up task's uuid.UUID. A cadence change's clock overwrite comes before
// its cadence overwrite, so a reversal that undoes them newest first sets the
// cadence back before the clock.
type ContactOverwrite struct {
	Field    string
	Previous any
	Current  any
}

// PatchContactTx changes only the fields present in patch, inside the caller's
// transaction; it never begins, commits or rolls back one. A present FullName
// renames the contact and its person node as UpdateContact does; a present
// Cadence recomputes contact_by as UpdateContact does for that cadence. It
// returns one ContactOverwrite per field whose stored value changed.
func (s *ContactService) PatchContactTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, patch ContactPatch) (*repository.Contact, []ContactOverwrite, error) {
	if s.cadence == nil {
		return nil, nil, errors.New("patch contact: cadence updater not wired (pass cadence to NewContactService)")
	}
	txQueries := db.New(tx)
	contactRepo := repository.NewContactRepository(txQueries)

	// The previous values are read under the row lock the update below takes,
	// so a change committed by another transaction is the value overwritten.
	if err := repository.LockContactCadenceTx(ctx, tx, id); err != nil {
		return nil, nil, err
	}
	existing, err := contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, nil, err
	}

	req := repository.UpdateContactRequest{
		FullName:     existing.FullName,
		Cadence:      existing.Cadence,
		ProfilePhoto: existing.ProfilePhoto,
	}
	var overwrites []ContactOverwrite
	if patch.FullName != nil {
		req.FullName = *patch.FullName
		if existing.FullName != *patch.FullName {
			overwrites = append(overwrites, ContactOverwrite{Field: ContactFieldFullName, Previous: existing.FullName, Current: *patch.FullName})
		}
	}
	setsCadence := patch.Cadence != nil || patch.ClearCadence
	if patch.Cadence != nil && patch.ClearCadence {
		return nil, nil, errors.New("patch contact: a patch sets cadence or clears it, not both")
	}
	if setsCadence {
		req.Cadence = patch.Cadence
		if previous, current := optionalValue(existing.Cadence), optionalValue(patch.Cadence); previous != current {
			overwrites = append(overwrites, ContactOverwrite{Field: ContactFieldCadence, Previous: previous, Current: current})
		}
	}

	if _, err = contactRepo.UpdateContact(ctx, id, req); err != nil {
		return nil, nil, err
	}
	if patch.FullName != nil {
		if err = repository.NewNodeRepository(txQueries).UpdateNodeCanonicalLabelTx(ctx, tx, id, req.FullName); err != nil {
			return nil, nil, fmt.Errorf("sync person node label: %w", err)
		}
	}
	if setsCadence {
		if err = s.cadence.ApplyContactByOverride(ctx, tx, id, cadenceEditContactBy(patch.Cadence, existing)); err != nil {
			return nil, nil, fmt.Errorf("apply cadence contact_by override: %w", err)
		}
	}

	contact, err := contactRepo.GetContact(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("refetch contact after patch: %w", err)
	}
	// The clock is recorded whenever the cadence writer ran and changed it, or
	// the cadence changed, since setting the cadence back rewrites the clock
	// even when the two cadences gave the same date.
	cadenceChanged := len(overwrites) > 0 && overwrites[len(overwrites)-1].Field == ContactFieldCadence
	if previous, current := ContactClockOf(existing), ContactClockOf(contact); setsCadence && (cadenceChanged || !reflect.DeepEqual(previous, current)) {
		clock := ContactOverwrite{Field: ContactFieldClock, Previous: previous, Current: current}
		at := len(overwrites)
		if at > 0 && overwrites[at-1].Field == ContactFieldCadence {
			at--
		}
		overwrites = append(overwrites[:at], append([]ContactOverwrite{clock}, overwrites[at:]...)...)
	}
	methods, err := repository.NewContactMethodRepository(txQueries).ListContactMethodsByContact(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	sortContactMethods(methods)
	assignMethods(contact, methods)
	return contact, overwrites, nil
}

// optionalValue is a nullable string as a ContactOverwrite records it: the
// string, or nil.
func optionalValue(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

// SetLocation sets a contact's Location alone, through the same knowledge
// write path UpdateContact uses: it asserts the lives_in edge with user
// provenance and refreshes the location cache column in one transaction.
// Birthday and how_met are left as they are.
func (s *ContactService) SetLocation(ctx context.Context, id uuid.UUID, location string) error {
	if s.knowledge == nil {
		return errors.New("set location: knowledge writer not wired (pass assertSvc+knowledgeCache to NewContactService)")
	}
	return pgx.BeginTxFunc(ctx, s.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		// The contact lock comes before the assertion's slot lock, in the order
		// a profile edit takes them, so the two cannot deadlock.
		if err := repository.LockContactCadenceTx(ctx, tx, id); err != nil {
			return err
		}
		existing, err := repository.NewContactRepository(db.New(tx)).GetContact(ctx, id)
		if err != nil {
			return err
		}
		return s.knowledge.applyUpdate(ctx, tx, id,
			knowledgeFieldValues{Location: &location},
			knowledgeFieldValues{Location: existing.Location},
			knowledgeFieldProvenance{
				SourceKind:     repository.SourceKindUser,
				ProducerKind:   repository.ProducerKindUser,
				SourceIDPrefix: "edit",
			})
	})
}

// DeleteContact soft-deletes a contact and propagates the tombstone to its
// person node (node.id == contact.id), so graph reads — which filter
// node.deleted_at IS NULL — drop the contact's assertions from live results
// while retaining them in the table. The two soft-deletes commit atomically.
func (s *ContactService) DeleteContact(ctx context.Context, id uuid.UUID) (err error) {
	if _, err := s.contactRepo.GetContact(ctx, id); err != nil {
		return err
	}

	tx, err := s.database.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if rb := tx.Rollback(ctx); rb != nil && !errors.Is(rb, pgx.ErrTxClosed) && err == nil {
			err = rb
		}
	}()

	if err = s.DeleteContactTx(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DeleteContactTx is DeleteContact's write inside the caller's transaction:
// it soft-deletes the contact and its person node, and never begins, commits
// or rolls back a transaction.
func (s *ContactService) DeleteContactTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	if err := s.contactRepo.SoftDeleteContactTx(ctx, tx, id); err != nil {
		return fmt.Errorf("soft delete contact: %w", err)
	}
	// node.id == contact.id; soft-delete the person node so its assertions drop
	// from live graph reads. SoftDeleteNodeTx re-derives its querier from tx, so
	// the base-queries repo is fine here. Idempotent if the node is already
	// tombstoned (a merged-away source, say).
	nodeRepo := repository.NewNodeRepository(s.database.Queries)
	if err := nodeRepo.SoftDeleteNodeTx(ctx, tx, id); err != nil {
		return fmt.Errorf("soft delete person node: %w", err)
	}
	return nil
}

// RecordInteraction creates an interaction record and updates contact fields based on direction.
// Handles source-aware deduplication:
//   - For sources with source_ref (gcal, todoist): dedup by source_ref
//   - For manual sources (no source_ref): dedup by 30-minute time window
//
// Direction-conditional updates:
//   - outbound: updates only last_outreach_at (does NOT reset last_contacted/contact_by)
//   - inbound: updates last_contacted, last_interaction_at, last_response_at, contact_by
//   - mutual: updates all fields + contact_by
//
// Follow-up management (best-effort, non-blocking):
//   - outbound: creates or refreshes a follow-up Todoist task
//   - inbound/mutual: completes any pending follow-up task
//
// Non-tx wrapper. Opens a short-lived tx via BeginTxFunc and delegates to
// RecordInteractionTx. Used by the Todoist completion path and internal
// service callers that don't own a tx. The event-bus consumer and
// manual-UI handler use
// RecordInteractionTx directly so they can share the outer tx (spec
// §3.4.1 atomicity contract).
func (s *ContactService) RecordInteraction(ctx context.Context, req repository.RecordInteractionRequest) (*repository.Interaction, error) {
	var res *RecordInteractionResult
	err := pgx.BeginTxFunc(ctx, s.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var txErr error
		// Non-event-bus wrapper: no paired interaction.recorded event
		// will be published, so publishesEvent=false. The direct
		// CadenceUpdater.ApplyInteraction path is used instead of the
		// bus-path inline HandleEvent.
		res, txErr = s.RecordInteractionTx(ctx, tx, false, req)
		return txErr
	})
	if err != nil {
		return nil, err
	}
	// Follow-up (and its op enqueue) already ran inside the tx above; no
	// post-commit work remains.
	return res.Interaction, nil
}

// RecordInteractionResult is an alias for repository.RecordInteractionResult.
// The canonical definition lives in repository so the consumer's
// interactionWriter interface can reference it without importing the
// service package. See RecordInteractionTx for the construction contract.
type RecordInteractionResult = repository.RecordInteractionResult

// RecordInteractionTx is the tx-threaded variant of RecordInteraction. The
// caller owns the tx (river worker's BeginTxFunc, manual handler's
// BeginTxFunc). Dedup, contact existence check, interaction insert, and
// cadence UPDATEs all run inside the caller's tx (spec §3.4.1).
//
// The `publishesEvent` flag tells the service whether the caller intends to
// publish an interaction.recorded event after commit and therefore
// needs CadenceAtEmit populated on the result (for the payload). Event-bus consumer callers pass true; the non-tx
// RecordInteraction wrapper passes false and takes the direct-invoke
// cadence path instead.
//
// Returns a *RecordInteractionResult with named fields (prior shape had 7
// positional returns). See the field doc comments for per-field
// nilability contracts. On error the result is nil and the caller
// should roll back the tx.
func (s *ContactService) RecordInteractionTx(
	ctx context.Context, tx pgx.Tx, publishesEvent bool, req repository.RecordInteractionRequest,
) (*RecordInteractionResult, error) {
	// 1. Default direction to "mutual" if empty (backward compat).
	if req.Direction == "" {
		req.Direction = repository.InteractionDirectionMutual
	}

	// 2. Source-aware deduplication (tx-aware variants).
	if req.SourceRef != nil {
		existing, err := s.interactionRepo.FindBySourceRefTx(ctx, tx, req.ContactID, req.Source, *req.SourceRef)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("check existing interaction by source_ref: %w", err)
		}
		if existing != nil {
			logger.Debug().
				Str("contactId", req.ContactID.String()).
				Str("source", req.Source).
				Str("sourceRef", *req.SourceRef).
				Msg("skipping duplicate interaction (same source_ref)")
			if err := s.observeReplayTx(ctx, tx, req, existing); err != nil {
				return nil, err
			}
			return &RecordInteractionResult{Interaction: existing, IsReplay: true}, nil
		}
	} else {
		// A hit counts the log on the row it folds into, so a revert of the
		// row's own write sees it (MCP-042.changed-since-refused).
		existing, err := s.interactionRepo.FoldInWindowTx(ctx, tx, req.ContactID, req.Source, req.Direction, req.OccurredAt, 30*time.Minute)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("fold interaction in window: %w", err)
		}
		if existing != nil {
			logger.Debug().
				Str("contactId", req.ContactID.String()).
				Str("existingSource", existing.Source).
				Str("newSource", req.Source).
				Msg("skipping duplicate interaction within 30-min window")
			if err := s.observeReplayTx(ctx, tx, req, existing); err != nil {
				return nil, err
			}
			return &RecordInteractionResult{Interaction: existing, IsReplay: true}, nil
		}
	}

	// 3. Verify contact exists (avoids FK violation returning unhelpful error).
	if _, err := s.contactRepo.GetContactTx(ctx, tx, req.ContactID); err != nil {
		return nil, err // propagates db.ErrNotFound
	}

	// 4. Observation step, in the caller's tx. The step runs before the write
	// and before any cadence or follow-up effect below, and takes the
	// correction lock on the observation's interaction node.
	nodeID, err := s.interactionRepo.ObserveInteractionTx(ctx, tx, repository.InteractionObservation{
		ContactID:  req.ContactID,
		Source:     req.Source,
		SourceRef:  req.SourceRef,
		Direction:  req.Direction,
		OccurredAt: req.OccurredAt,
	})
	if err != nil {
		return nil, fmt.Errorf("observe interaction: %w", err)
	}

	// 5. Take the contact's cadence row lock, after the correction lock as a
	// correction takes them, and capture cadence-at-emit, which the
	// interaction.recorded payload carries for FollowUpManager. The lock
	// holds until this tx commits, so no correction recompute lands between
	// this recording and the cadence write CadenceUpdater decides from the
	// row.
	if err := repository.LockContactCadenceTx(ctx, tx, req.ContactID); err != nil {
		return nil, err
	}
	contact, err := s.contactRepo.GetContactTx(ctx, tx, req.ContactID)
	if err != nil {
		return nil, err
	}
	var cadenceAtEmit *string
	if contact.Cadence != nil && *contact.Cadence != "" {
		c := *contact.Cadence
		cadenceAtEmit = &c
	}

	// 6. Create the interaction record in the caller's tx.
	interaction, err := s.interactionRepo.CreateInteractionTx(ctx, tx, repository.CreateInteractionRequest{
		ContactID:         req.ContactID,
		Source:            req.Source,
		SourceRef:         req.SourceRef,
		OccurredAt:        req.OccurredAt,
		Description:       req.Description,
		Direction:         req.Direction,
		VenueID:           req.VenueID,
		InteractionNodeID: nodeID,
	})
	if err != nil {
		return nil, fmt.Errorf("create interaction: %w", err)
	}

	// 7. Verdict read (arc seam S3): whether a correction excludes the
	// observation and, when it is effective, the contact's effective
	// participation it belongs to. Every cadence or follow-up effect of this
	// write follows it.
	verdict, err := s.interactionRepo.ObservationVerdictTx(ctx, tx, interaction.ID)
	if err != nil {
		return nil, fmt.Errorf("observation verdict: %w", err)
	}

	// 8. Direct-path cadence + follow-up. When publishesEvent=false the
	// caller is NOT going through the event bus (non-bus wrappers: Todoist
	// action / cadence task completion, Anarlog sessions, service-layer
	// tests). No interaction.recorded will be emitted, so the effect is
	// applied here, inline in the caller's tx, through the sole writers
	// (CadenceUpdater.ApplyInteraction, FollowUpManager.ApplyInteraction), so
	// any op enqueue commits atomically with the interaction (I4).
	// publishesEvent=true callers publish interaction.recorded from
	// res.Verdict instead: nothing when excluded, else the entry's direction
	// and time, which the recorder's inline HandleEvent paths apply.
	if !publishesEvent {
		if err := s.applyEffectTx(ctx, tx, interaction, verdict); err != nil {
			return nil, err
		}
	}

	res := &RecordInteractionResult{
		Interaction: interaction,
		IsReplay:    false,
		Verdict:     verdict,
	}
	if publishesEvent {
		// The caller will publish interaction.recorded after this returns;
		// populate cadence-at-emit so the bus event carries it.
		res.CadenceAtEmit = cadenceAtEmit
	}
	return res, nil
}

// PromoteInteractionToMutual updates an outbound interaction to mutual (reply bridging)
// and applies the resulting contact field updates and follow-up completion.
//
// Non-tx wrapper. See PromoteInteractionToMutualTx for the tx-threaded variant.
func (s *ContactService) PromoteInteractionToMutual(ctx context.Context, interactionID, contactID uuid.UUID, replyAt time.Time) error {
	return pgx.BeginTxFunc(ctx, s.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return s.PromoteInteractionToMutualTx(ctx, tx, interactionID, contactID, replyAt)
	})
}

// PromoteInteractionToMutualTx is the tx-threaded variant. Caller owns the tx.
// Cadence + follow-up effects (including the follow-up's op enqueue) run
// inline in that tx; there is no post-commit work.
func (s *ContactService) PromoteInteractionToMutualTx(
	ctx context.Context, tx pgx.Tx, interactionID, contactID uuid.UUID, replyAt time.Time,
) error {
	if s.cadence == nil {
		return errors.New("promote interaction: cadence updater not wired (pass cadence to NewContactService)")
	}
	if err := s.observeExistingTx(ctx, tx, interactionID, contactID, repository.InteractionDirectionMutual, replyAt); err != nil {
		return fmt.Errorf("update interaction direction: %w", err)
	}
	updated, err := s.updateInteractionDirectionTx(ctx, tx, interactionID, repository.InteractionDirectionMutual, replyAt)
	if err != nil {
		return fmt.Errorf("update interaction direction: %w", err)
	}
	// Promote does NOT emit interaction.recorded and therefore does not
	// claim an event; the effect goes through the direct-invoke sole writers.
	return s.applyWrittenEffectTx(ctx, tx, updated)
}

// ExtendInteraction extends an existing interaction's timestamp/description (incremental
// coalescing) and re-applies contact field effects for the updated timestamp.
//
// Non-tx wrapper. See ExtendInteractionTx for the tx-threaded variant.
func (s *ContactService) ExtendInteraction(ctx context.Context, interactionID, contactID uuid.UUID, direction string, occurredAt time.Time, description *string) error {
	return pgx.BeginTxFunc(ctx, s.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return s.ExtendInteractionTx(ctx, tx, interactionID, contactID, direction, occurredAt, description)
	})
}

// ExtendInteractionTx is the tx-threaded variant. Caller owns the tx. Note
// that direction is a caller-supplied argument because UpdateInteractionTimestamp
// does not change direction on the row — the caller knows which direction
// applies to the session being extended.
func (s *ContactService) ExtendInteractionTx(
	ctx context.Context, tx pgx.Tx, interactionID, contactID uuid.UUID, direction string, occurredAt time.Time, description *string,
) error {
	if s.cadence == nil {
		return errors.New("extend interaction: cadence updater not wired (pass cadence to NewContactService)")
	}
	if err := s.observeExistingTx(ctx, tx, interactionID, contactID, direction, occurredAt); err != nil {
		return fmt.Errorf("update interaction timestamp: %w", err)
	}
	updated, err := s.updateInteractionTimestampTx(ctx, tx, interactionID, occurredAt, description)
	if err != nil {
		return fmt.Errorf("update interaction timestamp: %w", err)
	}
	// Extend does NOT emit interaction.recorded; the effect goes through the
	// direct-invoke sole writers. Every caller extends a row of the same
	// direction, so the row's direction is the caller's.
	return s.applyWrittenEffectTx(ctx, tx, updated)
}

// observeReplayTx runs the observation step for a dedup hit, so a live row
// that has no interaction node gets one, and reflects the result on the row.
func (s *ContactService) observeReplayTx(ctx context.Context, tx pgx.Tx, req repository.RecordInteractionRequest, existing *repository.Interaction) error {
	nodeID, err := s.interactionRepo.ObserveInteractionTx(ctx, tx, repository.InteractionObservation{
		ContactID:  req.ContactID,
		Source:     req.Source,
		SourceRef:  req.SourceRef,
		Direction:  req.Direction,
		OccurredAt: req.OccurredAt,
		Existing:   existing,
	})
	if err != nil {
		return fmt.Errorf("observe interaction: %w", err)
	}
	existing.InteractionNodeID = nodeID
	return nil
}

// observeExistingTx runs the observation step for an extend or promote of the
// row interactionID, reading the row in the same tx.
func (s *ContactService) observeExistingTx(
	ctx context.Context, tx pgx.Tx, interactionID, contactID uuid.UUID, direction string, occurredAt time.Time,
) error {
	existing, err := s.interactionRepo.GetInteractionTx(ctx, tx, interactionID)
	if err != nil {
		return err
	}
	_, err = s.interactionRepo.ObserveInteractionTx(ctx, tx, repository.InteractionObservation{
		ContactID:  contactID,
		Source:     existing.Source,
		SourceRef:  existing.SourceRef,
		Direction:  direction,
		OccurredAt: occurredAt,
		Existing:   existing,
	})
	return err
}

// RelinkInteractionVenueTx moves an existing interaction to a (re-resolved)
// venue, for example when its Anarlog session was re-linked to a calendar
// event. The observation step runs first; the row keeps the interaction node
// it has. Moving a venue changes neither the observation's direction nor its
// time, so a re-link has no cadence or follow-up effect of its own; a re-link
// that also re-times or re-creates a participation does so through
// ExtendInteractionTx or RecordInteractionTx, which apply the verdict. Caller
// owns the tx. A nil venueID clears the venue.
func (s *ContactService) RelinkInteractionVenueTx(ctx context.Context, tx pgx.Tx, existing repository.Interaction, venueID *uuid.UUID) error {
	if _, err := s.interactionRepo.ObserveInteractionTx(ctx, tx, repository.InteractionObservation{
		ContactID:  existing.ContactID,
		Source:     existing.Source,
		SourceRef:  existing.SourceRef,
		Direction:  existing.Direction,
		OccurredAt: existing.OccurredAt,
		Existing:   &existing,
	}); err != nil {
		return fmt.Errorf("observe interaction: %w", err)
	}
	return s.interactionRepo.UpdateInteractionVenueTx(ctx, tx, existing.ID, venueID)
}

// updateInteractionDirectionTx / updateInteractionTimestampTx are thin
// tx-threaded wrappers around the InteractionRepository methods used by
// the promote/extend tx paths above. They live here because the repo
// already has tx-aware variants for the primary create/find operations;
// adding their peers is a mechanical mirror and avoids introducing a
// separate helper file.
func (s *ContactService) updateInteractionDirectionTx(
	ctx context.Context, tx pgx.Tx, id uuid.UUID, direction string, occurredAt time.Time,
) (*repository.Interaction, error) {
	return s.interactionRepo.UpdateInteractionDirectionTx(ctx, tx, id, direction, occurredAt)
}

func (s *ContactService) updateInteractionTimestampTx(
	ctx context.Context, tx pgx.Tx, id uuid.UUID, occurredAt time.Time, description *string,
) (*repository.Interaction, error) {
	return s.interactionRepo.UpdateInteractionTimestampTx(ctx, tx, id, occurredAt, description)
}

// applyWrittenEffectTx reads the verdict of the observation a promote or
// extend just wrote, in the same tx, and applies its effect (applyEffectTx).
func (s *ContactService) applyWrittenEffectTx(ctx context.Context, tx pgx.Tx, written *repository.Interaction) error {
	verdict, err := s.interactionRepo.ObservationVerdictTx(ctx, tx, written.ID)
	if err != nil {
		return fmt.Errorf("observation verdict: %w", err)
	}
	return s.applyEffectTx(ctx, tx, written, verdict)
}

// applyEffectTx applies the cadence and follow-up effect of a written
// observation by its verdict (ING-040): none when a correction excludes it —
// the raw observation stays recorded — and otherwise the effect of the
// contact's effective participation the observation belongs to, at that
// entry's direction and time, under the observation's own source. For an
// uncorrected observation the entry is the observation itself.
//
// Both writes run inside the caller's tx through the sole writers
// (CadenceUpdater.ApplyInteraction, FollowUpManager.ApplyInteraction), so
// any Todoist op enqueue commits atomically with the observation (I4). The
// follow-up write no-ops when the follow-up consumer isn't wired (tests).
func (s *ContactService) applyEffectTx(ctx context.Context, tx pgx.Tx, written *repository.Interaction, verdict *repository.ObservationVerdict) error {
	if verdict.Excluded {
		return nil
	}
	if s.cadence == nil {
		return errors.New("apply interaction effect: cadence updater not wired (pass cadence to NewContactService)")
	}
	effect := repository.ApplyInteractionRequest{
		ContactID:  written.ContactID,
		Direction:  verdict.Entry.Direction,
		Source:     written.Source,
		OccurredAt: verdict.Entry.OccurredAt,
	}
	if err := s.cadence.ApplyInteraction(ctx, tx, effect); err != nil {
		return fmt.Errorf("apply interaction cadence: %w", err)
	}
	if s.followUp == nil {
		return nil
	}
	if err := s.followUp.ApplyInteraction(ctx, tx, effect); err != nil {
		return fmt.Errorf("apply follow-up: %w", err)
	}
	return nil
}

// ListOverdueContacts retrieves contacts whose contact_by date is in the past.
// In production, uses the persistent contact_by field with database-level filtering.
// In testing mode with accelerated cadences, falls back to in-memory calculation
// since the DATE column loses precision needed for sub-day cadences.
func (s *ContactService) ListOverdueContacts(ctx context.Context) ([]OverdueContact, error) {
	now := accelerated.GetCurrentTime()

	// In testing mode, use in-memory calculation because the DATE column
	// loses precision needed for accelerated (sub-day) cadences
	if cadence.IsTestingMode() {
		return s.listOverdueContactsInMemory(ctx, now)
	}

	// In production, use the persistent contact_by field with database filtering
	today := cadence.Today(now)
	contacts, err := s.contactRepo.ListOverdueContacts(ctx, today, 1000)
	if err != nil {
		return nil, err
	}

	overdueContacts := make([]OverdueContact, 0, len(contacts))

	for _, contact := range contacts {
		// Attach methods to each contact
		if err := s.attachMethods(ctx, &contact); err != nil {
			return nil, err
		}

		// contact_by is guaranteed non-nil since the query filters for it
		daysOverdue := cadence.GetContactByOverdueDays(*contact.ContactBy, now)
		suggestedAction := suggestedActionForOverdueDays(daysOverdue)

		overdueContacts = append(overdueContacts, OverdueContact{
			Contact:         contact,
			DaysOverdue:     daysOverdue,
			NextDueDate:     *contact.ContactBy, // contact_by is the next due date
			SuggestedAction: suggestedAction,
		})
	}

	// Sort by most overdue first (highest days_overdue)
	sort.Slice(overdueContacts, func(i, j int) bool {
		return overdueContacts[i].DaysOverdue > overdueContacts[j].DaysOverdue
	})

	return overdueContacts, nil
}

// listOverdueContactsInMemory computes overdue status using last_contacted + cadence_duration.
// This is the fallback for testing mode where DATE precision is insufficient.
func (s *ContactService) listOverdueContactsInMemory(ctx context.Context, now time.Time) ([]OverdueContact, error) {
	// Fetch all contacts with a cadence set
	allContacts, err := s.contactRepo.ListContactsWithContactBy(ctx, 1000)
	if err != nil {
		return nil, err
	}

	overdueContacts := make([]OverdueContact, 0)

	for _, contact := range allContacts {
		// Skip contacts without cadence
		if contact.Cadence == nil || *contact.Cadence == "" {
			continue
		}

		cadenceType, err := cadence.ParseCadence(*contact.Cadence)
		if err != nil {
			continue
		}

		// Calculate overdue using in-memory timestamp comparison
		if !cadence.IsOverdueWithConfig(cadenceType, contact.LastContacted, contact.CreatedAt, now) {
			continue
		}

		// Attach methods
		if err := s.attachMethods(ctx, &contact); err != nil {
			return nil, err
		}

		// Calculate days overdue
		daysOverdue := cadence.GetOverdueDaysWithConfig(cadenceType, contact.LastContacted, contact.CreatedAt, now)
		suggestedAction := suggestedActionForOverdueDays(daysOverdue)
		nextDueDate := cadence.CalculateNextDueDateWithConfig(cadenceType, contact.LastContacted, contact.CreatedAt)

		overdueContacts = append(overdueContacts, OverdueContact{
			Contact:         contact,
			DaysOverdue:     daysOverdue,
			NextDueDate:     nextDueDate,
			SuggestedAction: suggestedAction,
		})
	}

	// Sort by most overdue first (highest days_overdue)
	sort.Slice(overdueContacts, func(i, j int) bool {
		return overdueContacts[i].DaysOverdue > overdueContacts[j].DaysOverdue
	})

	return overdueContacts, nil
}

func (s *ContactService) attachMethods(ctx context.Context, contact *repository.Contact) error {
	methods, err := s.contactMethodRepo.ListContactMethodsByContact(ctx, contact.ID)
	if err != nil {
		return err
	}

	sortContactMethods(methods)
	assignMethods(contact, methods)
	return nil
}

func (s *ContactService) attachMethodsToContacts(ctx context.Context, contacts []repository.Contact) error {
	for i := range contacts {
		if err := s.attachMethods(ctx, &contacts[i]); err != nil {
			return err
		}
	}
	return nil
}

func createContactMethods(ctx context.Context, repo *repository.ContactMethodRepository, contactID uuid.UUID, methods []ContactMethodInput) ([]repository.ContactMethod, error) {
	created := make([]repository.ContactMethod, 0, len(methods))

	for _, method := range methods {
		createdMethod, err := repo.CreateContactMethod(ctx, repository.CreateContactMethodRequest{
			ContactID: contactID,
			Type:      method.Type,
			Value:     method.Value,
			IsPrimary: method.IsPrimary,
		})
		if errors.Is(repository.ClassifyContactMethodWriteError(err), repository.ErrMethodValueConflict) {
			return nil, ErrDuplicateMethodValue
		}
		if err != nil {
			return nil, err
		}
		created = append(created, *createdMethod)
	}

	sortContactMethods(created)
	return created, nil
}

func assignMethods(contact *repository.Contact, methods []repository.ContactMethod) {
	contact.Methods = methods
	contact.PrimaryMethod = findPrimaryMethod(methods)
}

func findPrimaryMethod(methods []repository.ContactMethod) *repository.ContactMethod {
	for i := range methods {
		if methods[i].IsPrimary {
			return &methods[i]
		}
	}
	return nil
}

func sortContactMethods(methods []repository.ContactMethod) {
	sort.SliceStable(methods, func(i, j int) bool {
		if methods[i].IsPrimary != methods[j].IsPrimary {
			return methods[i].IsPrimary
		}

		priorityI := contactMethodPriority(methods[i].Type)
		priorityJ := contactMethodPriority(methods[j].Type)
		if priorityI != priorityJ {
			return priorityI < priorityJ
		}

		if methods[i].CreatedAt.IsZero() || methods[j].CreatedAt.IsZero() {
			return methods[i].CreatedAt.Before(methods[j].CreatedAt)
		}

		return methods[i].CreatedAt.Before(methods[j].CreatedAt)
	})
}

func contactMethodPriority(methodType string) int {
	switch methodType {
	case string(repository.ContactMethodEmail):
		return 1
	case string(repository.ContactMethodPhone):
		return 2
	case string(repository.ContactMethodWhatsApp):
		return 3
	case string(repository.ContactMethodTelegram):
		return 4
	case string(repository.ContactMethodSignal):
		return 5
	case string(repository.ContactMethodDiscord):
		return 6
	case string(repository.ContactMethodTwitter):
		return 7
	case string(repository.ContactMethodGChat):
		return 8
	default:
		return 99
	}
}

func suggestedActionForOverdueDays(daysOverdue int) string {
	switch {
	case daysOverdue <= 2:
		return "Send a quick check-in message"
	case daysOverdue <= 7:
		return "Schedule a call or coffee"
	case daysOverdue <= 30:
		return "Send a meaningful update about your life"
	default:
		return "Reconnect with something specific and personal"
	}
}

// MergePreview contains information about what will be merged
type MergePreview struct {
	SourceContact          *repository.Contact `json:"source_contact"`
	TargetContact          *repository.Contact `json:"target_contact"`
	MethodsToTransfer      int64               `json:"methods_to_transfer"`
	DuplicateMethods       int64               `json:"duplicate_methods"`
	NotesToTransfer        int64               `json:"notes_to_transfer"`
	InteractionsToTransfer int64               `json:"interactions_to_transfer"`
	CalendarEventsToUpdate int64               `json:"calendar_events_to_update"`
}

// MergeContactsRequest contains the options for merging contacts
type MergeContactsRequest struct {
	// SourceContactID is the contact that will be archived after merge
	SourceContactID uuid.UUID `json:"source_contact_id"`
	// TargetContactID is the contact that will receive the merged data
	TargetContactID uuid.UUID `json:"target_contact_id"`
	// FieldSelections specifies which contact's value to use for conflicting fields
	FieldSelections MergeFieldSelections `json:"field_selections"`
	// NewName is the name to use for the merged contact (optional, defaults to target's name)
	NewName *string `json:"new_name,omitempty"`
}

// MergeFieldSelections specifies which contact's value to use for each field
type MergeFieldSelections struct {
	// Cadence: "source" or "target" (default: target)
	Cadence string `json:"cadence,omitempty"`
	// Location: "source" or "target" (default: target)
	Location string `json:"location,omitempty"`
	// Birthday: "source" or "target" (default: target)
	Birthday string `json:"birthday,omitempty"`
}

// GetMergePreview returns a preview of what will happen when merging two contacts
func (s *ContactService) GetMergePreview(ctx context.Context, sourceID, targetID uuid.UUID) (*MergePreview, error) {
	// Verify both contacts exist
	sourceContact, err := s.GetContact(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("source contact: %w", err)
	}

	targetContact, err := s.GetContact(ctx, targetID)
	if err != nil {
		return nil, fmt.Errorf("target contact: %w", err)
	}

	// Cannot merge contact with itself
	if sourceID == targetID {
		return nil, errors.New("cannot merge contact with itself")
	}

	// Get counts for preview
	sourceMethods, err := s.database.Queries.CountMergeContactMethods(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("count source methods: %w", err)
	}

	// Find duplicate methods
	duplicates, err := s.database.Queries.FindDuplicateContactMethods(ctx, db.FindDuplicateContactMethodsParams{
		SourceContactID: sourceID,
		TargetContactID: targetID,
	})
	if err != nil {
		return nil, fmt.Errorf("find duplicate methods: %w", err)
	}

	sourceNotes, err := s.database.Queries.CountMergeNotes(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("count source notes: %w", err)
	}

	sourceInteractions, err := s.database.Queries.CountMergeInteractions(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("count source interactions: %w", err)
	}

	sourceCalendarEvents, err := s.database.Queries.CountMergeCalendarEvents(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("count source calendar events: %w", err)
	}

	return &MergePreview{
		SourceContact:          sourceContact,
		TargetContact:          targetContact,
		MethodsToTransfer:      sourceMethods - int64(len(duplicates)),
		DuplicateMethods:       int64(len(duplicates)),
		NotesToTransfer:        sourceNotes,
		InteractionsToTransfer: sourceInteractions,
		CalendarEventsToUpdate: sourceCalendarEvents,
	}, nil
}

// MergeContacts merges the source contact into the target contact.
// All related entities are transferred to the target, and the source is soft-deleted.
func (s *ContactService) MergeContacts(ctx context.Context, req MergeContactsRequest) (mergedContact *repository.Contact, err error) {
	// Verify both contacts exist before starting transaction
	sourceContact, err := s.contactRepo.GetContact(ctx, req.SourceContactID)
	if err != nil {
		return nil, fmt.Errorf("source contact: %w", err)
	}

	targetContact, err := s.contactRepo.GetContact(ctx, req.TargetContactID)
	if err != nil {
		return nil, fmt.Errorf("target contact: %w", err)
	}

	// Cannot merge contact with itself
	if req.SourceContactID == req.TargetContactID {
		return nil, errors.New("cannot merge contact with itself")
	}

	// Start transaction
	tx, err := s.database.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			if err == nil {
				err = rollbackErr
			}
		}
	}()

	txQueries := db.New(tx)
	sourceUUID := req.SourceContactID
	targetUUID := req.TargetContactID

	if s.knowledge == nil {
		return nil, errors.New("merge contacts: knowledge writer not wired (pass assertSvc+knowledgeCache to NewContactService)")
	}
	// The graph merge's correction locks (7-graph) before any row write: a
	// correction takes its correction locks before it locks a contact's row,
	// so taking them only at the graph merge, after the target's row is
	// written, could deadlock against a correction naming the target or an
	// interaction node the source's assertions name. The slot locks stay at
	// the graph merge, after the row writes, where a profile writer takes
	// them too.
	if err := s.knowledge.assertSvc.LockNodeMergeTx(ctx, tx, req.SourceContactID, req.TargetContactID); err != nil {
		return nil, fmt.Errorf("lock source and target nodes for merge: %w", err)
	}

	// Both contacts' effective observations, and the outbound each contact's
	// own participation awaits a reply to, read before anything moves; 7a
	// compares them with the survivor's after the merge.
	effectiveBefore, err := s.effectiveObservationsTx(ctx, tx, req.SourceContactID, req.TargetContactID)
	if err != nil {
		return nil, fmt.Errorf("read participation before merge: %w", err)
	}
	_, sourceAwaited, _, err := s.corrections.recordedParticipation(ctx, tx, nil, req.SourceContactID)
	if err != nil {
		return nil, fmt.Errorf("read source awaited outbound before merge: %w", err)
	}
	_, targetAwaited, _, err := s.corrections.recordedParticipation(ctx, tx, nil, req.TargetContactID)
	if err != nil {
		return nil, fmt.Errorf("read target awaited outbound before merge: %w", err)
	}

	// 1. Delete duplicate contact methods (same normalized value and type)
	if err := txQueries.DeleteDuplicateContactMethods(ctx, db.DeleteDuplicateContactMethodsParams{
		SourceContactID: sourceUUID,
		TargetContactID: targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("delete duplicate contact methods: %w", err)
	}

	// 1b. Demote the source's primary methods when the target already has a
	// primary, regardless of method type — idx_contact_method_primary is a
	// unique partial index on (contact_id) WHERE is_primary = true, so an
	// undemoted source primary of any type would collide on transfer.
	if err := txQueries.DemoteSourcePrimaryMethods(ctx, db.DemoteSourcePrimaryMethodsParams{
		SourceContactID: sourceUUID,
		TargetContactID: targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("demote source primary methods: %w", err)
	}

	// 2. Transfer remaining contact methods
	if err := txQueries.TransferContactMethods(ctx, db.TransferContactMethodsParams{
		SourceContactID: sourceUUID,
		TargetContactID: targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("transfer contact methods: %w", err)
	}

	// 3. Merge notepad notes (combine content if both exist)
	notepadCategory := string(repository.NoteCategoryNotepad)
	sourceNotepad, err := txQueries.GetContactNoteByCategory(ctx, db.GetContactNoteByCategoryParams{
		ContactID: sourceUUID,
		Category:  &notepadCategory,
	})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("get source notepad: %w", err)
		}
		// sqlc :one returns a non-nil pointer even on ErrNoRows; nil it so the
		// no-notepad case doesn't flow through the combine path below.
		sourceNotepad = nil
	}

	if sourceNotepad != nil {
		// Delete the source notepad first regardless of content — otherwise
		// TransferNotes repoints it onto the target and collides with the
		// one-notepad-per-contact unique index when the target has one too.
		if err := txQueries.DeleteContactNoteByCategory(ctx, db.DeleteContactNoteByCategoryParams{
			ContactID: sourceUUID,
			Category:  &notepadCategory,
		}); err != nil {
			return nil, fmt.Errorf("delete source notepad: %w", err)
		}

		// An empty-body source notepad (e.g. minted by the pre-fix merge bug)
		// contributes nothing: leave the target's notepad state untouched.
		if sourceNotepad.Body != "" {
			targetNotepad, err := txQueries.GetContactNoteByCategory(ctx, db.GetContactNoteByCategoryParams{
				ContactID: targetUUID,
				Category:  &notepadCategory,
			})
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) {
					return nil, fmt.Errorf("get target notepad: %w", err)
				}
				targetNotepad = nil
			}

			// Determine combined content
			var combinedBody string
			if targetNotepad != nil && targetNotepad.Body != "" {
				// Both have notepads - combine with separator
				combinedBody = targetNotepad.Body + "\n\n---\n\n" + sourceNotepad.Body
			} else {
				// Only source has notepad content
				combinedBody = sourceNotepad.Body
			}

			// Upsert combined content to target
			if _, err := txQueries.UpsertContactNoteByCategory(ctx, db.UpsertContactNoteByCategoryParams{
				ContactID: targetUUID,
				Body:      combinedBody,
				Category:  &notepadCategory,
			}); err != nil {
				return nil, fmt.Errorf("upsert merged notepad: %w", err)
			}
		}
	}

	// Transfer any remaining notes (non-notepad notes for future use)
	if err := txQueries.TransferNotes(ctx, db.TransferNotesParams{
		SourceContactID: sourceUUID,
		TargetContactID: targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("transfer notes: %w", err)
	}

	// 4. Transfer interactions
	if err := txQueries.TransferInteractions(ctx, db.TransferInteractionsParams{
		SourceContactID: sourceUUID,
		TargetContactID: targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("transfer interactions: %w", err)
	}

	// 5. Update calendar events
	if err := txQueries.ReplaceContactInCalendarEvents(ctx, db.ReplaceContactInCalendarEventsParams{
		SourceContactID: sourceUUID,
		TargetContactID: targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("replace contact in calendar events: %w", err)
	}

	// 6. Deduplicate calendar event contact arrays
	if err := txQueries.DeduplicateCalendarEventContacts(ctx, targetUUID); err != nil {
		return nil, fmt.Errorf("deduplicate calendar event contacts: %w", err)
	}

	// 6b. Re-point identity + attribution state. Soft-deleting the source
	// below fires no FK cascades, so every one of these references would
	// otherwise dangle at a live-but-tombstoned row: the external_identity
	// cache would keep attributing future inbound events from the source's
	// handles to the dead contact, and already-committed staging rows
	// (including unprocessed ones) would strand against it.
	if err := txQueries.RepointIdentitiesToContact(ctx, db.RepointIdentitiesToContactParams{
		SourceContactID: &sourceUUID,
		TargetContactID: &targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("repoint external identities: %w", err)
	}
	if err := txQueries.RepointExternalContactsToContact(ctx, db.RepointExternalContactsToContactParams{
		SourceContactID: &sourceUUID,
		TargetContactID: &targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("repoint external contacts: %w", err)
	}
	if err := txQueries.RepointMessagesMessageContact(ctx, db.RepointMessagesMessageContactParams{
		SourceContactID: &sourceUUID,
		TargetContactID: &targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("repoint messages_message staging rows: %w", err)
	}
	if err := txQueries.RepointTelegramMessageContact(ctx, db.RepointTelegramMessageContactParams{
		SourceContactID: &sourceUUID,
		TargetContactID: &targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("repoint telegram_message staging rows: %w", err)
	}
	if err := txQueries.RepointPhoneCallContact(ctx, db.RepointPhoneCallContactParams{
		SourceContactID: &sourceUUID,
		TargetContactID: &targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("repoint phone_call staging rows: %w", err)
	}
	// comms_message needs the savepoint-wrapped two-step (dedup soft-delete
	// then repoint): its dedup unique index includes matched_contact_id, so
	// an email fanned out to both contacts collides on a bare repoint.
	if err := s.commsRepo.RepointContactForMergeTx(ctx, tx, req.SourceContactID, req.TargetContactID); err != nil {
		return nil, fmt.Errorf("repoint comms_message staging rows: %w", err)
	}

	// 6c. contact_task, split by lifecycle: manual rows (user content) follow
	// the survivor in every state (collision-free — no unique index covers
	// lifecycle='manual'). Automated rows (cadence_due/followup_loop)
	// transfer to the survivor whenever no unique index blocks the move; a
	// transfer that loses a race to a concurrent insert falls back to
	// closing rather than failing the merge. Obligation rows follow the
	// survivor in every state. The rest close, with a durable
	// remote close only for rows carrying a real external id. No row is ever
	// deleted by a merge — orphan cleanup of merge-closed automated tasks is
	// tracked separately (issue #811).
	if err := txQueries.RepointManualContactTasksToContact(ctx, db.RepointManualContactTasksToContactParams{
		SourceContactID: sourceUUID,
		TargetContactID: targetUUID,
	}); err != nil {
		return nil, fmt.Errorf("repoint manual contact tasks: %w", err)
	}
	transferredRefs, err := s.contactTaskRepo.TransferAutomatedTasksForMergeTx(ctx, tx, req.SourceContactID, req.TargetContactID)
	if err != nil {
		return nil, fmt.Errorf("transfer automated contact tasks: %w", err)
	}
	logger.Debug().
		Str("source_contact_id", req.SourceContactID.String()).
		Str("target_contact_id", req.TargetContactID.String()).
		Int("transferred_tasks", len(transferredRefs)).
		Msg("merge: transferred automated contact tasks to survivor")
	awaitedBefore := liveFollowUpAwaited(transferredRefs, sourceAwaited, targetAwaited)
	// Obligation tasks move to the survivor in every state; an open
	// obligation the target already holds for the same thread and owing
	// participant absorbs the source's, and the task that loses closes.
	closedRefs, err := s.contactTaskRepo.TransferObligationTasksForMergeTx(ctx, tx, req.SourceContactID, req.TargetContactID, todoist.MetadataKeyPendingTempID)
	if err != nil {
		return nil, fmt.Errorf("transfer obligation tasks: %w", err)
	}
	closedAutomated, err := s.contactTaskRepo.CompleteLiveTasksForContactTx(ctx, tx, req.SourceContactID, todoist.MetadataKeyPendingTempID)
	if err != nil {
		return nil, fmt.Errorf("close live contact tasks: %w", err)
	}
	closedRefs = append(closedRefs, closedAutomated...)
	// Remote-close enqueue for rows with a REAL external id (non-empty and
	// not a pending temp id — mirrors every existing close path's
	// isPendingTempID gate; the close worker has no temp-id guard of its
	// own). Temp-ID and empty-ID rows are closed locally only: their remote
	// cleanup is owned by the create worker's close-while-pending branch
	// (empty id) and the state-aware temp-mapping finalize (temp id).
	var eligibleRefs []repository.CompletedTaskRef
	for _, ref := range closedRefs {
		if ref.ExternalTaskID != "" && ref.PendingTempID != ref.ExternalTaskID {
			eligibleRefs = append(eligibleRefs, ref)
		}
	}
	if len(eligibleRefs) > 0 {
		switch {
		case !s.taskCloseConfigured:
			return nil, errors.New("merge contacts: task close enqueuer not wired (call SetTaskCloseEnqueuer)")
		case !s.taskCloseRemoteEnabled:
			logger.Warn().
				Str("source_contact_id", req.SourceContactID.String()).
				Int("closed_tasks", len(eligibleRefs)).
				Msg("merge: remote task close disabled (follow-up mode off); tasks closed locally only")
		default:
			for _, ref := range eligibleRefs {
				if _, err := s.taskCloseEnqueuer.InsertTx(ctx, tx, consumerjobs.TodoistFollowUpCloseJobArgs{ContactTaskID: ref.ID}, &river.InsertOpts{MaxAttempts: 10}); err != nil {
					return nil, fmt.Errorf("enqueue todoist close for merged task %s: %w", ref.ID, err)
				}
			}
		}
	}

	// 7. Update target contact with field selections and optional new
	// name. This write is profile-only (name/location/birthday/cadence/
	// photo/how_met) and NEVER touches the four cadence columns.
	// Cadence columns are applied in the next step via
	// cadenceUpdater.BulkApply so the sole-writer invariant holds.
	txContactRepo := repository.NewContactRepository(txQueries)
	updateReq := buildMergeUpdateRequest(targetContact, sourceContact, req)
	mergedContact, err = txContactRepo.UpdateContact(ctx, req.TargetContactID, updateReq)
	if err != nil {
		return nil, fmt.Errorf("update target contact: %w", err)
	}

	// Keep the target's person node label synced with the merged name
	// (node.id == contact.id). The UpdateContact above always writes full_name
	// in this same tx, so sync the node UNCONDITIONALLY to avoid divergence.
	nodeRepo := repository.NewNodeRepository(txQueries)
	if err := nodeRepo.UpdateNodeCanonicalLabelTx(ctx, tx, req.TargetContactID, updateReq.FullName); err != nil {
		return nil, fmt.Errorf("sync target person node label: %w", err)
	}

	// 7-graph. Graph merge FIRST: tombstone the source person node
	// (merged_into=target, deleted_at=now) and re-point every assertion touching
	// the source onto the target node (D9). This migrates the source contact's OWN
	// knowledge edges/facts onto the survivor. It runs BEFORE the field-selection
	// apply below so the user's per-field merge choice is the LAST writer and wins:
	// a re-pointed source value can supersede the target's prior, but the chosen
	// value (asserted next) then supersedes it in turn, and the inline cache
	// refresh reflects the final state. Where the user kept the target's value the
	// re-pointed same-value source row collapses via proposition identity.
	if err := s.knowledge.mergeNodes(ctx, tx, req.SourceContactID, req.TargetContactID); err != nil {
		return nil, fmt.Errorf("merge source node into target: %w", err)
	}

	// Authority flip: the merged profile's location/birthday/how_met (target-or-
	// source per field selection) are persisted as assertions on the target node,
	// then the cache columns refresh inline. updateReq carries the chosen values;
	// targetContact carries the pre-merge values, so the diff drives
	// supersession (a source-preferred field) vs corroboration (target kept).
	if err := s.knowledge.applyUpdate(ctx, tx, req.TargetContactID,
		knowledgeFieldValues{Location: updateReq.Location, Birthday: updateReq.Birthday, HowMet: updateReq.HowMet},
		knowledgeFieldValues{Location: targetContact.Location, Birthday: targetContact.Birthday, HowMet: targetContact.HowMet},
		knowledgeFieldProvenance{
			SourceKind:     repository.SourceKindUser,
			ProducerKind:   repository.ProducerKindUser,
			SourceIDPrefix: "merge",
		}); err != nil {
		return nil, fmt.Errorf("apply merged contact knowledge: %w", err)
	}

	if s.cadence == nil {
		return nil, errors.New("merge contacts: cadence updater not wired (pass cadence to NewContactService)")
	}
	// 7a. The graph merge re-points each contact's corrections onto the
	// survivor, so a removal of one contact now covers the other's
	// observation of the same interaction. When the merge excludes an
	// observation that was effective before it, the survivor's cadence fields
	// and follow-up tasks are recomputed from its effective participation as
	// a correction recomputes them (CAD-047, CAD-048), in place of 7b.
	recomputed, err := s.recomputeMergeExclusionsTx(ctx, tx, req.TargetContactID, targetContact.Cadence, updateReq.Cadence, effectiveBefore, awaitedBefore)
	if err != nil {
		return nil, err
	}

	// 7b. Otherwise forward-max merged cadence columns through
	// CadenceUpdater.BulkApply. The merged cadence string may come from
	// the source (when FieldSelections.Cadence == "source"), so
	// contact_by is derived from the CHOSEN cadence value — not from
	// the pre-merge target.cadence, which might have been overwritten
	// above.
	if !recomputed {
		mergedFields := buildMergeCadenceFields(targetContact, sourceContact, updateReq.Cadence)
		if err := s.cadence.BulkApply(ctx, tx, req.TargetContactID, mergedFields); err != nil {
			return nil, fmt.Errorf("bulk apply merged cadence: %w", err)
		}
	}

	// 7a or 7b is a second UPDATE on the contact row, so the profile-
	// only UpdateContact's RETURNING values (updated_at + the four
	// cadence columns) are stale. Re-fetch inside the tx so the struct
	// the caller receives matches the committed row bit-for-bit.
	mergedContact, err = txContactRepo.GetContact(ctx, req.TargetContactID)
	if err != nil {
		return nil, fmt.Errorf("refetch merged contact after bulk apply: %w", err)
	}

	// 8. Carry the source's household membership to the target when the
	// target has none. The soft delete below drops whatever membership the
	// source still holds (the contact_soft_delete_drops_household_member
	// trigger), so a target with its own household keeps it.
	if err := repository.NewHouseholdRepository(txQueries).TransferMembershipForMerge(ctx, sourceUUID, targetUUID); err != nil {
		return nil, fmt.Errorf("transfer household membership: %w", err)
	}

	// 9. Soft delete source contact
	if err := txQueries.SoftDeleteContact(ctx, sourceUUID); err != nil {
		return nil, fmt.Errorf("soft delete source contact: %w", err)
	}

	// Test-only commit barrier: lets a race test commit a source-attributed
	// row from a second connection between the in-tx repoints above and the
	// commit below, deterministically exercising the post-commit second
	// pass. Nil in production.
	if s.mergeCommitBarrier != nil {
		s.mergeCommitBarrier()
	}

	// Commit transaction
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	// Post-commit second pass over the attribution repoints. The merge tx
	// runs at READ COMMITTED and only tombstones the source at commit, so a
	// concurrently racing ingest can read the pre-merge identity row (cache
	// hit → source) and commit a source-attributed row AFTER the in-tx
	// repoint statements took their snapshots. Re-running the idempotent
	// repoints once post-commit catches every raced row committed before
	// this pass. Best-effort: the merge itself committed, so failures are
	// logged at ERROR and do not fail the merge. (Residual: a raced ingest
	// committing after this pass strands at most one row — staging rows
	// self-heal via the identity liveness guard on the next event;
	// external_contact is the documented indefinite residual, fixed
	// manually via the import UI.)
	s.repointMergedAttributionSecondPass(ctx, req.SourceContactID, req.TargetContactID)

	// Attach methods to the merged contact
	if err := s.attachMethods(ctx, mergedContact); err != nil {
		return nil, err
	}

	return mergedContact, nil
}

// effectiveObservationsTx returns the set of observations in the contacts'
// effective participation.
func (s *ContactService) effectiveObservationsTx(ctx context.Context, tx pgx.Tx, contactIDs ...uuid.UUID) (map[uuid.UUID]bool, error) {
	observations := map[uuid.UUID]bool{}
	for _, contactID := range contactIDs {
		entries, err := s.interactionRepo.ListEffectiveParticipationTx(ctx, tx, contactID)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			for _, member := range entry.Members {
				observations[member.ObservationID] = true
			}
		}
	}
	return observations, nil
}

// liveFollowUpAwaited returns the outbound the merge survivor's live
// follow-up, when it holds one, tracks after the merge moved the source's live
// automated tasks: the source's awaited outbound when the transfer moved the
// source's follow-up, the target's otherwise. The follow-up reconciliation
// reads it only when a follow-up is live.
func liveFollowUpAwaited(transferred []repository.TransferredTaskRef, sourceAwaited, targetAwaited *repository.ApplyInteractionRequest) *repository.ApplyInteractionRequest {
	for _, ref := range transferred {
		if ref.Lifecycle == contacttask.LifecycleFollowUpLoop {
			return sourceAwaited
		}
	}
	return targetAwaited
}

// recomputeMergeExclusionsTx recomputes the merge survivor from its effective
// participation when the merge excluded an observation in effectiveBefore,
// and reports whether it did. The corrected observations are the excluded
// ones. The state before the correction is the survivor's own cadence row,
// which the merge has not yet written, and awaitedBefore, the outbound the
// survivor's live follow-up tracks (see liveFollowUpAwaited).
//
// priorCadence is the survivor's cadence before the merge and mergedCadence
// the cadence the merge selected. When the selection changes the survivor's
// cadence, the change applies as a cadence edit before the recompute, so
// contact_by derives from the selected cadence whether or not the
// correction moves last_contacted. The edit derives from the survivor's row
// as this transaction reads it, which the merge's profile write has locked,
// so a recording committed before the merge took its locks counts.
func (s *ContactService) recomputeMergeExclusionsTx(
	ctx context.Context, tx pgx.Tx, survivorID uuid.UUID, priorCadence, mergedCadence *string, effectiveBefore map[uuid.UUID]bool, awaitedBefore *repository.ApplyInteractionRequest,
) (bool, error) {
	effectiveAfter, err := s.effectiveObservationsTx(ctx, tx, survivorID)
	if err != nil {
		return false, fmt.Errorf("read participation after merge: %w", err)
	}
	before := contactBefore{contactID: survivorID, awaited: awaitedBefore}
	excluded := false
	for observationID := range effectiveBefore {
		if effectiveAfter[observationID] {
			continue
		}
		excluded = true
		row, err := s.interactionRepo.GetInteractionTx(ctx, tx, observationID)
		if err != nil {
			return false, fmt.Errorf("read observation %s excluded by merge: %w", observationID, err)
		}
		if row.RecordedAt.After(before.judgedRecordedAt) {
			before.judgedRecordedAt = row.RecordedAt
		}
	}
	if !excluded {
		return false, nil
	}
	if s.followUp == nil {
		return false, errors.New("merge contacts: follow-up consumer not wired (pass followUp to NewContactService)")
	}
	if !stringPtrEqual(priorCadence, mergedCadence) {
		survivor, err := s.contactRepo.GetContactTx(ctx, tx, survivorID)
		if err != nil {
			return false, fmt.Errorf("read survivor before applying merged cadence: %w", err)
		}
		if err := s.cadence.ApplyContactByOverride(ctx, tx, survivorID, cadenceEditContactBy(mergedCadence, survivor)); err != nil {
			return false, fmt.Errorf("apply merged cadence contact_by: %w", err)
		}
	}
	if err := s.corrections.recompute(ctx, tx, uuid.New(), []contactBefore{before}); err != nil {
		return false, fmt.Errorf("recompute merged contact from effective participation: %w", err)
	}
	return true, nil
}

// repointMergedAttributionSecondPass re-runs the merge's identity +
// external_contact + staging repoints once via the non-tx path. Every
// statement is an idempotent "WHERE ... = source" update, so re-running after
// commit is safe; comms_message reuses the savepoint-wrapped two-step inside
// a short transaction. Errors are logged at ERROR and swallowed — see the
// call site in MergeContacts.
func (s *ContactService) repointMergedAttributionSecondPass(ctx context.Context, sourceID, targetID uuid.UUID) {
	q := s.database.Queries

	logSecondPassErr := func(step string, err error) {
		logger.Error().Err(err).
			Str("source_contact_id", sourceID.String()).
			Str("target_contact_id", targetID.String()).
			Str("step", step).
			Msg("merge attribution second pass failed; raced rows may remain attributed to the merged-away contact")
	}

	if err := q.RepointIdentitiesToContact(ctx, db.RepointIdentitiesToContactParams{
		SourceContactID: &sourceID, TargetContactID: &targetID,
	}); err != nil {
		logSecondPassErr("external_identity", err)
	}
	if err := q.RepointExternalContactsToContact(ctx, db.RepointExternalContactsToContactParams{
		SourceContactID: &sourceID, TargetContactID: &targetID,
	}); err != nil {
		logSecondPassErr("external_contact", err)
	}
	if err := q.RepointMessagesMessageContact(ctx, db.RepointMessagesMessageContactParams{
		SourceContactID: &sourceID, TargetContactID: &targetID,
	}); err != nil {
		logSecondPassErr("messages_message", err)
	}
	if err := q.RepointTelegramMessageContact(ctx, db.RepointTelegramMessageContactParams{
		SourceContactID: &sourceID, TargetContactID: &targetID,
	}); err != nil {
		logSecondPassErr("telegram_message", err)
	}
	if err := q.RepointPhoneCallContact(ctx, db.RepointPhoneCallContactParams{
		SourceContactID: &sourceID, TargetContactID: &targetID,
	}); err != nil {
		logSecondPassErr("phone_call", err)
	}
	if err := pgx.BeginTxFunc(ctx, s.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return s.commsRepo.RepointContactForMergeTx(ctx, tx, sourceID, targetID)
	}); err != nil {
		logSecondPassErr("comms_message", err)
	}
}

// cadenceEditContactBy returns the contact_by a cadence edit derives
// (CON-007): cadenceStr's interval after the contact's last_contacted, or
// after its creation when it has none. An empty or unparseable cadence
// derives none.
func cadenceEditContactBy(cadenceStr *string, contact *repository.Contact) *time.Time {
	if cadenceStr == nil || *cadenceStr == "" {
		return nil
	}
	cadenceType, err := cadence.ParseCadence(*cadenceStr)
	if err != nil {
		return nil
	}
	base := contact.CreatedAt
	if contact.LastContacted != nil {
		base = *contact.LastContacted
	}
	t := cadence.CalculateContactBy(base, cadenceType)
	return &t
}

// buildMergeUpdateRequest creates an UpdateContactRequest based on field selections
func buildMergeUpdateRequest(targetContact, sourceContact *repository.Contact, req MergeContactsRequest) repository.UpdateContactRequest {
	updateReq := repository.UpdateContactRequest{
		FullName:     targetContact.FullName,
		Location:     targetContact.Location,
		Birthday:     targetContact.Birthday,
		HowMet:       targetContact.HowMet,
		Cadence:      targetContact.Cadence,
		ProfilePhoto: targetContact.ProfilePhoto,
	}

	// Override name if provided
	if req.NewName != nil && *req.NewName != "" {
		updateReq.FullName = *req.NewName
	}

	// Apply field selections
	if req.FieldSelections.Location == "source" && sourceContact.Location != nil {
		updateReq.Location = sourceContact.Location
	}
	if req.FieldSelections.Birthday == "source" && sourceContact.Birthday != nil {
		updateReq.Birthday = sourceContact.Birthday
	}
	if req.FieldSelections.Cadence == "source" && sourceContact.Cadence != nil {
		updateReq.Cadence = sourceContact.Cadence
	}

	// Notes are handled separately in MergeContacts using the note table

	return updateReq
}

// buildMergeCadenceFields computes the per-field forward-max cadence
// values for MergeContacts. Timestamp columns take max(source, target);
// contact_by is derived from the CHOSEN merged cadence string + the
// merged max(last_contacted) — not from either pre-merge value, so a
// merge that elects the source's cadence string gets a freshly-computed
// contact_by rather than preserving target's stale one.
//
// Returns the fields struct as-is; CadenceUpdater.BulkApply routes on
// the forward-only branch so a source-preferring merge can never move
// target state backward.
func buildMergeCadenceFields(targetContact, sourceContact *repository.Contact, mergedCadence *string) repository.ContactCadenceFields {
	fields := repository.ContactCadenceFields{
		LastContacted:      maxTimePtr(targetContact.LastContacted, sourceContact.LastContacted),
		LastOutreachAt:     maxTimePtr(targetContact.LastOutreachAt, sourceContact.LastOutreachAt),
		LastResponseAt:     maxTimePtr(targetContact.LastResponseAt, sourceContact.LastResponseAt),
		AwaitingReplyUntil: maxTimePtr(targetContact.AwaitingReplyUntil, sourceContact.AwaitingReplyUntil),
	}
	// Derive merged contact_by from the CHOSEN cadence (which may be the
	// source's after field-selection). Base = merged last_contacted or
	// the newer created_at. Parse failures fall through to nil.
	if mergedCadence != nil && *mergedCadence != "" {
		if cadenceType, err := cadence.ParseCadence(*mergedCadence); err == nil {
			var base time.Time
			switch {
			case fields.LastContacted != nil:
				base = *fields.LastContacted
			case targetContact.CreatedAt.After(sourceContact.CreatedAt):
				base = targetContact.CreatedAt
			default:
				base = sourceContact.CreatedAt
			}
			t := cadence.CalculateContactBy(base, cadenceType)
			fields.ContactBy = &t
		}
	}
	return fields
}

// maxTimePtr returns a pointer to the strictly-later of a and b.
// nil-nil returns nil; otherwise the non-nil side wins.
func maxTimePtr(a, b *time.Time) *time.Time {
	switch {
	case a == nil && b == nil:
		return nil
	case a == nil:
		return b
	case b == nil:
		return a
	case b.After(*a):
		return b
	default:
		return a
	}
}
