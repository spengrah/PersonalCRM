package tests

import (
	"context"
	"fmt"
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

// oneDialogInvoker fakes the Telegram API for a startup backfill: it serves a
// single page of dialogs and the peer user's entity with any history request.
// Any other request fails, so the code under test sees an unavailable API
// rather than a crashed test.
type oneDialogInvoker struct {
	dialog  tg.DialogClass
	message tg.MessageClass
	user    *tg.User
}

func (f *oneDialogInvoker) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	switch input.(type) {
	case *tg.MessagesGetDialogsRequest:
		output.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogs{
			Dialogs:  []tg.DialogClass{f.dialog},
			Messages: []tg.MessageClass{f.message},
			Users:    []tg.UserClass{f.user},
			Chats:    []tg.ChatClass{},
		}
		return nil
	case *tg.MessagesGetHistoryRequest:
		output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
			Messages: []tg.MessageClass{f.message},
			Users:    []tg.UserClass{f.user},
			Chats:    []tg.ChatClass{},
		}
		return nil
	default:
		return fmt.Errorf("fake telegram api: unsupported request %T", input)
	}
}

// A 1:1 chat whose last message predates the backfill horizon at startup, then
// receives live compact updates (no user entity attached), and whose contact
// gets the peer's Telegram handle as a contact method after the first live
// message. The startup dialog list carried the peer's username. The contact
// must end with every live message attributed to it and a Telegram
// interaction.
// spec: TGM-031.dialog-list-records-peer-identity
// spec: TGM-029.stranded-peers-linked-by-username, TGM-029.linked-peers-aggregated
func TestTelegram_OutOfWindowDialogPeer_LiveCompactMessagesReachContact(t *testing.T) {
	t.Parallel()
	env := setupRematchEnv(t)
	ctx := env.ctx
	cfg := config.TestConfig()

	messageRepo := repository.NewTelegramMessageRepository(env.database.Queries)
	chatConfigRepo := repository.NewTelegramChatConfigRepository(env.database.Queries)
	syncRepo := repository.NewSyncRepository(env.database.Queries)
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
	env.rematchSvc.Register(tgpkg.NewUsernameRematchHandler(messageRepo, peerMatcher, aggregationEngine))
	env.rematchSvc.Register(tgpkg.NewPhoneRematchHandler(messageRepo, peerMatcher, aggregationEngine))

	const selfUserID int64 = 111111
	const groupMaxMembers = 10
	const peerUserID int64 = 7_300_000_001
	handle := "tgpeer_" + uuid.NewString()[:8]

	contact := env.newContact(t)

	// Startup backfill. The dialog's last message is older than the horizon;
	// the dialog list still carries the peer's user entity with its username.
	now := accelerated.GetCurrentTime().Truncate(time.Second)
	horizon := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -30)
	lastOld := &tg.Message{
		ID:      1,
		Date:    int(horizon.AddDate(0, -2, 0).Unix()),
		PeerID:  &tg.PeerUser{UserID: peerUserID},
		Message: "old",
	}
	invoker := &oneDialogInvoker{
		dialog:  &tg.Dialog{Peer: &tg.PeerUser{UserID: peerUserID}, TopMessage: lastOld.ID},
		message: lastOld,
		user:    &tg.User{ID: peerUserID, AccessHash: 1, Username: handle, FirstName: "Peer"},
	}
	backfiller := tgpkg.NewBackfiller(tg.NewClient(invoker), messageRepo, chatConfigRepo, syncRepo, nil,
		selfUserID, groupMaxMembers, horizon.Format("2006-01-02"), nil)
	require.NoError(t, backfiller.Run(ctx))

	handler := tgpkg.NewMessageHandler(messageRepo, chatConfigRepo, syncRepo, nil,
		selfUserID, groupMaxMembers, peerMatcher, aggregationEngine)
	// A compact update: the message alone, with no user entity for the peer.
	sendCompact := func(msgID int, sentAt time.Time, out bool) {
		t.Helper()
		msg := makePrivateMessage(peerUserID, msgID, sentAt, "live")
		msg.Out = out
		require.NoError(t, handler.HandleNewMessage(ctx,
			tg.Entities{Users: map[int64]*tg.User{}}, &tg.UpdateNewMessage{Message: msg}))
	}

	// First live message: outgoing, before the contact has a Telegram method.
	sendCompact(101, now.Add(-3*time.Hour), true)

	// The user adds the peer's handle to the contact through the
	// contact-methods operations endpoint's service.
	methodSvc := service.NewContactMethodService(env.database, env.bus, env.rematchSvc)
	result, err := methodSvc.ApplyOperations(ctx, contact.ID, []service.ContactMethodOperation{
		{Op: service.MethodOpAdd, Type: "telegram", Value: handle},
	})
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, result.RematchJobID, "adding a telegram method dispatches rematch")
	job := waitForRematchJob(t, env.rematchSvc, result.RematchJobID)
	require.Equal(t, service.JobStatusCompleted, job.Status)

	// Later live messages: incoming, then outgoing.
	sendCompact(102, now.Add(-2*time.Hour), false)
	sendCompact(103, now.Add(-1*time.Hour), true)

	for _, id := range []int32{101, 102, 103} {
		m, err := messageRepo.GetMessage(ctx, peerUserID, id)
		require.NoError(t, err)
		if assert.NotNil(t, m.MatchedContactID, "live message %d is attributed to the contact", id) {
			assert.Equal(t, contact.ID, *m.MatchedContactID, "live message %d is attributed to the contact", id)
		}
	}

	// The interaction write is asynchronous: poll the contact's interactions,
	// the rows GET /api/v1/contacts/:id/interactions returns.
	telegramInteractions := func() int {
		rows, err := env.interactionRepo.ListContactInteractions(ctx, contact.ID, 100, 0)
		require.NoError(t, err)
		n := 0
		for _, r := range rows {
			if r.Source == repository.InteractionSourceTelegram {
				n++
			}
		}
		return n
	}
	deadline := accelerated.GetCurrentTime().Add(10 * time.Second)
	got := telegramInteractions()
	for got == 0 && accelerated.GetCurrentTime().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		got = telegramInteractions()
	}
	assert.Positive(t, got, "the contact has a Telegram interaction for the live messages")
}
