//go:build integration_testdb

package tests

import (
	"context"
	"errors"
	"testing"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/tests/testsupport"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// savepointFaults is the caller's transaction as AssertTx receives it, with
// pgx failures injected into the savepoints AssertTx opens in it: when set,
// rollbackErr fails each savepoint's rollback and releaseErr its release,
// after the real one ran. With conflict set, it runs before the first claim
// of an assertion's state and commits a change to that assertion on another
// connection, so the claim finds the assertion changed since AssertTx read
// it: a conflict.
type savepointFaults struct {
	pgx.Tx
	conflict                func(context.Context) error
	conflicted              bool
	rollbackErr, releaseErr error
}

func (tx *savepointFaults) Begin(ctx context.Context) (pgx.Tx, error) {
	sp, err := tx.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &faultySavepoint{Tx: sp, faults: tx}, nil
}

// faultySavepoint is one savepoint savepointFaults opened.
type faultySavepoint struct {
	pgx.Tx
	faults *savepointFaults
}

func (sp *faultySavepoint) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f := sp.faults
	if sql == db.ClaimAssertionState && f.conflict != nil && !f.conflicted {
		f.conflicted = true
		if err := f.conflict(ctx); err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	return sp.Tx.Exec(ctx, sql, args...)
}

func (sp *faultySavepoint) Rollback(ctx context.Context) error {
	err := sp.Tx.Rollback(ctx)
	if sp.faults.rollbackErr != nil {
		return sp.faults.rollbackErr
	}
	return err
}

func (sp *faultySavepoint) Commit(ctx context.Context) error {
	err := sp.Tx.Commit(ctx)
	if sp.faults.releaseErr != nil {
		return sp.faults.releaseErr
	}
	return err
}

// TestAssertService_SavepointRetry observes AssertTx's answer to a conflict
// and to savepoint failures in the caller's transaction: a conflict whose
// savepoint rolled back runs again from fresh reads and succeeds; a conflict
// whose rollback failed returns the rollback's error and is not run again; a
// failed release returns its error. A failed rollback once matched the
// conflict through the joined error and ran again on a transaction in an
// unknown state.
func TestAssertService_SavepointRetry(t *testing.T) {
	testsupport.RequireDatabase(t)
	t.Parallel()
	h, ctx := newAssertHarness(t, ctx0())

	// corroborating seeds an accepted preference at confidence 80 and returns
	// a change of it another writer commits, and a run of a request that
	// corroborates it at 95, which claims the assertion's state before raising
	// its confidence.
	corroborating := func(t *testing.T) (func(context.Context) error, func(*savepointFaults) (int16, error)) {
		t.Helper()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		existing := h.assertTx(t, ctx, textFactReq(subject, "preference", "tea", gen.Prefix(), "a")).Assertion
		require.EqualValues(t, 80, existing.Confidence)
		otherWriter := func(ctx context.Context) error {
			return pgx.BeginFunc(ctx, h.database.Pool, func(tx pgx.Tx) error {
				return h.assertionRepo.UpdateAssertionConfidenceTrustTx(ctx, tx, existing.ID, existing.Confidence+1, existing.TrustTier)
			})
		}
		req := textFactReq(subject, "preference", "tea", gen.Prefix(), "b")
		req.Confidence = 95
		run := func(faults *savepointFaults) (int16, error) {
			tx, err := h.database.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(ctx) }()
			faults.Tx = tx
			out, err := h.svc.AssertTx(ctx, faults, req)
			if err != nil {
				return 0, err
			}
			return out.Assertion.Confidence, nil
		}
		return otherWriter, run
	}

	t.Run("a conflict whose savepoint rolled back runs again", func(t *testing.T) {
		t.Parallel()
		otherWriter, run := corroborating(t)
		faults := &savepointFaults{conflict: otherWriter}
		confidence, err := run(faults)
		require.NoError(t, err)
		assert.True(t, faults.conflicted, "the first attempt met the conflict")
		assert.EqualValues(t, 95, confidence)
	})

	t.Run("a conflict whose rollback failed returns the rollback's error", func(t *testing.T) {
		t.Parallel()
		otherWriter, run := corroborating(t)
		rollbackErr := errors.New("connection lost")
		faults := &savepointFaults{conflict: otherWriter, rollbackErr: rollbackErr}
		_, err := run(faults)
		require.ErrorIs(t, err, rollbackErr)
		assert.True(t, faults.conflicted, "the attempt met the conflict")
	})

	t.Run("a failed release returns its error", func(t *testing.T) {
		t.Parallel()
		_, run := corroborating(t)
		releaseErr := errors.New("release failed")
		_, err := run(&savepointFaults{releaseErr: releaseErr})
		require.ErrorIs(t, err, releaseErr)
	})
}
