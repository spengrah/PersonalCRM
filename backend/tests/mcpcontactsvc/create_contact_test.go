//go:build integration_testdb

package mcpcontactsvc

import (
	"context"
	"testing"

	"personal-crm/backend/internal/config"
	"personal-crm/backend/internal/consumer"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/events"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"
)

// emailRematchHandler stands in for a provider's rematch handler, so a new
// email method is eligible for a rematch and its creation publishes one.
type emailRematchHandler struct{}

func (emailRematchHandler) IdentifierType() string { return "email" }
func (emailRematchHandler) Rematch(context.Context, uuid.UUID, string) (int, error) {
	return 0, nil
}

// rematchingContactService is the production contact service wired with an
// event bus and a rematch registry, which the replay harness's contact service
// lacks. Its river client only inserts jobs.
func rematchingContactService(t *testing.T, database *db.Database) *service.ContactService {
	t.Helper()
	client, err := river.NewClient(riverpgxv5.New(database.Pool), &river.Config{})
	require.NoError(t, err)
	bus := events.NewBus(database.Pool, client, repository.NewEventRepository(database.Queries))

	rematch := service.NewRematchService()
	rematch.Register(emailRematchHandler{})

	contactRepo := repository.NewContactRepository(database.Queries)
	nodeRepo := repository.NewNodeRepository(database.Queries)
	assertionRepo := repository.NewAssertionRepository(database.Queries)
	return service.NewContactService(
		database, contactRepo, repository.NewContactMethodRepository(database.Queries),
		repository.NewInteractionRepository(database.Queries), repository.NewContactTaskRepository(database.Queries),
		bus, rematch,
		consumer.NewCadenceUpdater(repository.NewEventConsumerClaimRepository(database.Queries), contactRepo, database.Queries,
			consumer.CadenceModeCutover, false, config.TestConfig().Watchdog),
		service.NewAssertService(database.Pool, nodeRepo, repository.NewEntityRepository(database.Queries),
			repository.NewPredicateRepository(database.Queries), assertionRepo, bus),
		consumer.NewKnowledgeCacheUpdater(assertionRepo, nodeRepo, contactRepo),
		nil,
	)
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// creationRows counts the contact, its methods, and the rematch event and job
// a creation wrote.
func creationRows(t *testing.T, ctx context.Context, q queryRower, contactID, jobID uuid.UUID) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for name, query := range map[string]struct {
		sql string
		arg uuid.UUID
	}{
		"contact": {`SELECT count(*) FROM contact WHERE id = $1`, contactID},
		"method":  {`SELECT count(*) FROM contact_method WHERE contact_id = $1`, contactID},
		"event":   {`SELECT count(*) FROM event WHERE source_id = $1::text`, jobID},
		"job":     {`SELECT count(*) FROM river_job WHERE args->>'rematch_job_id' = $1::text`, jobID},
	} {
		var n int
		require.NoError(t, q.QueryRow(ctx, query.sql, query.arg).Scan(&n))
		counts[name] = n
	}
	return counts
}

func TestCreateContactTx(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	svc := rematchingContactService(t, f.h.Database())

	t.Run("the caller rolls back after CreateContactTx with methods: no contact, method, event or job remains", func(t *testing.T) {
		spec := f.h.Generator().Contact(factory.WithEmail())

		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		contact, jobID, err := svc.CreateContactTx(f.ctx, tx, repository.CreateContactRequest{FullName: spec.FullName},
			[]service.ContactMethodInput{{Type: "email", Value: spec.Email, IsPrimary: true}})
		require.NoError(t, err)
		require.NotEqual(t, uuid.Nil, jobID)
		require.Equal(t, map[string]int{"contact": 1, "method": 1, "event": 1, "job": 1},
			creationRows(t, f.ctx, tx, contact.ID, jobID), "the creation writes each row in the caller's transaction")

		require.NoError(t, tx.Rollback(f.ctx))
		require.Equal(t, map[string]int{"contact": 0, "method": 0, "event": 0, "job": 0},
			creationRows(t, f.ctx, f.h.Database().Pool, contact.ID, jobID))
	})
}
