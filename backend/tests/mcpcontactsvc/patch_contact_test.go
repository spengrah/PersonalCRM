//go:build integration_testdb

package mcpcontactsvc

import (
	"context"
	"testing"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// fixture is one replay harness, whose contact service is the production
// wiring, and the generator its contacts are drawn from. The generator is not
// safe for concurrent use, so the subtests that share a fixture run serially.
type fixture struct {
	ctx context.Context
	h   *synthetic.Harness
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	ns := "mcs" + uuid.NewString()[:8]
	return &fixture{ctx: ctx, h: synthetic.NewHarnessForNamespace(t, ctx, ns, 1)}
}

// seed creates a contact with cadence monthly, a location, a birthday, a how
// met, a profile photo and an email and a phone, the email primary. The
// factory has no profile photo, so UpdateContact stores it.
func (f *fixture) seed(t *testing.T) *repository.Contact {
	t.Helper()
	spec := f.h.Generator().Contact(
		factory.WithEmail(), factory.WithPhone(), factory.WithCadence("monthly"),
		factory.WithLocation("Lisbon"), factory.WithHowMet("a conference"),
		factory.WithBirthday(mustDate(t, "1990-04-02")),
	)
	seeded, err := f.h.SeedContact(f.ctx, spec)
	require.NoError(t, err)
	_, err = f.h.ContactService().UpdateContact(f.ctx, seeded.ID, repository.UpdateContactRequest{
		FullName: seeded.FullName, Location: seeded.Location, Birthday: seeded.Birthday,
		HowMet: seeded.HowMet, Cadence: seeded.Cadence, ProfilePhoto: ptr("https://example.test/photo.jpg"),
	})
	require.NoError(t, err)
	contact := f.contact(t, seeded.ID)
	require.NotNil(t, contact.ProfilePhoto)
	return contact
}

// requireUnpatchedFieldsKept fails unless after holds before's location,
// birthday, how met, profile photo and methods, each method with its id, type,
// value and primary flag.
func requireUnpatchedFieldsKept(t *testing.T, before, after *repository.Contact) {
	t.Helper()
	require.Equal(t, before.Location, after.Location)
	require.Equal(t, before.Birthday, after.Birthday)
	require.Equal(t, before.HowMet, after.HowMet)
	require.Equal(t, before.ProfilePhoto, after.ProfilePhoto)
	require.ElementsMatch(t, before.Methods, after.Methods)
}

// inTx runs fn in a transaction and commits it when fn returns no error.
func (f *fixture) inTx(t *testing.T, fn func(tx pgx.Tx)) {
	t.Helper()
	tx, err := f.h.Database().Pool.Begin(f.ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(f.ctx) }()
	fn(tx)
	require.NoError(t, tx.Commit(f.ctx))
}

func (f *fixture) contact(t *testing.T, id uuid.UUID) *repository.Contact {
	t.Helper()
	c, err := f.h.ContactService().GetContact(f.ctx, id)
	require.NoError(t, err)
	return c
}

func ptr[T any](v T) *T { return &v }

func TestPatchContactTx(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	svc := f.h.ContactService()

	t.Run("a patch of cadence alone changes contact_by as UpdateContact does and nothing else", func(t *testing.T) {
		before := f.seed(t)

		var overwrites []service.ContactOverwrite
		f.inTx(t, func(tx pgx.Tx) {
			var err error
			_, overwrites, err = svc.PatchContactTx(f.ctx, tx, before.ID, service.ContactPatch{Cadence: ptr("weekly")})
			require.NoError(t, err)
		})

		after := f.contact(t, before.ID)
		require.Equal(t, "weekly", *after.Cadence)
		require.Equal(t, before.FullName, after.FullName)
		requireUnpatchedFieldsKept(t, before, after)
		require.Equal(t, []service.ContactOverwrite{
			{Field: "clock", Previous: service.ContactClockOf(before), Current: service.ContactClockOf(after)},
			{Field: "cadence", Previous: "monthly", Current: "weekly"},
		}, overwrites, "the clock the cadence writer recomputed comes before the cadence")

		// UpdateContact with the same profile and cadence recomputes contact_by
		// from the same base, so it must leave the patch's contact_by as it is.
		require.NotNil(t, after.ContactBy)
		viaUpdate, err := svc.UpdateContact(f.ctx, before.ID, repository.UpdateContactRequest{
			FullName: after.FullName, Location: after.Location, Birthday: after.Birthday,
			HowMet: after.HowMet, Cadence: after.Cadence, ProfilePhoto: after.ProfilePhoto,
		})
		require.NoError(t, err)
		require.Equal(t, viaUpdate.ContactBy.UTC(), after.ContactBy.UTC())
	})

	t.Run("a patch of full_name alone renames the person node", func(t *testing.T) {
		before := f.seed(t)
		renamed := f.h.Namespace() + " renamed"

		var overwrites []service.ContactOverwrite
		f.inTx(t, func(tx pgx.Tx) {
			var err error
			_, overwrites, err = svc.PatchContactTx(f.ctx, tx, before.ID, service.ContactPatch{FullName: &renamed})
			require.NoError(t, err)
		})

		after := f.contact(t, before.ID)
		require.Equal(t, renamed, after.FullName)
		require.Equal(t, before.Cadence, after.Cadence)
		requireUnpatchedFieldsKept(t, before, after)
		node, err := repository.NewSyntheticSupportRepository(f.h.Database().Queries).GetNodeForContact(f.ctx, before.ID)
		require.NoError(t, err)
		require.Equal(t, renamed, node.CanonicalLabel)
		require.Equal(t, []service.ContactOverwrite{{Field: "full_name", Previous: before.FullName, Current: renamed}}, overwrites)
	})

	t.Run("a patch of both fields returns two overwrites", func(t *testing.T) {
		before := f.seed(t)
		renamed := f.h.Namespace() + " both"

		var overwrites []service.ContactOverwrite
		f.inTx(t, func(tx pgx.Tx) {
			var err error
			_, overwrites, err = svc.PatchContactTx(f.ctx, tx, before.ID, service.ContactPatch{FullName: &renamed, Cadence: ptr("annual")})
			require.NoError(t, err)
		})

		after := f.contact(t, before.ID)
		require.Equal(t, renamed, after.FullName)
		require.Equal(t, "annual", *after.Cadence)
		requireUnpatchedFieldsKept(t, before, after)

		require.Equal(t, []service.ContactOverwrite{
			{Field: "full_name", Previous: before.FullName, Current: renamed},
			{Field: "clock", Previous: service.ContactClockOf(before), Current: service.ContactClockOf(after)},
			{Field: "cadence", Previous: "monthly", Current: "annual"},
		}, overwrites)
	})

	t.Run("a patch setting cadence to its stored value returns no overwrite", func(t *testing.T) {
		before := f.seed(t)

		f.inTx(t, func(tx pgx.Tx) {
			_, overwrites, err := svc.PatchContactTx(f.ctx, tx, before.ID, service.ContactPatch{Cadence: ptr("monthly")})
			require.NoError(t, err)
			require.Empty(t, overwrites)
		})
	})

	t.Run("a name committed through UpdateContact before the patch is the previous value", func(t *testing.T) {
		// spec: MCP-027.previous-from-service
		before := f.seed(t)
		guiName := f.h.Namespace() + " from the GUI"
		_, err := svc.UpdateContact(f.ctx, before.ID, repository.UpdateContactRequest{
			FullName: guiName, Location: before.Location, Birthday: before.Birthday,
			HowMet: before.HowMet, Cadence: before.Cadence,
		})
		require.NoError(t, err)

		agentName := f.h.Namespace() + " from the agent"
		f.inTx(t, func(tx pgx.Tx) {
			_, overwrites, err := svc.PatchContactTx(f.ctx, tx, before.ID, service.ContactPatch{FullName: &agentName})
			require.NoError(t, err)
			require.Equal(t, []service.ContactOverwrite{{Field: "full_name", Previous: guiName, Current: agentName}}, overwrites)
		})
	})

	t.Run("an id naming no live contact returns UpdateContact's error", func(t *testing.T) {
		deleted := f.seed(t)
		require.NoError(t, f.h.SoftDeleteSeededContact(f.ctx, deleted.ID))

		_, wantErr := svc.UpdateContact(f.ctx, deleted.ID, repository.UpdateContactRequest{FullName: "x"})
		require.ErrorIs(t, wantErr, db.ErrNotFound)

		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		_, _, err = svc.PatchContactTx(f.ctx, tx, deleted.ID, service.ContactPatch{FullName: ptr("x")})
		require.ErrorIs(t, err, db.ErrNotFound)
	})
}

func mustDate(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse(time.DateOnly, s)
	require.NoError(t, err)
	return d
}
