package telegram

import (
	"context"
	"errors"
	"fmt"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog/log"
)

// PeerEntityFetcher returns the best-known entity data for a Telegram peer
// from the peer-identity table. Satisfied by *repository.TelegramMessageRepository;
// exposed so tests can substitute a counting/recording wrapper.
type PeerEntityFetcher interface {
	GetPeerEntityByUserID(ctx context.Context, peerUserID int64) (*repository.PeerEntity, error)
}

// MessageHandler processes Telegram update events and stores messages.
type MessageHandler struct {
	messageRepo       *repository.TelegramMessageRepository
	peerEntityFetcher PeerEntityFetcher
	chatConfigRepo    *repository.TelegramChatConfigRepository
	syncRepo          *repository.SyncRepository
	syncStateID       *uuid.UUID
	selfUserID        int64
	groupMaxMembers   int
	api               *tg.Client
	peerMatcher       *PeerMatcher
	aggregationEngine *AggregationEngine
}

// NewMessageHandler creates a new message handler.
func NewMessageHandler(
	messageRepo *repository.TelegramMessageRepository,
	chatConfigRepo *repository.TelegramChatConfigRepository,
	syncRepo *repository.SyncRepository,
	syncStateID *uuid.UUID,
	selfUserID int64,
	groupMaxMembers int,
	peerMatcher *PeerMatcher,
	aggregationEngine *AggregationEngine,
) *MessageHandler {
	return &MessageHandler{
		messageRepo:       messageRepo,
		peerEntityFetcher: messageRepo,
		chatConfigRepo:    chatConfigRepo,
		syncRepo:          syncRepo,
		syncStateID:       syncStateID,
		selfUserID:        selfUserID,
		groupMaxMembers:   groupMaxMembers,
		peerMatcher:       peerMatcher,
		aggregationEngine: aggregationEngine,
	}
}

// SetAPI sets the tg.Client reference. Must be called inside the client.Run
// callback before handlers process updates.
func (h *MessageHandler) SetAPI(api *tg.Client) {
	h.api = api
}

// SetPeerEntityFetcher overrides the fetcher used by enrichSparseEntity.
// Tests use this to install a counting/recording wrapper around the real
// repository so they can assert on fallback-lookup call counts.
func (h *MessageHandler) SetPeerEntityFetcher(f PeerEntityFetcher) {
	h.peerEntityFetcher = f
}

// HandleNewMessage processes OnNewMessage updates (private + group chats).
func (h *MessageHandler) HandleNewMessage(ctx context.Context, e tg.Entities, update *tg.UpdateNewMessage) error {
	msg, ok := update.Message.(*tg.Message)
	if !ok {
		return nil // skip MessageService, MessageEmpty
	}

	parsed := ParseMessage(msg, e, h.selfUserID)
	if parsed == nil {
		return nil // filtered out (self-chat, bot, channel)
	}

	if parsed.ChatType == "group" {
		tracked, err := h.shouldTrackChat(ctx, parsed, e)
		if err != nil {
			log.Warn().Err(err).Int64("chat_id", parsed.TelegramChatID).Msg("telegram: failed to check chat tracking")
			return nil
		}
		if !tracked {
			return nil
		}
	}

	h.enrichSparseEntity(ctx, parsed)

	if _, err := h.messageRepo.UpsertMessage(ctx, parsedToUpsertParams(parsed)); err != nil {
		return fmt.Errorf("upsert message: %w", err)
	}

	h.updateSyncTimestamp(ctx)

	log.Info().
		Int64("chat_id", parsed.TelegramChatID).
		Int32("message_id", parsed.TelegramMessageID).
		Str("chat_type", parsed.ChatType).
		Bool("is_outgoing", parsed.IsOutgoing).
		Msg("telegram: message stored")

	// Phase 4: identity matching + aggregation (best-effort)
	if h.peerMatcher != nil && parsed.PeerUserID != nil {
		h.matchStoredPeer(ctx, *parsed.PeerUserID, parsed.TelegramChatID)
	}

	return nil
}

// matchStoredPeer matches a stored message's peer by the peer's best-known
// identity in the peer-identity table, read after the message write offered
// the message's own identity to it, and then aggregates the matched contact's
// chat or updates the unmatched peer's discovery candidate. The fields the
// message carried decide only what the message row stores: a reduced entity's
// stale username, or an empty identity read before dialog discovery recorded
// the peer, never decides attribution.
func (h *MessageHandler) matchStoredPeer(ctx context.Context, peerUserID, chatID int64) {
	known, err := h.messageRepo.GetPeerEntityByUserID(ctx, peerUserID)
	if err != nil {
		log.Warn().Err(err).Int64("peer_user_id", peerUserID).Msg("telegram: peer identity lookup for matching failed")
		return
	}
	if known == nil {
		known = &repository.PeerEntity{PeerUserID: peerUserID}
	}

	contactID, err := h.peerMatcher.MatchPeer(ctx, peerUserID, known.PeerUsername, known.PeerFirstName, known.PeerLastName, known.PeerPhone)
	if err != nil {
		log.Warn().Err(err).Int64("peer_user_id", peerUserID).Msg("telegram: peer matching failed")
	} else if contactID != nil && h.aggregationEngine != nil {
		// Use incremental aggregation for the current chat — this coalesces
		// with existing interactions in the burst window and handles reply bridging.
		if err := h.aggregationEngine.AggregateForContact(ctx, *contactID, chatID); err != nil {
			log.Warn().Err(err).Str("contact_id", contactID.String()).Msg("telegram: aggregation failed")
		}
	} else if contactID == nil {
		// Unmatched peer — update discovery candidates incrementally
		h.peerMatcher.UpdateDiscoveryCandidatesForPeer(ctx, peerUserID, known.PeerUsername, known.PeerFirstName, known.PeerLastName)
	}
}

// HandleEditMessage processes OnEditMessage updates.
func (h *MessageHandler) HandleEditMessage(ctx context.Context, e tg.Entities, update *tg.UpdateEditMessage) error {
	msg, ok := update.Message.(*tg.Message)
	if !ok {
		return nil
	}

	parsed := ParseMessage(msg, e, h.selfUserID)
	if parsed == nil {
		return nil
	}

	if parsed.ChatType == "group" {
		tracked, err := h.shouldTrackChat(ctx, parsed, e)
		if err != nil {
			log.Warn().Err(err).Int64("chat_id", parsed.TelegramChatID).Msg("telegram: failed to check chat tracking for edit")
			return nil
		}
		if !tracked {
			return nil
		}
	}

	h.enrichSparseEntity(ctx, parsed)

	if _, err := h.messageRepo.UpsertMessage(ctx, parsedToUpsertParams(parsed)); err != nil {
		return fmt.Errorf("upsert edited message: %w", err)
	}

	log.Debug().
		Int64("chat_id", parsed.TelegramChatID).
		Int32("message_id", parsed.TelegramMessageID).
		Msg("telegram: edit stored")

	return nil
}

// HandleDeleteMessages processes OnDeleteMessages updates (no chat_id).
func (h *MessageHandler) HandleDeleteMessages(ctx context.Context, _ tg.Entities, update *tg.UpdateDeleteMessages) error {
	ids := make([]int32, len(update.Messages))
	for i, id := range update.Messages {
		ids[i] = int32(id)
	}

	if err := h.messageRepo.SoftDeleteMessages(ctx, ids); err != nil {
		return fmt.Errorf("soft delete messages: %w", err)
	}

	log.Debug().Int("count", len(ids)).Msg("telegram: messages soft-deleted")
	return nil
}

// HandleChatParticipant processes OnChatParticipant updates to refresh member_count.
func (h *MessageHandler) HandleChatParticipant(ctx context.Context, _ tg.Entities, update *tg.UpdateChatParticipant) error {
	if h.api == nil {
		return nil
	}

	chatID := update.ChatID

	fullChat, err := h.api.MessagesGetFullChat(ctx, chatID)
	if err != nil {
		log.Warn().Err(err).Int64("chat_id", chatID).Msg("telegram: failed to get full chat for participant count")
		return nil
	}

	var memberCount int32
	if fc, ok := fullChat.FullChat.(*tg.ChatFull); ok {
		// For regular chats, count participants from the participants list
		if participants, ok := fc.Participants.(*tg.ChatParticipants); ok {
			memberCount = int32(len(participants.Participants))
		} else {
			return nil
		}
	} else {
		return nil
	}

	if err := h.chatConfigRepo.UpdateMemberCount(ctx, chatID, memberCount); err != nil {
		log.Warn().Err(err).Int64("chat_id", chatID).Msg("telegram: failed to update member count")
	} else {
		log.Debug().Int64("chat_id", chatID).Int32("member_count", memberCount).Msg("telegram: member count updated")
	}

	return nil
}

// shouldTrackChat checks whether messages from this group chat should be stored.
func (h *MessageHandler) shouldTrackChat(ctx context.Context, parsed *ParsedMessage, entities tg.Entities) (bool, error) {
	cfg, err := h.chatConfigRepo.GetConfig(ctx, parsed.TelegramChatID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return false, fmt.Errorf("get chat config: %w", err)
	}
	if errors.Is(err, db.ErrNotFound) {
		// Chat not yet discovered — upsert with defaults
		var memberCount *int32
		if chat, ok := entities.Chats[parsed.TelegramChatID]; ok {
			mc := int32(chat.ParticipantsCount)
			memberCount = &mc
		}
		cfg, err = h.chatConfigRepo.UpsertConfig(ctx, repository.UpsertTelegramChatConfigParams{
			TelegramChatID: parsed.TelegramChatID,
			ChatTitle:      parsed.ChatTitle,
			ChatType:       parsed.ChatType,
			MemberCount:    memberCount,
			Status:         "auto",
		})
		if err != nil {
			return false, fmt.Errorf("upsert chat config: %w", err)
		}
	}

	return EffectiveTracked(cfg.Status, cfg.MemberCount, h.groupMaxMembers), nil
}

// EffectiveTracked computes whether a chat is effectively tracked.
func EffectiveTracked(status string, memberCount *int32, groupMaxMembers int) bool {
	switch status {
	case "tracked":
		return true
	case "ignored":
		return false
	default: // "auto"
		if memberCount == nil {
			return true // unknown size — track by default
		}
		return int(*memberCount) <= groupMaxMembers
	}
}

// enrichSparseEntity fills the peer entity fields a message lacks from the
// peer's best-known identity in the peer-identity table, which dialog
// discovery and earlier messages fill, but ONLY when the parser reports that
// no full tg.User was resolved from the update's entities
// (PeerEntityResolved=false): the update carried no tg.User, or a reduced
// one whose own fields are kept. If the update carried a full tg.User, we
// trust its field values — including empty ones, which indicate user removal.
// The filled fields are stored on the message; matching reads the
// peer-identity table after the write (matchStoredPeer), and the message
// store offers that table only ParsedMessage.ObservedPeer.
//
// Called after ParseMessage + shouldTrackChat gate, before UpsertMessage.
// Errors log at debug and do not fail ingest.
func (h *MessageHandler) enrichSparseEntity(ctx context.Context, parsed *ParsedMessage) {
	if parsed == nil || parsed.PeerUserID == nil {
		return
	}
	if parsed.PeerEntityResolved {
		return // update carried authoritative entity data — trust it verbatim
	}
	entity, err := h.peerEntityFetcher.GetPeerEntityByUserID(ctx, *parsed.PeerUserID)
	if err != nil {
		log.Debug().Err(err).Int64("peer_user_id", *parsed.PeerUserID).Msg("telegram: peer entity lookup failed, proceeding with sparse entity")
		return
	}
	if entity == nil {
		return // no cached data — proceed as-is
	}
	fillMissing(&parsed.PeerUsername, entity.PeerUsername)
	fillMissing(&parsed.PeerFirstName, entity.PeerFirstName)
	fillMissing(&parsed.PeerLastName, entity.PeerLastName)
	fillMissing(&parsed.PeerPhone, entity.PeerPhone)
}

// fillMissing sets *field to known when the message carried no value.
func fillMissing(field **string, known *string) {
	if *field == nil {
		*field = known
	}
}

func parsedToUpsertParams(p *ParsedMessage) repository.UpsertTelegramMessageParams {
	return repository.UpsertTelegramMessageParams{
		TelegramMessageID:  p.TelegramMessageID,
		TelegramChatID:     p.TelegramChatID,
		ChatType:           p.ChatType,
		ChatTitle:          p.ChatTitle,
		MessageText:        p.MessageText,
		MessageType:        p.MessageType,
		SentAt:             p.SentAt,
		EditedAt:           p.EditedAt,
		IsOutgoing:         p.IsOutgoing,
		ReplyToMsgID:       p.ReplyToMsgID,
		PeerUserID:         p.PeerUserID,
		PeerUsername:       p.PeerUsername,
		PeerFirstName:      p.PeerFirstName,
		PeerLastName:       p.PeerLastName,
		PeerPhone:          p.PeerPhone,
		PeerEntityResolved: p.PeerEntityResolved,
		PeerObserved:       p.ObservedPeer,
	}
}

func (h *MessageHandler) updateSyncTimestamp(ctx context.Context) {
	if h.syncStateID == nil {
		return
	}
	_, err := h.syncRepo.UpdateSyncStateStatus(ctx, *h.syncStateID, repository.SyncStatusIdle, nil)
	if err != nil {
		log.Warn().Err(err).Msg("telegram: failed to update sync timestamp")
	}
}
