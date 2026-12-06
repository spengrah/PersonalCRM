package tests

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/config"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	tgpkg "personal-crm/backend/internal/telegram"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// peerIdentityStack is the Telegram ingest, matching and aggregation stack the
// manager builds, wired against a rematch test environment's database and bus.
type peerIdentityStack struct {
	env               *rematchTestEnv
	messageRepo       *repository.TelegramMessageRepository
	chatConfigRepo    *repository.TelegramChatConfigRepository
	syncRepo          *repository.SyncRepository
	peerMatcher       *tgpkg.PeerMatcher
	aggregationEngine *tgpkg.AggregationEngine
}

const peerIdentitySelfUserID int64 = 111111

func newPeerIdentityStack(t *testing.T) *peerIdentityStack {
	t.Helper()
	env := setupRematchEnv(t)
	cfg := config.TestConfig()
	messageRepo := repository.NewTelegramMessageRepository(env.database.Queries)
	identityService := service.NewIdentityService(repository.NewIdentityRepository(env.database.Queries))
	peerMatcher := tgpkg.NewPeerMatcher(identityService, messageRepo, env.externalRepo, env.enrichmentSvc, cfg.Telegram.DiscoveryMinMessages)
	aggregationEngine := tgpkg.NewAggregationEngine(
		cfg.Telegram.BurstWindowHours, cfg.Telegram.ReplyBridgeHours,
		messageRepo, env.interactionRepo,
		env.contactSvc, env.contactSvc,
		env.bus,
		nil, // pool: non-tx publish fallback (test mode)
		nil, // enqueuer: stale-claim recovery disabled
	)
	return &peerIdentityStack{
		env:               env,
		messageRepo:       messageRepo,
		chatConfigRepo:    repository.NewTelegramChatConfigRepository(env.database.Queries),
		syncRepo:          repository.NewSyncRepository(env.database.Queries),
		peerMatcher:       peerMatcher,
		aggregationEngine: aggregationEngine,
	}
}

// markAllChatsBackfilled leaves the database with chat configs that are all
// backfill-complete, as on a reconnect after the first one.
func (s *peerIdentityStack) markAllChatsBackfilled(t *testing.T) {
	t.Helper()
	const groupChatID int64 = 7_300_009_999
	_, err := s.chatConfigRepo.UpsertConfig(s.env.ctx, repository.UpsertTelegramChatConfigParams{
		TelegramChatID: groupChatID,
		ChatType:       "group",
		Status:         "auto",
	})
	require.NoError(t, err)
	require.NoError(t, s.chatConfigRepo.UpdateBackfillComplete(s.env.ctx, groupChatID))
	pending, err := s.chatConfigRepo.ListForBackfill(s.env.ctx)
	require.NoError(t, err)
	require.Empty(t, pending, "every chat config is backfill-complete")
}

// dialogsInvoker fakes the Telegram API for the connect-time sequence: it
// serves one page of private dialogs, one per user, each with its last
// message, and records the user of each history request. A history request
// gets an empty page; any other request fails.
type dialogsInvoker struct {
	users        []*tg.User
	lastMessages []*tg.Message

	mu           sync.Mutex
	historyPeers []int64
}

func (f *dialogsInvoker) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	switch req := input.(type) {
	case *tg.MessagesGetDialogsRequest:
		page := &tg.MessagesDialogs{Chats: []tg.ChatClass{}}
		for i, u := range f.users {
			page.Dialogs = append(page.Dialogs, &tg.Dialog{Peer: &tg.PeerUser{UserID: u.ID}, TopMessage: f.lastMessages[i].ID})
			page.Messages = append(page.Messages, f.lastMessages[i])
			page.Users = append(page.Users, u)
		}
		output.(*tg.MessagesDialogsBox).Dialogs = page
		return nil
	case *tg.MessagesGetHistoryRequest:
		f.mu.Lock()
		if peer, ok := req.Peer.(*tg.InputPeerUser); ok {
			f.historyPeers = append(f.historyPeers, peer.UserID)
		} else {
			f.historyPeers = append(f.historyPeers, 0)
		}
		f.mu.Unlock()
		output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
			Messages: []tg.MessageClass{},
			Users:    []tg.UserClass{},
			Chats:    []tg.ChatClass{},
		}
		return nil
	default:
		return fmt.Errorf("fake telegram api: unsupported request %T", input)
	}
}

// backfillHorizon is the backfill-since date the connect-time sequence runs
// with: 30 days before today.
func backfillHorizon() time.Time {
	now := accelerated.GetCurrentTime()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -30)
}

// connect runs the connect-time sequence the manager runs, with a dialog list
// holding one private dialog with each user in outOfWindow, whose last message
// predates the backfill horizon, and one with each user in inWindow, whose
// last message is a day old. It returns the user of each history request the
// sequence made.
func (s *peerIdentityStack) connect(t *testing.T, outOfWindow []*tg.User, inWindow []*tg.User) []int64 {
	t.Helper()
	return s.connectWith(t, backfillHorizon().Format("2006-01-02"), outOfWindow, inWindow)
}

// connectWith runs connect with backfillSince as the configured backfill-since
// date.
func (s *peerIdentityStack) connectWith(t *testing.T, backfillSince string, outOfWindow []*tg.User, inWindow []*tg.User) []int64 {
	t.Helper()
	horizon := backfillHorizon()
	invoker := &dialogsInvoker{}
	add := func(u *tg.User, lastAt time.Time) {
		invoker.users = append(invoker.users, u)
		invoker.lastMessages = append(invoker.lastMessages, &tg.Message{
			ID:      len(invoker.users),
			Date:    int(lastAt.Unix()),
			PeerID:  &tg.PeerUser{UserID: u.ID},
			Message: "last",
		})
	}
	for _, u := range outOfWindow {
		add(u, horizon.AddDate(0, -2, 0))
	}
	for _, u := range inWindow {
		add(u, accelerated.GetCurrentTime().AddDate(0, 0, -1))
	}
	backfiller := tgpkg.NewBackfiller(tg.NewClient(invoker), s.messageRepo, s.chatConfigRepo, s.syncRepo, nil,
		peerIdentitySelfUserID, 10, backfillSince, nil)
	tgpkg.SyncOnConnect(s.env.ctx, backfiller, s.peerMatcher, s.aggregationEngine)
	invoker.mu.Lock()
	defer invoker.mu.Unlock()
	return invoker.historyPeers
}

// storeSparseMessages stores messages from peerUserID that carry no peer
// identifiers, as live compact updates were stored before the peer's identity
// was known.
func (s *peerIdentityStack) storeSparseMessages(t *testing.T, peerUserID int64, ids ...int32) {
	t.Helper()
	now := accelerated.GetCurrentTime().Truncate(time.Second)
	text := "live"
	for i, id := range ids {
		_, err := s.messageRepo.UpsertMessage(s.env.ctx, repository.UpsertTelegramMessageParams{
			TelegramMessageID: id,
			TelegramChatID:    peerUserID,
			ChatType:          "private",
			MessageText:       &text,
			MessageType:       "text",
			SentAt:            now.Add(-time.Duration(len(ids)-i) * time.Hour),
			IsOutgoing:        i%2 == 0,
			PeerUserID:        ptrInt64(peerUserID),
		})
		require.NoError(t, err)
	}
}

// holdPeerIdentity puts identity in the peer-identity table as an
// authoritative identity, as dialog discovery records it.
func (s *peerIdentityStack) holdPeerIdentity(t *testing.T, identity repository.PeerIdentity) {
	t.Helper()
	identity.Resolved = true
	require.NoError(t, s.messageRepo.UpsertPeerIdentity(s.env.ctx, identity))
}

// newHandler builds the live-update handler the manager builds.
func (s *peerIdentityStack) newHandler() *tgpkg.MessageHandler {
	return tgpkg.NewMessageHandler(s.messageRepo, s.chatConfigRepo, s.syncRepo, nil,
		peerIdentitySelfUserID, 10, s.peerMatcher, s.aggregationEngine)
}

// compact handles a live private message from peerUserID that carries no
// user entity, and returns it as stored.
func (s *peerIdentityStack) compact(t *testing.T, h *tgpkg.MessageHandler, peerUserID int64, id int) *repository.TelegramMessage {
	t.Helper()
	msg := makePrivateMessage(peerUserID, id, accelerated.GetCurrentTime(), "live")
	require.NoError(t, h.HandleNewMessage(s.env.ctx, tg.Entities{Users: map[int64]*tg.User{}}, &tg.UpdateNewMessage{Message: msg}))
	m, err := s.messageRepo.GetMessage(s.env.ctx, peerUserID, int32(id))
	require.NoError(t, err)
	return m
}

// groupMessage handles a live message in a small tracked group from
// peerUserID, whose sender comes as user, and returns it as stored.
func (s *peerIdentityStack) groupMessage(t *testing.T, h *tgpkg.MessageHandler, groupChatID int64, user *tg.User, id int) *repository.TelegramMessage {
	t.Helper()
	msg := &tg.Message{
		ID:      id,
		Date:    int(accelerated.GetCurrentTime().Unix()),
		PeerID:  &tg.PeerChat{ChatID: groupChatID},
		FromID:  &tg.PeerUser{UserID: user.ID},
		Message: "group",
	}
	msg.SetFlags()
	require.NoError(t, h.HandleNewMessage(s.env.ctx, tg.Entities{
		Users: map[int64]*tg.User{user.ID: user},
		Chats: map[int64]*tg.Chat{groupChatID: {ID: groupChatID, Title: "Group", ParticipantsCount: 3}},
	}, &tg.UpdateNewMessage{Message: msg}))
	m, err := s.messageRepo.GetMessage(s.env.ctx, groupChatID, int32(id))
	require.NoError(t, err)
	return m
}

// addTelegramMethod gives contactID the Telegram handle through the
// contact-methods operations service.
func (s *peerIdentityStack) addTelegramMethod(t *testing.T, contactID uuid.UUID, handle string) {
	t.Helper()
	methodSvc := service.NewContactMethodService(s.env.database, s.env.bus, s.env.rematchSvc)
	_, err := methodSvc.ApplyOperations(s.env.ctx, contactID, []service.ContactMethodOperation{
		{Op: service.MethodOpAdd, Type: "telegram", Value: handle},
	})
	require.NoError(t, err)
}

// matchedContact returns the contact a stored message is attributed to.
func (s *peerIdentityStack) matchedContact(t *testing.T, peerUserID int64, id int32) *uuid.UUID {
	t.Helper()
	m, err := s.messageRepo.GetMessage(s.env.ctx, peerUserID, id)
	require.NoError(t, err)
	return m.MatchedContactID
}

// telegramInteractions counts the contact's Telegram interactions, the rows
// GET /api/v1/contacts/:id/interactions returns.
func (s *peerIdentityStack) telegramInteractions(t *testing.T, contactID uuid.UUID) int {
	t.Helper()
	rows, err := s.env.interactionRepo.ListContactInteractions(s.env.ctx, contactID, 100, 0)
	require.NoError(t, err)
	n := 0
	for _, r := range rows {
		if r.Source == repository.InteractionSourceTelegram {
			n++
		}
	}
	return n
}

// assertAggregated asserts that each stored message is attributed to
// contactID and, once the asynchronous aggregation settles, belongs to one of
// the contact's Telegram interactions.
func (s *peerIdentityStack) assertAggregated(t *testing.T, contactID uuid.UUID, peerUserID int64, ids ...int32) {
	t.Helper()
	for _, id := range ids {
		got := s.matchedContact(t, peerUserID, id)
		if assert.NotNil(t, got, "stored message %d is attributed to the contact", id) {
			assert.Equal(t, contactID, *got, "stored message %d is attributed to the contact", id)
		}
	}
	deadline := accelerated.GetCurrentTime().Add(10 * time.Second)
	for {
		pending := 0
		for _, id := range ids {
			m, err := s.messageRepo.GetMessage(s.env.ctx, peerUserID, id)
			require.NoError(t, err)
			if m.InteractionID == nil {
				pending++
			}
		}
		if pending == 0 || !accelerated.GetCurrentTime().Before(deadline) {
			assert.Zero(t, pending, "every stored message belongs to an interaction")
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	assert.Positive(t, s.telegramInteractions(t, contactID), "the contact has a Telegram interaction for the stored messages")
}

// On a reconnect where every chat config is already backfill-complete, the
// connect-time sequence fetches no history, yet the reconcile matches messages
// stored with no peer identifiers through the identity the dialog list carried
// for their peer, in or out of the backfill window.
func TestTelegram_StartupReconcileMatchesStoredSparsePeer(t *testing.T) {
	t.Parallel()

	t.Run("contacts holding the dialog-list usernames get the messages", func(t *testing.T) {
		// spec: TGM-031.dialog-list-username-recorded, TGM-031.dialog-identity-recorded-without-history
		// spec: TGM-031.history-backfill-gated, TGM-032.stored-sparse-messages-matched
		t.Parallel()
		s := newPeerIdentityStack(t)
		const oldPeerID int64 = 7_300_000_101
		const newPeerID int64 = 7_300_000_103
		oldHandle := "tgpeer_" + uuid.NewString()[:8]
		newHandle := "tgnew_" + uuid.NewString()[:8]

		oldContact := s.env.newContact(t)
		s.addTelegramMethod(t, oldContact.ID, oldHandle)
		newContact := s.env.newContact(t)
		s.addTelegramMethod(t, newContact.ID, newHandle)
		s.storeSparseMessages(t, oldPeerID, 201, 202, 203)
		s.storeSparseMessages(t, newPeerID, 211, 212)
		s.markAllChatsBackfilled(t)

		// The out-of-window dialog's chat has no config; the in-window one is
		// new since the last connect and has no config either.
		history := s.connect(t,
			[]*tg.User{{ID: oldPeerID, AccessHash: 1, Username: oldHandle, FirstName: "Peer"}},
			[]*tg.User{{ID: newPeerID, AccessHash: 2, Username: newHandle, FirstName: "New"}},
		)

		assert.Empty(t, history, "no history is fetched while every chat config is backfill-complete")
		s.assertAggregated(t, oldContact.ID, oldPeerID, 201, 202, 203)
		s.assertAggregated(t, newContact.ID, newPeerID, 211, 212)
	})

	t.Run("history backfill skips the out-of-window dialog", func(t *testing.T) {
		// spec: TGM-031.history-backfill-gated, TGM-031.backfill-window-decides-history
		t.Parallel()
		s := newPeerIdentityStack(t)
		const oldPeerID int64 = 7_300_000_105
		const newPeerID int64 = 7_300_000_106

		// The in-window chat's config is not yet backfill-complete, so the
		// connect backfills history.
		_, err := s.chatConfigRepo.UpsertConfig(s.env.ctx, repository.UpsertTelegramChatConfigParams{
			TelegramChatID: newPeerID,
			ChatType:       "private",
			Status:         "auto",
		})
		require.NoError(t, err)

		history := s.connect(t,
			[]*tg.User{{ID: oldPeerID, AccessHash: 1, Username: "tgpeer_" + uuid.NewString()[:8], FirstName: "Peer"}},
			[]*tg.User{{ID: newPeerID, AccessHash: 2, Username: "tgnew_" + uuid.NewString()[:8], FirstName: "New"}},
		)

		assert.Contains(t, history, newPeerID, "the in-window chat's history is fetched")
		assert.NotContains(t, history, oldPeerID, "the out-of-window dialog's history is never requested")
	})

	t.Run("an unreadable backfill-since date does not stop dialog discovery", func(t *testing.T) {
		// spec: TGM-031.dialog-discovery-survives-unreadable-backfill-since
		t.Parallel()
		s := newPeerIdentityStack(t)
		const peerUserID int64 = 7_300_000_104
		handle := "tgpeer_" + uuid.NewString()[:8]

		contact := s.env.newContact(t)
		s.addTelegramMethod(t, contact.ID, handle)
		s.storeSparseMessages(t, peerUserID, 221, 222)

		// No chat config exists, so history would be backfilled, but the
		// backfill-since date cannot be read.
		s.connectWith(t, "not-a-date",
			[]*tg.User{{ID: peerUserID, AccessHash: 1, Username: handle, FirstName: "Peer"}}, nil)

		s.assertAggregated(t, contact.ID, peerUserID, 221, 222)
	})

	t.Run("dialog-list username no contact holds leaves the messages unmatched", func(t *testing.T) {
		// spec: TGM-032.unmatched-peer-becomes-candidate
		t.Parallel()
		s := newPeerIdentityStack(t)
		const peerUserID int64 = 7_300_000_102
		otherHandle := "tgother_" + uuid.NewString()[:8]
		peerHandle := "tgpeer_" + uuid.NewString()[:8]

		contact := s.env.newContact(t)
		s.addTelegramMethod(t, contact.ID, otherHandle)
		// As many messages as the discovery threshold, so the reconcile
		// makes the unmatched peer a discovery candidate.
		s.storeSparseMessages(t, peerUserID, 301, 302, 303)
		s.markAllChatsBackfilled(t)

		s.connect(t, []*tg.User{{ID: peerUserID, AccessHash: 1, Username: peerHandle, FirstName: "Peer"}}, nil)

		for _, id := range []int32{301, 302, 303} {
			m, err := s.messageRepo.GetMessage(s.env.ctx, peerUserID, id)
			require.NoError(t, err)
			assert.Nil(t, m.MatchedContactID, "stored message %d stays unmatched", id)
			assert.Nil(t, m.InteractionID, "stored message %d is in no interaction", id)
		}
		assert.Zero(t, s.telegramInteractions(t, contact.ID), "the contact holding another handle gets no Telegram interaction")

		candidate, err := s.env.externalRepo.GetBySource(s.env.ctx, "telegram", strconv.FormatInt(peerUserID, 10), nil)
		require.NoError(t, err)
		if assert.NotNil(t, candidate, "the unmatched peer is a discovery candidate") {
			assert.Equal(t, "@"+peerHandle, candidate.Metadata["username"], "the candidate carries the dialog-list username")
		}
	})
}

// Of two full users for a peer, the one written later decides, and a reduced
// user never replaces a full one but fills a sparse identity's missing handle:
// the peer's next compact message is stored with the handle only while the
// handle is still the peer's.
func TestTelegram_PeerIdentity_LaterSourceDecides(t *testing.T) {
	t.Parallel()

	t.Run("an edit of a message sent before the connect removes the handle", func(t *testing.T) {
		// spec: TGM-017.later-authoritative-identity-wins
		t.Parallel()
		s := newPeerIdentityStack(t)
		h := s.newHandler()
		const peerUserID int64 = 7_300_000_301
		handle := "tgpeer_" + uuid.NewString()[:8]

		s.connect(t, []*tg.User{{ID: peerUserID, AccessHash: 1, Username: handle, FirstName: "Peer"}}, nil)
		before := s.compact(t, h, peerUserID, 9).PeerUsername
		if assert.NotNil(t, before, "the dialog list recorded the handle") {
			assert.Equal(t, handle, *before)
		}

		// The peer removed the handle, then edited a message sent before the
		// connect. The edit carries the peer's full user, without the handle.
		edited := makePrivateMessage(peerUserID, 10, backfillHorizon().AddDate(0, -2, 0), "edited")
		edited.SetEditDate(int(accelerated.GetCurrentTime().Unix()))
		require.NoError(t, h.HandleEditMessage(s.env.ctx,
			tg.Entities{Users: map[int64]*tg.User{peerUserID: {ID: peerUserID, AccessHash: 1, FirstName: "Peer"}}},
			&tg.UpdateEditMessage{Message: edited}))

		assert.Nil(t, s.compact(t, h, peerUserID, 11).PeerUsername, "the removed handle stays removed")
	})

	t.Run("a reduced user's conflicting fields never replace the full user's", func(t *testing.T) {
		// spec: TGM-017.reduced-entity-not-authoritative
		t.Parallel()
		s := newPeerIdentityStack(t)
		h := s.newHandler()
		const peerUserID int64 = 7_300_000_302
		const groupChatID int64 = 7_300_009_302
		handle := "tgpeer_" + uuid.NewString()[:8]
		staleHandle := "tgstale_" + uuid.NewString()[:8]

		s.connect(t, []*tg.User{{ID: peerUserID, AccessHash: 1, Username: handle, FirstName: "Peer"}}, nil)

		// A group message whose sender comes as a reduced user carrying
		// another handle and another first name.
		s.groupMessage(t, h, groupChatID, &tg.User{ID: peerUserID, Min: true, Username: staleHandle, FirstName: "Other"}, 20)

		got := s.compact(t, h, peerUserID, 21)
		if assert.NotNil(t, got.PeerUsername, "the full user's handle survives the reduced user") {
			assert.Equal(t, handle, *got.PeerUsername)
		}
		if assert.NotNil(t, got.PeerFirstName, "the full user's first name survives the reduced user") {
			assert.Equal(t, "Peer", *got.PeerFirstName)
		}
	})

	t.Run("a reduced user's handle reaches a peer known only from compact messages", func(t *testing.T) {
		// spec: TGM-017.reduced-entity-fills-sparse-username
		t.Parallel()
		s := newPeerIdentityStack(t)
		h := s.newHandler()
		const peerUserID int64 = 7_300_000_303
		const groupChatID int64 = 7_300_009_303
		handle := "tgpeer_" + uuid.NewString()[:8]

		contact := s.env.newContact(t)
		s.addTelegramMethod(t, contact.ID, handle)
		// The peer's first message is compact, so its identity is empty.
		require.Nil(t, s.compact(t, h, peerUserID, 40).PeerUsername, "the compact message carries no handle")

		// A group message whose sender comes as a reduced user with the
		// handle.
		group := s.groupMessage(t, h, groupChatID, &tg.User{ID: peerUserID, Min: true, Username: handle, FirstName: "Peer"}, 41)

		if assert.NotNil(t, group.PeerUsername, "the group message keeps the reduced user's handle") {
			assert.Equal(t, handle, *group.PeerUsername)
		}
		if assert.NotNil(t, group.MatchedContactID, "the group message is attributed to the contact holding the handle") {
			assert.Equal(t, contact.ID, *group.MatchedContactID)
		}
		earlier := s.matchedContact(t, peerUserID, 40)
		if assert.NotNil(t, earlier, "the earlier compact message is attributed to the contact") {
			assert.Equal(t, contact.ID, *earlier)
		}
		later := s.compact(t, h, peerUserID, 42).PeerUsername
		if assert.NotNil(t, later, "the peer's next compact message carries the handle") {
			assert.Equal(t, handle, *later)
		}
	})
}

// A live message is matched, and an unmatched peer's discovery candidate
// written, by the peer's best-known identity as read after the message is
// stored, not by the fields the message carried.
func TestTelegram_LiveMatchUsesBestKnownIdentity(t *testing.T) {
	t.Parallel()

	t.Run("a reduced user's removed handle attributes nothing", func(t *testing.T) {
		// spec: TGM-016.live-match-uses-best-known-identity, TGM-016.live-candidate-uses-best-known-identity, TGM-017.reduced-entity-not-authoritative
		t.Parallel()
		s := newPeerIdentityStack(t)
		h := s.newHandler()
		const peerUserID int64 = 7_300_000_501
		const groupChatID int64 = 7_300_009_501
		staleHandle := "tgstale_" + uuid.NewString()[:8]

		stale := s.env.newContact(t)
		s.addTelegramMethod(t, stale.ID, staleHandle)
		// The dialog list carries the peer's full user: the peer has removed
		// the handle.
		s.connect(t, []*tg.User{{ID: peerUserID, AccessHash: 1, FirstName: "Peer"}}, nil)
		s.compact(t, h, peerUserID, 50)
		s.compact(t, h, peerUserID, 51)

		// A group message whose sender comes as a reduced user that still
		// carries the removed handle. It is the peer's third message, so the
		// unmatched peer becomes a discovery candidate.
		group := s.groupMessage(t, h, groupChatID, &tg.User{ID: peerUserID, Min: true, Username: staleHandle, FirstName: "Peer"}, 52)

		if assert.NotNil(t, group.PeerUsername, "the group message stores the handle it carried") {
			assert.Equal(t, staleHandle, *group.PeerUsername)
		}
		assert.Nil(t, group.MatchedContactID, "the group message is attributed to no contact")
		for _, id := range []int32{50, 51} {
			assert.Nil(t, s.matchedContact(t, peerUserID, id), "compact message %d stays unmatched", id)
		}
		assert.Zero(t, s.telegramInteractions(t, stale.ID), "the contact holding the removed handle gets no Telegram interaction")

		candidate, err := s.env.externalRepo.GetBySource(s.env.ctx, "telegram", strconv.FormatInt(peerUserID, 10), nil)
		require.NoError(t, err)
		if assert.NotNil(t, candidate, "the unmatched peer is a discovery candidate") {
			assert.NotContains(t, candidate.Metadata, "username", "the candidate carries no removed handle")
		}
	})

	t.Run("a compact message whose enrichment preceded dialog discovery is matched", func(t *testing.T) {
		// spec: TGM-016.live-match-uses-best-known-identity
		t.Parallel()
		s := newPeerIdentityStack(t)
		h := s.newHandler()
		const peerUserID int64 = 7_300_000_502
		handle := "tgpeer_" + uuid.NewString()[:8]

		contact := s.env.newContact(t)
		s.addTelegramMethod(t, contact.ID, handle)
		s.markAllChatsBackfilled(t)
		// The connect-time sequence runs after the handler has read the
		// peer's empty identity and before it stores the message, so the
		// reconcile finds no message to match.
		h.SetPeerEntityFetcher(&connectBeforeReturning{s: s, t: t,
			outOfWindow: []*tg.User{{ID: peerUserID, AccessHash: 1, Username: handle, FirstName: "Peer"}}})

		stored := s.compact(t, h, peerUserID, 60)

		assert.Nil(t, stored.PeerUsername, "the message stores the empty identity its enrichment read")
		s.assertAggregated(t, contact.ID, peerUserID, 60)
	})
}

// connectBeforeReturning is a peer-identity fetcher for a handler's
// enrichment that reads the peer's identity from PostgreSQL, runs the
// connect-time sequence with the given out-of-window dialogs, then answers
// with the identity it read before the sequence.
type connectBeforeReturning struct {
	s           *peerIdentityStack
	t           *testing.T
	outOfWindow []*tg.User
}

func (f *connectBeforeReturning) GetPeerEntityByUserID(ctx context.Context, peerUserID int64) (*repository.PeerEntity, error) {
	before, err := f.s.messageRepo.GetPeerEntityByUserID(ctx, peerUserID)
	f.s.connect(f.t, f.outOfWindow, nil)
	return before, err
}

// Adding a Telegram method links a peer whose stored messages carry no handle
// when the peer-identity table holds the handle for that peer, and aggregates
// the linked messages.
func TestRematch_TelegramUsernameMatch_HandleOnlyInPeerIdentity(t *testing.T) {
	t.Parallel()

	t.Run("handle matches case-insensitively", func(t *testing.T) {
		// spec: TGM-029.stranded-peers-linked-by-username, TGM-029.linked-peers-aggregated
		t.Parallel()
		s := newPeerIdentityStack(t)
		s.env.rematchSvc.Register(tgpkg.NewUsernameRematchHandler(s.messageRepo, s.peerMatcher, s.aggregationEngine))
		const peerUserID int64 = 7_300_000_201
		suffix := uuid.NewString()[:8]

		contact := s.env.newContact(t)
		s.storeSparseMessages(t, peerUserID, 401, 402, 403)
		username := "TgPeer_" + suffix
		s.holdPeerIdentity(t, repository.PeerIdentity{UserID: peerUserID, Username: &username})

		jobID := s.env.rematchSvc.StartRematchForContact(contact.ID, []service.Method{
			{Type: "telegram", Value: "tgpeer_" + suffix},
		})
		require.NotEqual(t, uuid.Nil, jobID)
		job := waitForRematchJob(t, s.env.rematchSvc, jobID)
		require.Equal(t, service.JobStatusCompleted, job.Status)
		assert.Equal(t, 3, job.Matched)

		s.assertAggregated(t, contact.ID, peerUserID, 401, 402, 403)
	})

	t.Run("handle the peer-identity table does not hold links nothing", func(t *testing.T) {
		// spec: TGM-029.stranded-peers-linked-by-username
		t.Parallel()
		s := newPeerIdentityStack(t)
		s.env.rematchSvc.Register(tgpkg.NewUsernameRematchHandler(s.messageRepo, s.peerMatcher, s.aggregationEngine))
		const peerUserID int64 = 7_300_000_202

		contact := s.env.newContact(t)
		s.storeSparseMessages(t, peerUserID, 501, 502)
		username := "tgpeer_" + uuid.NewString()[:8]
		s.holdPeerIdentity(t, repository.PeerIdentity{UserID: peerUserID, Username: &username})

		jobID := s.env.rematchSvc.StartRematchForContact(contact.ID, []service.Method{
			{Type: "telegram", Value: "tgother_" + uuid.NewString()[:8]},
		})
		require.NotEqual(t, uuid.Nil, jobID)
		job := waitForRematchJob(t, s.env.rematchSvc, jobID)
		require.Equal(t, service.JobStatusCompleted, job.Status)
		assert.Zero(t, job.Matched)

		for _, id := range []int32{501, 502} {
			assert.Nil(t, s.matchedContact(t, peerUserID, id), "stored message %d stays unmatched", id)
		}
		assert.Zero(t, s.telegramInteractions(t, contact.ID), "the contact gets no Telegram interaction")
	})
}

// Adding a phone method links a peer whose stored messages carry no phone when
// the peer-identity table holds that phone for the peer, compared by digits,
// and aggregates the linked messages.
func TestRematch_TelegramPhoneMatch_PhoneOnlyInPeerIdentity(t *testing.T) {
	// spec: TGM-029.stranded-peers-linked-by-phone, TGM-029.linked-peers-aggregated
	t.Parallel()
	s := newPeerIdentityStack(t)
	s.env.rematchSvc.Register(tgpkg.NewPhoneRematchHandler(s.messageRepo, s.peerMatcher, s.aggregationEngine))
	const peerUserID int64 = 7_300_000_401
	// The peer-identity table holds the raw MTProto phone (digits only); the
	// contact method carries the normalized E.164 form.
	rawPhone := "14155550199"

	contact := s.env.newContact(t)
	s.storeSparseMessages(t, peerUserID, 601, 602)
	s.holdPeerIdentity(t, repository.PeerIdentity{UserID: peerUserID, Phone: &rawPhone})

	jobID := s.env.rematchSvc.StartRematchForContact(contact.ID, []service.Method{
		{Type: "phone", Value: "+" + rawPhone},
	})
	require.NotEqual(t, uuid.Nil, jobID)
	job := waitForRematchJob(t, s.env.rematchSvc, jobID)
	require.Equal(t, service.JobStatusCompleted, job.Status)
	assert.Equal(t, 2, job.Matched)

	s.assertAggregated(t, contact.ID, peerUserID, 601, 602)
}
