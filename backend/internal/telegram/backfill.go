package telegram

import (
	"context"
	"fmt"
	"time"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/gotd/td/telegram/query"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/telegram/query/messages"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/rs/zerolog/log"
)

const (
	backfillBatchSize   = 100
	backfillCursorEvery = 100 // persist cursor every N messages
	backfillChatSleepMs = 200 // sleep between chat history fetches
)

// Backfiller handles initial message history fetching.
type Backfiller struct {
	api             *tg.Client
	messageRepo     *repository.TelegramMessageRepository
	chatConfigRepo  *repository.TelegramChatConfigRepository
	syncRepo        *repository.SyncRepository
	syncStateID     *uuid.UUID
	selfUserID      int64
	groupMaxMembers int
	backfillSince   string // "YYYY-MM-DD"
	onProgress      func(total, completed int)
}

// NewBackfiller creates a new backfiller.
func NewBackfiller(
	api *tg.Client,
	messageRepo *repository.TelegramMessageRepository,
	chatConfigRepo *repository.TelegramChatConfigRepository,
	syncRepo *repository.SyncRepository,
	syncStateID *uuid.UUID,
	selfUserID int64,
	groupMaxMembers int,
	backfillSince string,
	onProgress func(total, completed int),
) *Backfiller {
	return &Backfiller{
		api:             api,
		messageRepo:     messageRepo,
		chatConfigRepo:  chatConfigRepo,
		syncRepo:        syncRepo,
		syncStateID:     syncStateID,
		selfUserID:      selfUserID,
		groupMaxMembers: groupMaxMembers,
		backfillSince:   backfillSince,
		onProgress:      onProgress,
	}
}

// discoveredDialog is a private or group dialog from the dialog list: its
// peer, with the access hash history requests need, the date of its last
// message (nil when the list carried none), and the chat config it gets when
// it is backfilled.
type discoveredDialog struct {
	peer     tg.InputPeerClass
	lastDate *int
	config   repository.UpsertTelegramChatConfigParams
}

// dialogInfo holds a discovered dialog's peer and config for backfill.
type dialogInfo struct {
	peer   tg.InputPeerClass
	config repository.TelegramChatConfig
}

// Run executes the full backfill: discover dialogs and fetch history per chat.
func (b *Backfiller) Run(ctx context.Context) error {
	discovered, err := b.discoverDialogs(ctx)
	if err != nil {
		return fmt.Errorf("discover dialogs: %w", err)
	}
	return b.backfillDialogs(ctx, discovered)
}

// needsHistory reports whether history backfill should run: some chat config
// is not yet backfill-complete, or no chat config exists (first connect, when
// backfill discovers the chats).
func (b *Backfiller) needsHistory(ctx context.Context) (bool, error) {
	pending, err := b.chatConfigRepo.ListForBackfill(ctx)
	if err != nil {
		return false, fmt.Errorf("list chats needing backfill: %w", err)
	}
	all, err := b.chatConfigRepo.ListConfigs(ctx)
	if err != nil {
		return false, fmt.Errorf("list chat configs: %w", err)
	}
	return len(pending) > 0 || len(all) == 0, nil
}

func (b *Backfiller) sinceUnix() (int, error) {
	sinceTime, err := time.Parse("2006-01-02", b.backfillSince)
	if err != nil {
		return 0, fmt.Errorf("parse backfill_since %q: %w", b.backfillSince, err)
	}
	return int(sinceTime.Unix()), nil
}

// backfillDialogs takes the discovered dialogs with activity since the
// backfill horizon, upserts each one's chat config, and fetches history for
// the chats that are tracked and not yet backfill-complete.
func (b *Backfiller) backfillDialogs(ctx context.Context, discovered []discoveredDialog) error {
	sinceUnix, err := b.sinceUnix()
	if err != nil {
		return err
	}
	log.Info().Str("since", b.backfillSince).Msg("telegram: starting backfill")

	dialogs := make([]dialogInfo, 0, len(discovered))
	for _, d := range discovered {
		if d.lastDate != nil && *d.lastDate < sinceUnix {
			continue // no activity since the horizon
		}
		cfg, err := b.chatConfigRepo.UpsertConfig(ctx, d.config)
		if err != nil {
			log.Warn().Err(err).Int64("chat_id", d.config.TelegramChatID).Str("chat_type", d.config.ChatType).Msg("telegram: failed to upsert chat config")
			continue
		}
		dialogs = append(dialogs, dialogInfo{peer: d.peer, config: *cfg})
	}

	total := len(dialogs)
	if b.onProgress != nil {
		b.onProgress(total, 0)
	}

	completed := 0
	for _, d := range dialogs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Skip already-completed chats
		if d.config.BackfillComplete {
			completed++
			if b.onProgress != nil {
				b.onProgress(total, completed)
			}
			continue
		}

		// Check if chat should be tracked
		if !EffectiveTracked(d.config.Status, d.config.MemberCount, b.groupMaxMembers) {
			if err := b.chatConfigRepo.UpdateBackfillComplete(ctx, d.config.TelegramChatID); err != nil {
				log.Warn().Err(err).Int64("chat_id", d.config.TelegramChatID).Msg("telegram: failed to mark skipped chat complete")
			}
			completed++
			if b.onProgress != nil {
				b.onProgress(total, completed)
			}
			continue
		}

		if err := b.backfillChatWithPeer(ctx, d.config, d.peer, sinceUnix); err != nil {
			log.Warn().Err(err).Int64("chat_id", d.config.TelegramChatID).Msg("telegram: backfill failed for chat, skipping")
		}

		completed++
		if b.onProgress != nil {
			b.onProgress(total, completed)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(backfillChatSleepMs) * time.Millisecond):
		}
	}

	log.Info().Int("total_chats", total).Msg("telegram: backfill complete")
	return nil
}

// BackfillChat backfills a single chat by ID (used for retroactive backfill).
// Access hashes are not available for retroactive backfill; private chat
// history may fail if the server requires one.
func (b *Backfiller) BackfillChat(ctx context.Context, chatID int64) error {
	sinceTime, err := time.Parse("2006-01-02", b.backfillSince)
	if err != nil {
		return fmt.Errorf("parse backfill_since: %w", err)
	}

	cfg, err := b.chatConfigRepo.GetConfig(ctx, chatID)
	if err != nil {
		return fmt.Errorf("get chat config: %w", err)
	}

	// Build peer — for retroactive backfill we don't have the access hash cached,
	// so use InputPeerChat for groups (doesn't need hash) and InputPeerUser for
	// private chats (may fail without hash — acceptable for retroactive backfill)
	var peer tg.InputPeerClass
	switch cfg.ChatType {
	case "private":
		peer = &tg.InputPeerUser{UserID: cfg.TelegramChatID}
	case "group":
		peer = &tg.InputPeerChat{ChatID: cfg.TelegramChatID}
	default:
		return fmt.Errorf("unsupported chat type: %s", cfg.ChatType)
	}

	if b.onProgress != nil {
		b.onProgress(1, 0)
	}
	err = b.backfillChatWithPeer(ctx, *cfg, peer, int(sinceTime.Unix()))
	if b.onProgress != nil {
		b.onProgress(1, 1)
	}
	return err
}

// discoverDialogs reads the dialog list. It records the peer identity of every
// private, non-self, non-bot dialog, ordered by the receipt of the page that
// carried it, and returns the private and group dialogs. It needs neither the
// backfill horizon nor any chat config, so identity discovery runs whatever
// the history configuration; backfillDialogs applies the horizon. It writes
// no chat config.
func (b *Backfiller) discoverDialogs(ctx context.Context) ([]discoveredDialog, error) {
	var pageSeq int64
	pages := query.NewQuery(b.api).GetDialogs()
	iter := dialogs.NewIterator(dialogs.QueryFunc(receiptOrdered(b.messageRepo, pages.Query, &pageSeq)), backfillBatchSize)

	var discovered []discoveredDialog

	for iter.Next(ctx) {
		elem := iter.Value()

		var lastDate *int
		if elem.Last != nil {
			d := elem.Last.GetDate()
			lastDate = &d
		}

		switch peer := elem.Peer.(type) {
		case *tg.InputPeerUser:
			if peer.UserID == b.selfUserID {
				continue
			}
			if u, ok := elem.Entities.Users()[peer.UserID]; ok {
				if u.Bot {
					continue
				}
				// Record the peer's identity for every private dialog, in
				// the backfill window or not, so later sparse messages from
				// the peer can be identified and matched.
				b.recordPeerIdentity(ctx, u, pageSeq)
			}

			discovered = append(discovered, discoveredDialog{peer: peer, lastDate: lastDate, config: repository.UpsertTelegramChatConfigParams{
				TelegramChatID: peer.UserID,
				ChatType:       "private",
				Status:         "auto",
			}})

		case *tg.InputPeerChat:
			var memberCount *int32
			var title *string
			if chats := elem.Entities.Chats(); chats != nil {
				if c, ok := chats[peer.ChatID]; ok {
					t := c.Title
					title = &t
					mc := int32(c.ParticipantsCount)
					memberCount = &mc
				}
			}

			discovered = append(discovered, discoveredDialog{peer: peer, lastDate: lastDate, config: repository.UpsertTelegramChatConfigParams{
				TelegramChatID: peer.ChatID,
				ChatTitle:      title,
				ChatType:       "group",
				MemberCount:    memberCount,
				Status:         "auto",
			}})

		case *tg.InputPeerChannel:
			continue
		}
	}

	if err := iter.Err(); err != nil {
		if ok, waitErr := tgerr.FloodWait(ctx, err); ok {
			if waitErr != nil {
				return discovered, fmt.Errorf("flood wait during dialog discovery: %w", waitErr)
			}
			// Wait succeeded — return partial dialogs
			log.Warn().Int("dialogs", len(discovered)).Msg("telegram: flood wait during dialog discovery, returning partial results")
			return discovered, nil
		}
		return discovered, fmt.Errorf("iterate dialogs: %w", err)
	}

	log.Info().Int("dialogs", len(discovered)).Msg("telegram: dialog discovery complete")
	return discovered, nil
}

// recordPeerIdentity offers the identity the dialog list carried for a peer
// to the peer-identity table, ordered by observedSeq, the receipt order of the
// page that carried it. A failure is logged and does not stop dialog
// discovery.
func (b *Backfiller) recordPeerIdentity(ctx context.Context, user *tg.User, observedSeq int64) {
	identity := userIdentity(user)
	identity.ObservedSeq = &observedSeq
	if err := b.messageRepo.UpsertPeerIdentity(ctx, identity); err != nil {
		log.Warn().Err(err).Int64("user_id", user.ID).Msg("telegram: failed to record dialog peer identity")
	}
}

// receiptOrdered wraps a page query of a gotd iterator so that each page,
// once received, takes a receipt-order value for the peer identities it
// carries (TelegramMessageRepository.NextPeerObservation). *seq holds the
// value of the page received last, which is the page the iterator's current
// element comes from: an iterator requests the next page only once it has
// returned every element of the current one.
func receiptOrdered[Req, Resp any](repo *repository.TelegramMessageRepository, page func(context.Context, Req) (Resp, error), seq *int64) func(context.Context, Req) (Resp, error) {
	return func(ctx context.Context, req Req) (Resp, error) {
		resp, err := page(ctx, req)
		if err != nil {
			return resp, err
		}
		n, err := repo.NextPeerObservation(ctx)
		if err != nil {
			var zero Resp
			return zero, fmt.Errorf("take peer observation order: %w", err)
		}
		*seq = n
		return resp, nil
	}
}

func (b *Backfiller) backfillChatWithPeer(ctx context.Context, chat repository.TelegramChatConfig, peer tg.InputPeerClass, sinceUnix int) error {
	log.Info().
		Int64("chat_id", chat.TelegramChatID).
		Str("chat_type", chat.ChatType).
		Bool("has_cursor", chat.BackfillCursor != nil).
		Msg("telegram: backfilling chat")

	var pageSeq int64
	pages := query.NewQuery(b.api).Messages().GetHistory(peer)
	iter := messages.NewIterator(messages.QueryFunc(receiptOrdered(b.messageRepo, pages.Query, &pageSeq)), backfillBatchSize)

	if chat.BackfillCursor != nil {
		iter = iter.OffsetID(int(*chat.BackfillCursor))
	}
	// Fresh backfill: no offset — start from newest, stop at sinceUnix in the loop
	messageCount := 0
	cursorCount := 0

	for iter.Next(ctx) {
		elem := iter.Value()

		msg, ok := elem.Msg.(*tg.Message)
		if !ok {
			continue
		}

		// Stop if message is older than backfill horizon
		if msg.Date < sinceUnix {
			break
		}

		parsed := ParseMessage(msg, tg.Entities{
			Users: elem.Entities.Users(),
			Chats: elem.Entities.Chats(),
		}, b.selfUserID)
		if parsed == nil {
			continue
		}

		observedSeq := pageSeq
		parsed.PeerObservedSeq = &observedSeq
		if _, err := b.messageRepo.UpsertMessage(ctx, parsedToUpsertParams(parsed)); err != nil {
			log.Warn().Err(err).
				Int64("chat_id", chat.TelegramChatID).
				Int32("msg_id", parsed.TelegramMessageID).
				Msg("telegram: failed to upsert backfill message")
			continue
		}
		messageCount++
		cursorCount++

		if cursorCount >= backfillCursorEvery {
			if err := b.chatConfigRepo.UpdateBackfillCursor(ctx, chat.TelegramChatID, parsed.TelegramMessageID); err != nil {
				log.Warn().Err(err).Msg("telegram: failed to update backfill cursor")
			}
			cursorCount = 0
		}
	}

	if err := iter.Err(); err != nil {
		if d, ok := tgerr.AsFloodWait(err); ok {
			log.Warn().Dur("wait", d).Int64("chat_id", chat.TelegramChatID).Msg("telegram: flood wait during backfill")
			select {
			case <-ctx.Done():
			case <-time.After(d + time.Second):
			}
		}
		return fmt.Errorf("iterate history for chat %d: %w", chat.TelegramChatID, err)
	}

	if err := b.chatConfigRepo.UpdateBackfillComplete(ctx, chat.TelegramChatID); err != nil {
		return fmt.Errorf("mark backfill complete: %w", err)
	}

	if b.syncStateID != nil {
		_, _ = b.syncRepo.UpdateSyncStateStatus(ctx, *b.syncStateID, repository.SyncStatusIdle, nil)
	}

	log.Info().
		Int64("chat_id", chat.TelegramChatID).
		Int("messages", messageCount).
		Msg("telegram: chat backfill complete")

	return nil
}
