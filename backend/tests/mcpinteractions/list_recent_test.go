//go:build integration_testdb

package mcpinteractions

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type gotRecentInteraction struct {
	OccurredAt   time.Time `json:"occurred_at"`
	Direction    string    `json:"direction"`
	Participants []struct {
		ContactID uuid.UUID `json:"contact_id"`
		FullName  struct {
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
		} `json:"full_name"`
	} `json:"participants"`
	Sources []struct {
		Source      string `json:"source"`
		Description *struct {
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
		} `json:"description"`
	} `json:"sources"`
}

type recentInteractionPage struct {
	Items      []gotRecentInteraction `json:"items"`
	NextCursor string                 `json:"next_cursor"`
}

// TestListRecentInteractions observes list_recent_interactions returning
// interactions across all live contacts newest first, excluding missed calls
// and soft-deleted contacts, filtering by type and contact_id, paginating
// cleanly, and omitting descriptions and message previews for every message
// channel while keeping non-message descriptions.
func TestListRecentInteractions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c1, spec1 := f.seed(t, factory.WithEmail(), factory.WithTelegram(), factory.WithPhone())
	c2, spec2 := f.seed(t, factory.WithEmail(), factory.WithPhone())
	deleted, _ := f.seed(t)
	gen := f.h.Generator()

	// Replay every message channel + calendar event for c1.
	gmailMsg := gen.GmailMessage(spec1, factory.MatchSeeded)
	_, err := f.h.ReplayGmail(f.ctx, c1.ID, gmailMsg)
	require.NoError(t, err)

	tgMsg := gen.TelegramMessage(spec1, factory.MatchSeeded)
	_, err = f.h.ReplayTelegram(f.ctx, c1.ID, tgMsg)
	require.NoError(t, err)

	imsg, err := gen.IMessage(spec1, factory.MatchSeeded, f.h.MacHostID())
	require.NoError(t, err)
	_, err = f.h.ReplayIMessage(f.ctx, c1.ID, imsg)
	require.NoError(t, err)

	waMsg := gen.WhatsAppMessage(spec1, factory.MatchSeeded)
	_, err = f.h.ReplayWhatsApp(f.ctx, c1.ID, waMsg)
	require.NoError(t, err)

	gchatMsg := gen.GChatMessage(spec1, factory.MatchSeeded)
	_, err = f.h.ReplayGChat(f.ctx, c1.ID, gchatMsg)
	require.NoError(t, err)

	_, err = f.h.ReplayGCal(f.ctx, c1.ID, gen.GCalEvent(spec1, factory.MatchSeeded))
	require.NoError(t, err)

	// Give every replayed row for c1 a description so omission on message channels is observable.
	require.NoError(t, f.h.Database().Queries.TestSetContactInteractionDescriptions(f.ctx, db.TestSetContactInteractionDescriptionsParams{
		Prefix: "text recorded by ", ContactID: c1.ID,
	}))

	// Log a manual interaction for c1 and a long manual interaction for c2.
	f.OK(t, "log_interaction", logArgs(c1.ID, uuid.NewString(), `"direction":"outbound","occurred_at":"2026-01-02","description":"Met for coffee"`), &struct{}{})
	longDesc := strings.Repeat("a", 2500)
	f.OK(t, "log_interaction", logArgs(c2.ID, uuid.NewString(), `"direction":"mutual","occurred_at":"2026-01-03","description":"`+longDesc+`"`), &struct{}{})
	_, err = f.h.ReplayGCal(f.ctx, c2.ID, gen.GCalEvent(spec2, factory.MatchSeeded))
	require.NoError(t, err)

	// Log an interaction for deleted contact, then soft-delete it.
	f.OK(t, "log_interaction", logArgs(deleted.ID, uuid.NewString(), `"direction":"mutual","occurred_at":"2026-01-04","description":"Should vanish"`), &struct{}{})
	require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, deleted.ID))

	// A processed missed call without voicemail for c1: must be excluded.
	phones := repository.NewPhoneCallRepository(f.h.Database().Queries)
	answered := false
	missedAt := accelerated.GetCurrentTime().UTC().Truncate(time.Second)
	missed, err := phones.UpsertCall(f.ctx, repository.UpsertPhoneCallParams{
		CallUniqueID: "missed-" + uuid.NewString(), PeerHandle: "synthetic-peer", PeerNormalized: "synthetic-peer",
		Service: repository.PhoneCallServiceVoice, Direction: repository.PhoneCallDirectionInbound, Answered: &answered,
		StartedAt: missedAt, MatchedContactID: &c1.ID,
	})
	require.NoError(t, err)
	require.NoError(t, phones.MarkProcessed(f.ctx, repository.MarkProcessedParams{ID: missed.ID}))

	// Read all recent interactions.
	raw, isErr := f.Call(t, "list_recent_interactions", `{"intent":"review recent activity","limit":25}`)
	require.False(t, isErr, raw)
	var all recentInteractionPage
	require.NoError(t, json.Unmarshal([]byte(raw), &all))
	require.Empty(t, all.NextCursor)

	t.Run("newest first across live contacts, excluding missed calls and deleted contacts", func(t *testing.T) {
		// spec: MCP-058.cross-contact-newest-first, MCP-031
		// 7 interactions for c1 + 2 for c2 = 9 total.
		require.Len(t, all.Items, 9)
		assert.True(t, sort.SliceIsSorted(all.Items, func(i, j int) bool {
			return all.Items[i].OccurredAt.After(all.Items[j].OccurredAt)
		}))
		seenContacts := map[uuid.UUID]bool{}
		for _, item := range all.Items {
			assert.False(t, item.OccurredAt.IsZero())
			assert.NotEmpty(t, item.Direction)
			require.NotEmpty(t, item.Participants)
			for _, p := range item.Participants {
				assert.NotEqual(t, deleted.ID, p.ContactID, "soft-deleted contact must not appear")
				assert.NotEmpty(t, p.FullName.Text)
				seenContacts[p.ContactID] = true
			}
			for _, s := range item.Sources {
				assert.NotEqual(t, repository.InteractionSourcePhoneCalls, s.Source, "missed call must not appear")
			}
		}
		assert.True(t, seenContacts[c1.ID])
		assert.True(t, seenContacts[c2.ID])
	})

	t.Run("message-channel descriptions and previews omitted; non-message descriptions kept and truncated", func(t *testing.T) {
		// spec: MCP-058.no-message-content, MCP-012.message-channel-description-omitted, MCP-008
		assert.NotContains(t, raw, `"preview"`)
		// None of the message channel descriptions or raw bodies appear in the response.
		for _, forbidden := range []string{
			"text recorded by telegram",
			"text recorded by messages",
			"text recorded by whatsapp",
			"text recorded by email",
			"text recorded by gchat",
		} {
			assert.NotContains(t, raw, forbidden)
		}
		if tgMsg.Text != "" {
			assert.NotContains(t, raw, tgMsg.Text)
		}
		if waMsg.Body != "" {
			assert.NotContains(t, raw, waMsg.Body)
		}
		if gchatMsg.Message != nil && gchatMsg.Message.Text != "" {
			assert.NotContains(t, raw, gchatMsg.Message.Text)
		}

		// Non-message sources keep descriptions, and long descriptions truncate at 2,000 chars.
		var sawCoffee, sawGCal, sawTruncated bool
		for _, item := range all.Items {
			for _, s := range item.Sources {
				if s.Description == nil {
					continue
				}
				assert.NotContains(t, []string{
					repository.InteractionSourceTelegram,
					repository.InteractionSourceMessages,
					repository.InteractionSourceWhatsApp,
					repository.InteractionSourceEmail,
					repository.InteractionSourceGChat,
				}, s.Source)
				if s.Source == repository.InteractionSourceManual && s.Description.Text == "Met for coffee" {
					sawCoffee = true
				}
				if s.Source == repository.InteractionSourceGCal && s.Description.Text == "text recorded by gcal" {
					sawGCal = true
				}
				if s.Source == repository.InteractionSourceManual && s.Description.Truncated {
					assert.Len(t, s.Description.Text, 2000)
					sawTruncated = true
				}
			}
		}
		assert.True(t, sawCoffee, "manual description kept")
		assert.True(t, sawGCal, "gcal description kept")
		assert.True(t, sawTruncated, "long non-message description truncated per MCP-008")
	})

	t.Run("type and contact_id filters and refusals", func(t *testing.T) {
		// spec: MCP-058.filters-type-and-contact
		var emails recentInteractionPage
		f.OK(t, "list_recent_interactions", `{"intent":"review emails","type":"email","limit":25}`, &emails)
		require.Len(t, emails.Items, 1)
		assert.Equal(t, repository.InteractionSourceEmail, emails.Items[0].Sources[0].Source)

		var events recentInteractionPage
		f.OK(t, "list_recent_interactions", `{"intent":"review events","type":"event","limit":25}`, &events)
		require.Len(t, events.Items, 2)

		var c2Only recentInteractionPage
		f.OK(t, "list_recent_interactions", `{"intent":"review contact","contact_id":"`+c2.ID.String()+`","limit":25}`, &c2Only)
		require.Len(t, c2Only.Items, 2)
		for _, item := range c2Only.Items {
			assert.Equal(t, c2.ID, item.Participants[0].ContactID)
		}

		// Unknown type refused as tool error.
		msg := f.Refused(t, "list_recent_interactions", `{"intent":"review","type":"pigeon"}`)
		assert.Contains(t, msg, "message")

		// Deleted or unknown contact_id refused with contact_not_found.
		msg = f.Refused(t, "list_recent_interactions", `{"intent":"review","contact_id":"`+deleted.ID.String()+`"}`)
		assert.Contains(t, msg, "search_contacts")
		msg = f.Refused(t, "list_recent_interactions", `{"intent":"review","contact_id":"`+uuid.NewString()+`"}`)
		assert.Contains(t, msg, "search_contacts")
	})

	t.Run("pagination across pages with no total count", func(t *testing.T) {
		// spec: MCP-008
		assert.NotContains(t, raw, `"total"`)
		var paged []gotRecentInteraction
		cursor := ""
		for {
			args := `{"intent":"review recent","limit":4`
			if cursor != "" {
				args += `,"cursor":"` + cursor + `"`
			}
			var p recentInteractionPage
			f.OK(t, "list_recent_interactions", args+"}", &p)
			assert.LessOrEqual(t, len(p.Items), 4)
			paged = append(paged, p.Items...)
			if cursor = p.NextCursor; cursor == "" {
				break
			}
		}
		assert.Equal(t, all.Items, paged)
		assert.True(t, slices.EqualFunc(all.Items, paged, func(a, b gotRecentInteraction) bool {
			return a.OccurredAt.Equal(b.OccurredAt) && a.Direction == b.Direction
		}))
	})
}
