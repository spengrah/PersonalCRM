-- One home for each Telegram peer's best-known identity (TGM-017).
--
-- Dialog discovery writes the identity the dialog list carries for every
-- private dialog, inside or outside the backfill window, and every
-- telegram_message upsert writes the identity its message carried. Sparse
-- enrichment, startup batch matching and Telegram rematch read identity only
-- from here, so a peer whose message rows carry no identifiers is still
-- identified. telegram_message keeps its peer_* columns as the record of what
-- each message carried.
--
-- UpsertTelegramPeer, the table's one writer, applies two rules:
--   1. an authoritative identity (a full tg.User the source carried) is
--      written verbatim, empty fields included, and the later write wins;
--   2. a sparse identity (a reduced tg.User, or no tg.User) only fills fields
--      that are blank in a stored identity that is not authoritative, and
--      inserts a row when none exists; it never replaces an authoritative one.

BEGIN;

CREATE TABLE telegram_peer (
    user_id BIGINT PRIMARY KEY,
    username TEXT,
    first_name TEXT,
    last_name TEXT,
    phone TEXT,
    -- True when the identity came from a full tg.User the source carried.
    entity_resolved BOOLEAN NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_telegram_peer_username_lower ON telegram_peer (LOWER(username))
    WHERE username IS NOT NULL AND username <> '';

-- Fill from the stored messages with GetPeerEntityByUserID's ordering, so
-- every reader sees the identity it saw before this migration.
INSERT INTO telegram_peer (user_id, username, first_name, last_name, phone, entity_resolved)
SELECT best.peer_user_id, best.peer_username, best.peer_first_name, best.peer_last_name, best.peer_phone,
       best.peer_entity_resolved
FROM (
    SELECT DISTINCT ON (peer_user_id)
        peer_user_id, peer_username, peer_first_name, peer_last_name, peer_phone, peer_entity_resolved
    FROM telegram_message
    WHERE peer_user_id IS NOT NULL
      AND deleted_at IS NULL
    ORDER BY peer_user_id,
        peer_entity_resolved DESC,
        CASE WHEN peer_entity_resolved THEN sent_at END DESC NULLS LAST,
        CASE WHEN peer_username   IS NOT NULL AND peer_username   <> '' THEN 0 ELSE 1 END,
        CASE WHEN peer_phone      IS NOT NULL AND peer_phone      <> '' THEN 0 ELSE 1 END,
        CASE WHEN peer_first_name IS NOT NULL AND peer_first_name <> '' THEN 0 ELSE 1 END,
        CASE WHEN peer_last_name  IS NOT NULL AND peer_last_name  <> '' THEN 0 ELSE 1 END,
        sent_at DESC
) best;

COMMIT;
