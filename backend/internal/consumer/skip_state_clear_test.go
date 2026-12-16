package consumer

import (
	"context"
	"errors"
	"testing"
	"time"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// TestSkipStateClear_BuildInteractionWrite pins that an interaction clears
// skip state only when it advances last_contacted (CAD-045): inbound and
// mutual against no or an earlier last_contacted, never outbound, and never
// one at or before last_contacted.
func TestSkipStateClear_BuildInteractionWrite(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	earlier, later := now.Add(-time.Hour), now.Add(time.Hour)
	cases := []struct {
		name      string
		direction string
		prev      *time.Time
		want      bool
	}{
		{"inbound, no last_contacted", repository.InteractionDirectionInbound, nil, true},
		{"inbound after last_contacted", repository.InteractionDirectionInbound, &earlier, true},
		{"inbound before last_contacted", repository.InteractionDirectionInbound, &later, false},
		{"inbound at last_contacted", repository.InteractionDirectionInbound, &now, false},
		{"mutual after last_contacted", repository.InteractionDirectionMutual, &earlier, true},
		{"mutual before last_contacted", repository.InteractionDirectionMutual, &later, false},
		{"outbound", repository.InteractionDirectionOutbound, nil, false},
		{"unknown", "unknown", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := h.buildInteractionWrite(uuid.New(), tc.direction, now, repository.ContactCadenceFields{LastContacted: tc.prev}, "monthly")
			require.Equal(t, tc.want, req.ClearSkipState)
		})
	}
}

type skipStateErrorTx struct{ pgx.Tx }

func (*skipStateErrorTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("skip state test tx")
}

func TestSkipStateClear_ApplyTxShortCircuit(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	req := cadenceWriteRequest{ContactID: uuid.New(), Branch: repository.CadenceBranchForward, ClearSkipState: true}
	var tx *skipStateErrorTx
	err := h.applyTx(t.Context(), tx, req)
	require.Error(t, err, "clearing skip state must reach the writer rather than short-circuit")

	req.ClearSkipState = false
	require.NoError(t, h.applyTx(t.Context(), tx, req))
}
