//go:build integration_testdb

package mcphouseholds

import (
	"context"
	"testing"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// fixture serves the registry mcpserver.Tools assembles on a synthetic
// harness opened on the test's own database clone, with an agent that may
// read, write and read the call log. gui is the household service the GUI's
// routes call.
type fixture struct {
	ctx context.Context
	h   *synthetic.Harness
	gui *service.HouseholdService
	*mcptest.Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h := synthetic.NewHarnessForNamespace(t, ctx, "h"+uuid.NewString()[:8], factory.DefaultSeed)
	deps := mcptest.ToolDeps(t, h, repository.NewMCPRepository(h.Database()))
	srv := mcptest.New(t, h, mcpserver.Tools(deps))
	return &fixture{ctx: ctx, h: h, gui: deps.Contacts.Households, Client: srv.Agent(t, "crm:read", "crm:write", "calls:read").Client(t)}
}

// seed stores a contact built by the harness's generator.
func (f *fixture) seed(t *testing.T, opts ...factory.ContactOption) *repository.Contact {
	t.Helper()
	c, err := f.h.SeedContact(f.ctx, f.h.Generator().Contact(opts...))
	require.NoError(t, err)
	return c
}

// household creates a household as the GUI's household editor does.
func (f *fixture) household(t *testing.T, envelopeName string, address service.Address, members ...uuid.UUID) uuid.UUID {
	t.Helper()
	d, err := f.gui.CreateHousehold(f.ctx, service.HouseholdInput{EnvelopeName: envelopeName, Address: address, ContactIDs: members})
	require.NoError(t, err)
	return d.ID
}

// stored reads a household as the GUI's editor reads it.
func (f *fixture) stored(t *testing.T, id uuid.UUID) *service.HouseholdDetail {
	t.Helper()
	d, err := f.gui.GetHousehold(f.ctx, id)
	require.NoError(t, err)
	return d
}

// memberIDs are a household's live members' ids.
func memberIDs(d *service.HouseholdDetail) []uuid.UUID {
	ids := make([]uuid.UUID, len(d.Members))
	for i, m := range d.Members {
		ids[i] = m.ContactID
	}
	return ids
}

// householdOf reads the household a contact belongs to, nil when none.
func (f *fixture) householdOf(t *testing.T, contactID uuid.UUID) *service.HouseholdDetail {
	t.Helper()
	ch, err := f.gui.GetContactHousehold(f.ctx, contactID)
	require.NoError(t, err)
	return ch.Household
}

// untouched is what a household or card write leaves alone on a contact:
// its Location, its cadence fields and its interactions.
type untouched struct {
	location     *string
	cadence      repository.ContactCadenceFields
	interactions int
}

func (f *fixture) untouched(t *testing.T, contactID uuid.UUID) untouched {
	t.Helper()
	c, err := f.h.ContactService().GetContact(f.ctx, contactID)
	require.NoError(t, err)
	rows, err := f.h.InteractionRepo().ListContactInteractions(f.ctx, contactID, 100, 0)
	require.NoError(t, err)
	return untouched{location: c.Location, cadence: repository.ContactCadenceFieldsFromContact(c), interactions: len(rows)}
}

// thisYear is the year the household service treats as current.
func thisYear() int { return accelerated.GetCurrentTime().Year() }

// write calls a write tool with a new request id and the given fields,
// requires success, and returns the call's record.
func (f *fixture) write(t *testing.T, tool, fields string, out any) mcptest.Call {
	t.Helper()
	f.OK(t, tool, `{"intent":"keep households current","request_id":"`+uuid.NewString()+`",`+fields+`}`, out)
	call := f.LastCall(t)
	require.Equal(t, tool, call.Tool)
	require.Equal(t, "ok", call.Outcome)
	return call
}

// refusedWrite calls a write tool with a new request id and the given
// fields and requires a tool error, whose text it returns.
func (f *fixture) refusedWrite(t *testing.T, tool, fields string) string {
	t.Helper()
	return f.Refused(t, tool, `{"intent":"keep households current","request_id":"`+uuid.NewString()+`",`+fields+`}`)
}

func ptr[T any](v T) *T { return &v }
