package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// changeSet records the existing assertions one call touches (KNW-095). Every
// write path notes a row before it changes it, so the first note holds the
// row's state before the call. The state after the call is read back from the
// database when the call ends, and a touched row whose state did not change is
// not reported, so a note never has to predict what its write will do.
//
// inserted holds the rows the call inserted, which it never notes: they had
// no state before the call.
type changeSet struct {
	order    []uuid.UUID
	touched  map[uuid.UUID]*touchedAssertion
	inserted map[uuid.UUID]bool
}

type touchedAssertion struct {
	kind   AssertionChangeKind
	before AssertionState
}

func newChangeSet() *changeSet {
	return &changeSet{touched: make(map[uuid.UUID]*touchedAssertion), inserted: make(map[uuid.UUID]bool)}
}

// note records that the call is about to change a, as kind. Call it before
// changing a, in memory or in the database. A row noted twice keeps its first
// state and the higher-ranked kind (a status change over a validity change
// over a confidence change). outcome settles widened against corroborated from
// the row's validity before and after.
func (c *changeSet) note(a *repository.Assertion, kind AssertionChangeKind) {
	if t, ok := c.touched[a.ID]; ok {
		if changeKindRank(kind) > changeKindRank(t.kind) {
			t.kind = kind
		}
		return
	}
	c.order = append(c.order, a.ID)
	c.touched[a.ID] = &touchedAssertion{kind: kind, before: AssertionStateOf(a)}
}

func changeKindRank(k AssertionChangeKind) int {
	switch k {
	case AssertionChangeCorroborated:
		return 1
	case AssertionChangeWidened, AssertionChangeBounded:
		return 2
	default: // superseded, merged, accepted, rejected: the status changes
		return 3
	}
}

// outcome builds the call's AssertOutcome: the resulting assertion and, in the
// order they were first touched, the noted rows whose state changed. A row
// noted widened or corroborated is reported widened when its validity changed
// and corroborated when only its confidence or trust tier did, whatever the
// call meant to do to it.
func (s *AssertService) outcome(ctx context.Context, tx pgx.Tx, result *repository.Assertion, c *changeSet) (AssertOutcome, error) {
	out := AssertOutcome{Assertion: result, Created: c.inserted[result.ID]}
	for _, id := range c.order {
		row, err := s.assertionRepo.GetAssertionTx(ctx, tx, id)
		if err != nil {
			return AssertOutcome{}, fmt.Errorf("read changed assertion %s: %w", id, err)
		}
		t := c.touched[id]
		after := AssertionStateOf(row)
		if t.before.equal(after) {
			continue
		}
		kind := t.kind
		if kind == AssertionChangeWidened || kind == AssertionChangeCorroborated {
			kind = AssertionChangeCorroborated
			if !t.before.sameValidity(after) {
				kind = AssertionChangeWidened
			}
		}
		out.Changed = append(out.Changed, AssertionChange{AssertionID: id, Kind: kind, Before: t.before, After: after})
	}
	return out, nil
}

// errAssertionChanged reports that another writer changed an assertion this
// call read without a row lock before the call wrote it. AssertTx then runs
// the write again from fresh reads.
var errAssertionChanged = errors.New("assert: an assertion changed since it was read")

// claimSeen checks, in one atomic statement, that row, read without a row
// lock, still holds the state this call read, and takes the row lock the
// call's writes to it take anyway. Call it before the call first writes such
// a row, so the state noted as before is the state the writes replace and the
// values the call computed from it are not stale (KNW-095).
func (s *AssertService) claimSeen(ctx context.Context, tx pgx.Tx, row *repository.Assertion) error {
	held, err := s.assertionRepo.ClaimAssertionStateTx(ctx, tx, row)
	if err != nil {
		return fmt.Errorf("claim assertion %s: %w", row.ID, err)
	}
	if !held {
		return errAssertionChanged
	}
	return nil
}

// timePtrEqual compares two nullable instants.
func timePtrEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// assertionIDs returns the ids of rows, in order.
func assertionIDs(rows []repository.Assertion) []uuid.UUID {
	ids := make([]uuid.UUID, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	return ids
}

// sameIDSet reports whether a and b hold the same ids, ignoring order and
// repetition.
func sameIDSet(a, b []uuid.UUID) bool {
	setA := make(map[uuid.UUID]struct{}, len(a))
	for _, id := range a {
		setA[id] = struct{}{}
	}
	setB := make(map[uuid.UUID]struct{}, len(b))
	for _, id := range b {
		if _, ok := setA[id]; !ok {
			return false
		}
		setB[id] = struct{}{}
	}
	return len(setA) == len(setB)
}
