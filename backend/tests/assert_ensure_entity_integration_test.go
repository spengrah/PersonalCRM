//go:build integration_testdb

package tests

import (
	"context"
	"testing"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ensureEntity runs EnsureEntityTx in its own committed transaction and
// registers cleanup of the nodes whose labels start with prefix.
func (h *assertHarness) ensureEntity(t *testing.T, ctx context.Context, prefix, subtype, label string) uuid.UUID {
	t.Helper()
	t.Cleanup(func() { _, _ = h.support.DeleteNodesByLabelPrefix(ctx, prefix) })
	var id uuid.UUID
	h.inTx(t, ctx, func(tx pgx.Tx) error {
		var err error
		id, err = h.svc.EnsureEntityTx(ctx, tx, subtype, label)
		return err
	})
	return id
}

// TestAssertService_EnsureEntityTx observes that a label resolves by
// find-or-create on the entity's subtype and normalized name.
//
// TODO: cite MCP-017.object-resolution here once MCP-017 is current;
// spec-coverage refuses a citation of a proposed behavior.
func TestAssertService_EnsureEntityTx(t *testing.T) {
	testsupport.RequireDatabase(t)
	t.Parallel()
	h, ctx := newAssertHarness(t, ctx0())

	t.Run("one label twice yields one entity", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		label := gen.Prefix() + "Acme"

		first := h.ensureEntity(t, ctx, gen.Prefix(), repository.EntitySubtypeOrganization, label)
		second := h.ensureEntity(t, ctx, gen.Prefix(), repository.EntitySubtypeOrganization, label)

		assert.Equal(t, first, second)
		entity, err := h.entityRepo.GetEntity(ctx, first)
		require.NoError(t, err)
		assert.Equal(t, repository.EntitySubtypeOrganization, entity.Subtype)
	})

	t.Run("labels that normalize equal yield one entity", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)

		first := h.ensureEntity(t, ctx, gen.Prefix(), repository.EntitySubtypeTopic, gen.Prefix()+"Rock Climbing")
		second := h.ensureEntity(t, ctx, gen.Prefix(), repository.EntitySubtypeTopic, "  "+gen.Prefix()+"rock climbing ")

		assert.Equal(t, first, second)
	})

	t.Run("one label under two subtypes yields two entities", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		label := gen.Prefix() + "Climbing"

		organization := h.ensureEntity(t, ctx, gen.Prefix(), repository.EntitySubtypeOrganization, label)
		topic := h.ensureEntity(t, ctx, gen.Prefix(), repository.EntitySubtypeTopic, label)

		assert.NotEqual(t, organization, topic)
	})
}
