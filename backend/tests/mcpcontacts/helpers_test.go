//go:build integration_testdb

package mcpcontacts

import (
	"context"
	"testing"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/mcpagent"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// fixture serves ContactTools and AgentTools on a synthetic harness opened on
// the test's own database clone, with an agent that may read, write and read
// the call log.
type fixture struct {
	ctx        context.Context
	h          *synthetic.Harness
	srv        *mcptest.Server
	methods    *service.ContactMethodService
	households *service.HouseholdService
	*mcptest.Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h := synthetic.NewHarnessForNamespace(t, ctx, "c"+uuid.NewString()[:8], factory.DefaultSeed)
	f := &fixture{
		ctx:        ctx,
		h:          h,
		methods:    mcptest.ContactMethodService(t, h),
		households: service.NewHouseholdService(h.Database(), h.ContactService(), accelerated.GetCurrentTime),
	}
	tools := mcpcontacts.ContactTools(mcpcontacts.ContactToolDeps{
		Contacts: h.ContactService(), Methods: f.methods, Households: f.households,
	})
	tools = append(tools, mcpagent.AgentTools(repository.NewMCPRepository(h.Database()))...)
	f.srv = mcptest.New(t, h, tools)
	f.Client = f.srv.Agent(t, "crm:read", "crm:write", "calls:read").Client(t)
	return f
}

// seed stores a contact built by the harness's generator.
func (f *fixture) seed(t *testing.T, opts ...factory.ContactOption) *repository.Contact {
	t.Helper()
	c, err := f.h.SeedContact(f.ctx, f.h.Generator().Contact(opts...))
	require.NoError(t, err)
	return c
}

// stored reads a contact as the GUI reads it, methods included.
func (f *fixture) stored(t *testing.T, id uuid.UUID) *repository.Contact {
	t.Helper()
	c, err := f.h.ContactService().GetContact(f.ctx, id)
	require.NoError(t, err)
	return c
}

// requestID returns a request id no other call of the test uses.
func requestID() string { return uuid.NewString() }

// marker returns a word no other contact's name or method holds, so a search
// for it finds only the contacts a test gives it.
func marker() string { return "mk" + uuid.NewString()[:8] }
