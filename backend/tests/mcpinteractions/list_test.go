//go:build integration_testdb

package mcpinteractions

import (
	"slices"
	"sort"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListInteractions observes list_interactions returning a contact's
// interactions newest first with time, direction and source, the description
// left out for every message channel and returned for every other source.
func TestListInteractions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c, spec := f.seed(t, factory.WithEmail(), factory.WithTelegram(), factory.WithPhone())
	gen := f.h.Generator()

	_, err := f.h.ReplayGmail(f.ctx, c.ID, gen.GmailMessage(spec, factory.MatchSeeded))
	require.NoError(t, err)
	_, err = f.h.ReplayTelegram(f.ctx, c.ID, gen.TelegramMessage(spec, factory.MatchSeeded))
	require.NoError(t, err)
	imsg, err := gen.IMessage(spec, factory.MatchSeeded, f.h.MacHostID())
	require.NoError(t, err)
	_, err = f.h.ReplayIMessage(f.ctx, c.ID, imsg)
	require.NoError(t, err)
	_, err = f.h.ReplayWhatsApp(f.ctx, c.ID, gen.WhatsAppMessage(spec, factory.MatchSeeded))
	require.NoError(t, err)
	_, err = f.h.ReplayGChat(f.ctx, c.ID, gen.GChatMessage(spec, factory.MatchSeeded))
	require.NoError(t, err)
	_, err = f.h.ReplayGCal(f.ctx, c.ID, gen.GCalEvent(spec, factory.MatchSeeded))
	require.NoError(t, err)
	// Every replayed row gets a description, so an omission is observable
	// whatever a source writes there.
	require.NoError(t, f.h.Database().Queries.TestSetContactInteractionDescriptions(f.ctx, db.TestSetContactInteractionDescriptionsParams{Prefix: "text recorded by ", ContactID: c.ID}))
	f.OK(t, "log_interaction", logArgs(c.ID, uuid.NewString(), `"direction":"outbound","occurred_at":"2026-01-02","description":"Called about the trip"`), &struct{}{})
	// A processed missed call without voicemail, newest of all: ingest records
	// no interaction for it, and the contact page lists it apart.
	phones := repository.NewPhoneCallRepository(f.h.Database().Queries)
	answered := false
	missedAt := accelerated.GetCurrentTime().UTC().Truncate(time.Second)
	missed, err := phones.UpsertCall(f.ctx, repository.UpsertPhoneCallParams{
		CallUniqueID: "missed-" + uuid.NewString(), PeerHandle: "synthetic-peer", PeerNormalized: "synthetic-peer",
		Service: repository.PhoneCallServiceVoice, Direction: repository.PhoneCallDirectionInbound, Answered: &answered,
		StartedAt: missedAt, MatchedContactID: &c.ID,
	})
	require.NoError(t, err)
	require.NoError(t, phones.MarkProcessed(f.ctx, repository.MarkProcessedParams{ID: missed.ID}))

	var all interactionPage
	f.OK(t, "list_interactions", `{"intent":"prepare for a call","limit":25,"contact_id":"`+c.ID.String()+`"}`, &all)
	require.Empty(t, all.NextCursor)

	t.Run("newest first with time, direction and source", func(t *testing.T) {
		// spec: MCP-012.metadata
		// TODO: cite MCP-031 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		require.Len(t, all.Items, 7)
		assert.True(t, sort.SliceIsSorted(all.Items, func(i, j int) bool { return all.Items[i].OccurredAt.After(all.Items[j].OccurredAt) }))
		var sources []string
		for _, item := range all.Items {
			assert.False(t, item.OccurredAt.IsZero())
			assert.NotEmpty(t, item.Direction)
			for _, s := range item.Sources {
				sources = append(sources, s.Source)
			}
		}
		assert.ElementsMatch(t, []string{
			repository.InteractionSourceEmail, repository.InteractionSourceTelegram, repository.InteractionSourceMessages,
			repository.InteractionSourceWhatsApp, repository.InteractionSourceGChat, repository.InteractionSourceGCal,
			repository.InteractionSourceManual,
		}, sources)
	})

	t.Run("each message channel's description is left out; manual and calendar descriptions are returned", func(t *testing.T) {
		// spec: MCP-012.message-channel-description-omitted
		described := map[string]string{}
		for _, item := range all.Items {
			for _, s := range item.Sources {
				if s.Description != nil {
					described[s.Source] = s.Description.Text
				}
			}
		}
		assert.Equal(t, map[string]string{
			repository.InteractionSourceGCal:   "text recorded by gcal",
			repository.InteractionSourceManual: "Called about the trip",
		}, described)
	})

	t.Run("a missed call without voicemail is not listed; the contact page still lists it", func(t *testing.T) {
		// spec: MCP-012.metadata
		for _, item := range all.Items {
			for _, s := range item.Sources {
				assert.NotEqual(t, repository.InteractionSourcePhoneCalls, s.Source)
			}
		}
		timeline, err := mcptest.InteractionContentService(f.h).ListTimeline(f.ctx, repository.InteractionListFilterParams{ContactID: c.ID, Limit: 25})
		require.NoError(t, err)
		require.NotEmpty(t, timeline.Items)
		assert.Equal(t, service.TimelineIdentity{Kind: service.TimelineKindMissedCall, ID: missed.ID}, timeline.Items[0].Identity)
		assert.Len(t, timeline.Items, len(all.Items)+1)
	})

	t.Run("a second page", func(t *testing.T) {
		// TODO: cite MCP-008 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		page := func(cursor string) interactionPage {
			args := `{"intent":"prepare for a call","limit":3,"contact_id":"` + c.ID.String() + `"`
			if cursor != "" {
				args += `,"cursor":"` + cursor + `"`
			}
			var p interactionPage
			f.OK(t, "list_interactions", args+"}", &p)
			return p
		}
		first := page("")
		require.Len(t, first.Items, 3)
		require.NotEmpty(t, first.NextCursor)
		second := page(first.NextCursor)
		require.Len(t, second.Items, 3)
		require.NotEmpty(t, second.NextCursor)
		third := page(second.NextCursor)
		assert.Empty(t, third.NextCursor)
		assert.Equal(t, all.Items, slices.Concat(first.Items, second.Items, third.Items))
	})

	t.Run("a soft-deleted contact", func(t *testing.T) {
		gone, _ := f.seed(t)
		require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, gone.ID))
		text := f.Refused(t, "list_interactions", `{"intent":"prepare for a call","contact_id":"`+gone.ID.String()+`"}`)
		assert.Contains(t, text, "search_contacts")
	})
}
