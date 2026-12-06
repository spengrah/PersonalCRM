package telegram

import (
	"time"

	"personal-crm/backend/internal/repository"

	"github.com/gotd/td/tg"
)

// ParsedMessage is the internal representation of a Telegram message,
// independent of gotd types. gotd types do not leak beyond this file.
type ParsedMessage struct {
	TelegramMessageID int32
	TelegramChatID    int64
	ChatType          string // "private" or "group"
	ChatTitle         *string
	MessageText       *string
	MessageType       string // "text", "photo", "voice", "video", "document", "sticker", "other"
	SentAt            time.Time
	EditedAt          *time.Time
	IsOutgoing        bool
	ReplyToMsgID      *int32
	PeerUserID        *int64
	PeerUsername      *string
	PeerFirstName     *string
	PeerLastName      *string
	PeerPhone         *string
	// PeerEntityResolved is true iff the peer's full tg.User record was
	// resolved from the update's entities.Users map (and passed the bot
	// filter); userIdentity decides what is full. When false, the parser saw
	// no authoritative entity data — handlers may then safely fall back to
	// cached entity data without overriding a user-removed field.
	PeerEntityResolved bool
	// ObservedPeer is the peer identity the message itself carried, set by
	// ParseMessage when the message has a peer. Enrichment fills the Peer*
	// fields above and never this one, so the message store offers the
	// peer-identity table only what the message carried.
	ObservedPeer *repository.PeerIdentity
}

// ParseMessage converts a tg.Message and handler entities into a ParsedMessage.
// Returns nil if the message should be filtered out (self-chat, bot, etc.).
func ParseMessage(msg *tg.Message, entities tg.Entities, selfUserID int64) *ParsedMessage {
	parsed := &ParsedMessage{
		TelegramMessageID: int32(msg.ID),
		IsOutgoing:        msg.Out,
		SentAt:            time.Unix(int64(msg.Date), 0),
	}

	// Text (also serves as media caption)
	if msg.Message != "" {
		text := msg.Message
		parsed.MessageText = &text
	}

	// Media type
	parsed.MessageType = classifyMedia(msg.Media)

	// Edit timestamp
	if editDate, ok := msg.GetEditDate(); ok && editDate != 0 {
		t := time.Unix(int64(editDate), 0)
		parsed.EditedAt = &t
	}

	// Reply-to
	if replyTo, ok := msg.GetReplyTo(); ok {
		if header, ok := replyTo.(*tg.MessageReplyHeader); ok {
			if replyMsgID, ok := header.GetReplyToMsgID(); ok {
				id := int32(replyMsgID)
				parsed.ReplyToMsgID = &id
			}
		}
	}

	// Extract peer info based on chat type
	switch peer := msg.PeerID.(type) {
	case *tg.PeerUser:
		parsed.ChatType = "private"
		parsed.TelegramChatID = peer.UserID

		// Skip self-chat (Saved Messages)
		if peer.UserID == selfUserID {
			return nil
		}

		// For private chats, the peer is the other user
		peerUserID := peer.UserID
		if msg.Out {
			// Outgoing: peer is the recipient
			parsed.PeerUserID = &peerUserID
		} else {
			// Incoming: peer is the sender (same as chat peer in 1:1)
			parsed.PeerUserID = &peerUserID
		}

		// Resolve user info from entities
		if user, ok := entities.Users[peerUserID]; ok {
			if user.Bot {
				return nil // skip bot conversations
			}
			fillUserInfo(parsed, user)
		}

	case *tg.PeerChat:
		parsed.ChatType = "group"
		parsed.TelegramChatID = peer.ChatID

		// Chat title from entities
		if chat, ok := entities.Chats[peer.ChatID]; ok {
			title := chat.Title
			parsed.ChatTitle = &title
		}

		// Sender from FromID
		if fromID, ok := msg.GetFromID(); ok {
			if fromPeer, ok := fromID.(*tg.PeerUser); ok {
				senderID := fromPeer.UserID

				// Skip self-messages in groups for peer info (we still store the message)
				if senderID != selfUserID {
					parsed.PeerUserID = &senderID
					if user, ok := entities.Users[senderID]; ok {
						if user.Bot {
							return nil
						}
						fillUserInfo(parsed, user)
					}
				}
			}
		}

	default:
		// PeerChannel or unknown — skip (supergroups/channels not tracked)
		return nil
	}

	if parsed.PeerUserID != nil {
		parsed.ObservedPeer = &repository.PeerIdentity{
			UserID:    *parsed.PeerUserID,
			Username:  parsed.PeerUsername,
			FirstName: parsed.PeerFirstName,
			LastName:  parsed.PeerLastName,
			Phone:     parsed.PeerPhone,
			Resolved:  parsed.PeerEntityResolved,
		}
	}
	return parsed
}

func fillUserInfo(parsed *ParsedMessage, user *tg.User) {
	id := userIdentity(user)
	parsed.PeerUsername, parsed.PeerFirstName, parsed.PeerLastName, parsed.PeerPhone = id.Username, id.FirstName, id.LastName, id.Phone
	parsed.PeerEntityResolved = id.Resolved
}

// userIdentity converts a tg.User to the identity it carries, with each empty
// field as nil. It is the one place that decides whether a tg.User is
// authoritative, for message parsing and dialog discovery alike: a full user
// is, and a reduced one (User.Min, sent for example with group messages) is
// not, because Telegram leaves out fields of a reduced user, so its empty
// fields say nothing about the user.
func userIdentity(user *tg.User) repository.PeerIdentity {
	return repository.PeerIdentity{
		UserID:    user.ID,
		Username:  nonEmpty(user.Username),
		FirstName: nonEmpty(user.FirstName),
		LastName:  nonEmpty(user.LastName),
		Phone:     nonEmpty(user.Phone),
		Resolved:  !user.Min,
	}
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// classifyMedia returns the message_type based on the media attachment.
func classifyMedia(media tg.MessageMediaClass) string {
	if media == nil {
		return "text"
	}
	switch m := media.(type) {
	case *tg.MessageMediaPhoto:
		return "photo"
	case *tg.MessageMediaDocument:
		if m.Voice {
			return "voice"
		}
		if m.Video {
			return "video"
		}
		// Check document attributes for sticker
		if m.Document != nil {
			if doc, ok := m.Document.AsNotEmpty(); ok {
				for _, attr := range doc.Attributes {
					if _, isSticker := attr.(*tg.DocumentAttributeSticker); isSticker {
						return "sticker"
					}
				}
			}
		}
		return "document"
	case *tg.MessageMediaEmpty:
		return "text"
	default:
		return "other"
	}
}
