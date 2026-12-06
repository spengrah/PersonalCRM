-- Queries on telegram_peer, the one home of each Telegram peer's best-known
-- identity (migration 108). Sparse enrichment, startup batch matching and
-- Telegram rematch read peer identity only through these queries.

-- name: NextTelegramPeerObservation :one
-- Takes the next receipt-order value. A source takes one when it receives
-- identity data, before it writes that data, so the order of receipt and not
-- the order of writing decides between two identities.
SELECT nextval('telegram_peer_observation_seq')::bigint AS observed_seq;

-- name: UpsertTelegramPeer :exec
-- The one writer of telegram_peer. The incoming identity replaces the stored
-- one when its rank is at least the stored rank, compared left to right:
-- authoritative over sparse; among authoritative identities the later
-- received; then a username, a phone, a first name and a last name (blank
-- counts as absent); then the later received. So an authoritative identity is
-- kept verbatim, empty fields included, and a sparse write never replaces it
-- (TGM-017). observed_seq is the receipt-order value the source took when it
-- received the identity; a write that gives none is ordered when written.
INSERT INTO telegram_peer (
    user_id, username, first_name, last_name, phone, entity_resolved, observed_seq, updated_at
) VALUES (
    @user_id, @username, @first_name, @last_name, @phone, @entity_resolved,
    COALESCE(sqlc.narg(observed_seq)::bigint, nextval('telegram_peer_observation_seq')), NOW()
)
ON CONFLICT (user_id) DO UPDATE SET
    username = EXCLUDED.username,
    first_name = EXCLUDED.first_name,
    last_name = EXCLUDED.last_name,
    phone = EXCLUDED.phone,
    entity_resolved = EXCLUDED.entity_resolved,
    observed_seq = EXCLUDED.observed_seq,
    updated_at = NOW()
WHERE ROW(
    EXCLUDED.entity_resolved,
    CASE WHEN EXCLUDED.entity_resolved THEN EXCLUDED.observed_seq ELSE 0 END,
    COALESCE(EXCLUDED.username, '') <> '',
    COALESCE(EXCLUDED.phone, '') <> '',
    COALESCE(EXCLUDED.first_name, '') <> '',
    COALESCE(EXCLUDED.last_name, '') <> '',
    EXCLUDED.observed_seq
) >= ROW(
    telegram_peer.entity_resolved,
    CASE WHEN telegram_peer.entity_resolved THEN telegram_peer.observed_seq ELSE 0 END,
    COALESCE(telegram_peer.username, '') <> '',
    COALESCE(telegram_peer.phone, '') <> '',
    COALESCE(telegram_peer.first_name, '') <> '',
    COALESCE(telegram_peer.last_name, '') <> '',
    telegram_peer.observed_seq
);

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
