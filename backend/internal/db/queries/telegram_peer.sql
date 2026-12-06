-- Queries on telegram_peer, the one home of each Telegram peer's best-known
-- identity (migration 108). Sparse enrichment, startup batch matching and
-- Telegram rematch read peer identity only through these queries.

-- name: UpsertTelegramPeer :exec
-- The one writer of telegram_peer, offered only the identity a source itself
-- carried. An authoritative identity (a full tg.User) is written verbatim,
-- empty fields included, and the later write wins. A sparse identity (a
-- reduced tg.User, or no tg.User) only fills fields that are blank in a stored
-- identity that is not authoritative, inserts a row when none exists, and
-- never replaces an authoritative identity (TGM-017). Two authoritative writes
-- that land out of receipt order leave the earlier-received identity until
-- the next full tg.User arrives; that stale identity is accepted.
INSERT INTO telegram_peer (
    user_id, username, first_name, last_name, phone, entity_resolved, updated_at
) VALUES (
    @user_id, @username, @first_name, @last_name, @phone, @entity_resolved, NOW()
)
ON CONFLICT (user_id) DO UPDATE SET
    username = CASE WHEN EXCLUDED.entity_resolved THEN EXCLUDED.username
                    ELSE COALESCE(NULLIF(telegram_peer.username, ''), EXCLUDED.username) END,
    first_name = CASE WHEN EXCLUDED.entity_resolved THEN EXCLUDED.first_name
                      ELSE COALESCE(NULLIF(telegram_peer.first_name, ''), EXCLUDED.first_name) END,
    last_name = CASE WHEN EXCLUDED.entity_resolved THEN EXCLUDED.last_name
                     ELSE COALESCE(NULLIF(telegram_peer.last_name, ''), EXCLUDED.last_name) END,
    phone = CASE WHEN EXCLUDED.entity_resolved THEN EXCLUDED.phone
                 ELSE COALESCE(NULLIF(telegram_peer.phone, ''), EXCLUDED.phone) END,
    entity_resolved = EXCLUDED.entity_resolved,
    updated_at = NOW()
WHERE EXCLUDED.entity_resolved OR NOT telegram_peer.entity_resolved;

-- name: GetTelegramPeer :one
-- The peer's best-known identity, used by the live-message handler to fill a
-- sparse update before it stores the message.
SELECT user_id, username, first_name, last_name, phone
FROM telegram_peer
WHERE user_id = @user_id;

-- name: ListDistinctUnmatchedPeers :many
-- One row per peer with unmatched messages, carrying the peer's best-known
-- identity. A peer with no telegram_peer row comes back with no identity.
SELECT u.peer_user_id,
       p.username   AS peer_username,
       p.first_name AS peer_first_name,
       p.last_name  AS peer_last_name,
       p.phone      AS peer_phone
FROM (
    SELECT DISTINCT peer_user_id
    FROM telegram_message
    WHERE matched_contact_id IS NULL
      AND peer_user_id IS NOT NULL
      AND deleted_at IS NULL
) u
LEFT JOIN telegram_peer p ON p.user_id = u.peer_user_id
ORDER BY u.peer_user_id;

-- name: FindDistinctUnmatchedPeerUserIDsByUsername :many
-- Peers with unmatched messages whose best-known username is the given
-- handle, compared case-insensitively.
SELECT p.user_id AS peer_user_id, p.username AS peer_username
FROM telegram_peer p
WHERE LOWER(p.username) = LOWER(@username::text)
  AND EXISTS (
      SELECT 1 FROM telegram_message m
      WHERE m.peer_user_id = p.user_id
        AND m.matched_contact_id IS NULL
        AND m.deleted_at IS NULL
  )
ORDER BY p.user_id;

-- name: FindDistinctUnmatchedPeerUserIDsByPhone :many
-- Peers with unmatched messages whose best-known phone is the given phone.
-- telegram_peer.phone is stored raw from MTProto (typically digits only);
-- contact_method value_normalized is E.164 with a leading '+'. Compare on
-- digits only.
SELECT p.user_id AS peer_user_id, p.username AS peer_username
FROM telegram_peer p
WHERE regexp_replace(p.phone, '[^0-9]', '', 'g') = regexp_replace(@phone::text, '[^0-9]', '', 'g')
  AND EXISTS (
      SELECT 1 FROM telegram_message m
      WHERE m.peer_user_id = p.user_id
        AND m.matched_contact_id IS NULL
        AND m.deleted_at IS NULL
  )
ORDER BY p.user_id;
