//go:build integration_testdb

package mcpinteractions

import (
	"context"
	"testing"
	"time"

	"personal-crm/backend/internal/mcpagent"
	"personal-crm/backend/internal/mcpinteractions"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// fixture serves InteractionTools and AgentTools on a synthetic harness
// opened on the test's own database clone. Its tools log interactions
// through the harness's Log Interaction path.
type fixture struct {
	ctx context.Context
	h   *synthetic.Harness
	srv *mcptest.Server
	*mcptest.Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h := synthetic.NewHarnessForNamespace(t, ctx, "i"+uuid.NewString()[:8], factory.DefaultSeed)
	// A logged interaction enqueues cadence and follow-up jobs. Teardown stops
	// the harness's River client before it waits for them, so they finalize
	// first.
	t.Cleanup(func() { require.NoError(t, h.DrainGateB(ctx)) })
	tools := append(mcpinteractions.InteractionTools(mcpinteractions.InteractionToolDeps{
		Contacts: h.ContactService(), Content: mcptest.InteractionContentService(h), Log: h.ManualInteractionHandler(),
	}), mcpagent.AgentTools(repository.NewMCPRepository(h.Database()))...)
	srv := mcptest.New(t, h, tools)
	return &fixture{ctx: ctx, h: h, srv: srv, Client: srv.Agent(t, "crm:read", "crm:write", "calls:read").Client(t)}
}

// seed stores a contact built by the harness's generator.
func (f *fixture) seed(t *testing.T, opts ...factory.ContactOption) (*repository.Contact, factory.ContactSpec) {
	t.Helper()
	spec := f.h.Generator().Contact(opts...)
	c, err := f.h.SeedContact(f.ctx, spec)
	require.NoError(t, err)
	return c, spec
}

// interactions reads the contact's live interaction rows, newest first.
func (f *fixture) interactions(t *testing.T, contactID uuid.UUID) []repository.Interaction {
	t.Helper()
	rows, err := f.h.InteractionRepo().ListContactInteractions(f.ctx, contactID, 100, 0)
	require.NoError(t, err)
	return rows
}

// logArgs is log_interaction's arguments for the contact, with the given
// request id and extra fields.
func logArgs(contactID uuid.UUID, requestID, fields string) string {
	args := `{"intent":"record a call","request_id":"` + requestID + `","contact_id":"` + contactID.String() + `"`
	if fields != "" {
		args += "," + fields
	}
	return args + "}"
}

// gotInteraction is one list_interactions item as the agent receives it.
type gotInteraction struct {
	OccurredAt time.Time `json:"occurred_at"`
	Direction  string    `json:"direction"`
	Sources    []struct {
		Source      string `json:"source"`
		Description *struct {
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
		} `json:"description"`
	} `json:"sources"`
}

type interactionPage struct {
	Items      []gotInteraction `json:"items"`
	NextCursor string           `json:"next_cursor"`
}
