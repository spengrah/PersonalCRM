package service

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// savepointTx stands in for the caller's transaction: each Begin opens a
// recordingSavepoint whose Rollback and Commit fail with the given errors.
type savepointTx struct {
	pgx.Tx
	rollbackErr, releaseErr error
	savepoints              []*recordingSavepoint
}

func (tx *savepointTx) Begin(context.Context) (pgx.Tx, error) {
	sp := &recordingSavepoint{rollbackErr: tx.rollbackErr, releaseErr: tx.releaseErr}
	tx.savepoints = append(tx.savepoints, sp)
	return sp, nil
}

// recordingSavepoint counts its rollbacks and releases.
type recordingSavepoint struct {
	pgx.Tx
	rollbackErr, releaseErr error
	rollbacks, releases     int
}

func (sp *recordingSavepoint) Rollback(context.Context) error {
	sp.rollbacks++
	return sp.rollbackErr
}

func (sp *recordingSavepoint) Commit(context.Context) error {
	sp.releases++
	return sp.releaseErr
}

// TestRetryInSavepoint observes AssertTx's retry: only a conflict whose
// savepoint rolled back runs again; a failed rollback and a failed release
// are returned as they are, and a released savepoint is never rolled back.
// A failed rollback once matched the conflict through the joined error and
// ran again without end.
func TestRetryInSavepoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("a conflict whose rollback succeeds runs again", func(t *testing.T) {
		t.Parallel()
		tx := &savepointTx{}
		attempts := 0
		got, err := retryInSavepoint(ctx, tx, func(pgx.Tx) (int, error) {
			attempts++
			if attempts == 1 {
				return 0, errAssertionChanged
			}
			return 7, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 7, got)
		assert.Equal(t, 2, attempts)
		require.Len(t, tx.savepoints, 2)
		assert.Equal(t, 1, tx.savepoints[0].rollbacks)
		assert.Equal(t, 0, tx.savepoints[0].releases)
		assert.Equal(t, 0, tx.savepoints[1].rollbacks)
		assert.Equal(t, 1, tx.savepoints[1].releases)
	})

	t.Run("a conflict whose rollback fails returns the rollback's error", func(t *testing.T) {
		t.Parallel()
		rollbackErr := errors.New("connection lost")
		tx := &savepointTx{rollbackErr: rollbackErr}
		attempts := 0
		_, err := retryInSavepoint(ctx, tx, func(pgx.Tx) (int, error) {
			attempts++
			return 0, errAssertionChanged
		})
		require.ErrorIs(t, err, rollbackErr)
		assert.NotErrorIs(t, err, errAssertionChanged)
		assert.Equal(t, 1, attempts)
	})

	t.Run("another error rolls back and is returned", func(t *testing.T) {
		t.Parallel()
		attemptErr := errors.New("validation failed")
		tx := &savepointTx{}
		_, err := retryInSavepoint(ctx, tx, func(pgx.Tx) (int, error) { return 0, attemptErr })
		require.ErrorIs(t, err, attemptErr)
		require.Len(t, tx.savepoints, 1)
		assert.Equal(t, 1, tx.savepoints[0].rollbacks)
	})

	t.Run("a failed release is returned without rolling back the closed savepoint", func(t *testing.T) {
		t.Parallel()
		releaseErr := errors.New("release failed")
		tx := &savepointTx{releaseErr: releaseErr}
		attempts := 0
		_, err := retryInSavepoint(ctx, tx, func(pgx.Tx) (int, error) {
			attempts++
			return 1, nil
		})
		require.ErrorIs(t, err, releaseErr)
		assert.Equal(t, 1, attempts)
		require.Len(t, tx.savepoints, 1)
		assert.Equal(t, 1, tx.savepoints[0].releases)
		assert.Equal(t, 0, tx.savepoints[0].rollbacks)
	})
}
