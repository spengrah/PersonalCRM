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
-- A write replaces the stored identity when its rank is at least the stored
-- rank (UpsertTelegramPeer, the table's one writer, states the rank):
--   1. an authoritative identity (a full tg.User the source carried, written
--      verbatim with empty fields included; a reduced tg.User is sparse)
--      outranks any sparse one, and among authoritative identities the one
--      the app received later wins;
--   2. among sparse identities, one with a username outranks one without, then
--      phone, then first name, then last name, then the one received later.
-- Receipt order is observed_seq, a value of telegram_peer_observation_seq that
-- the source takes when it receives the data. It does not depend on any clock,
-- so changing time acceleration cannot reorder identities.

BEGIN;

CREATE SEQUENCE telegram_peer_observation_seq;

CREATE TABLE telegram_peer (
    user_id BIGINT PRIMARY KEY,
    username TEXT,
    first_name TEXT,
    last_name TEXT,
    phone TEXT,
    -- True when the identity came from a full tg.User the source carried.
    entity_resolved BOOLEAN NOT NULL,
    -- When the app received the identity, as a telegram_peer_observation_seq
    -- value: a larger value was received later.
    observed_seq BIGINT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_telegram_peer_username_lower ON telegram_peer (LOWER(username))
    WHERE username IS NOT NULL AND username <> '';

-- Fill from the stored messages with GetPeerEntityByUserID's ordering, so
-- every reader sees the identity it saw before this migration. Each filled
-- row takes a sequence value below every value a later receipt takes.
INSERT INTO telegram_peer (user_id, username, first_name, last_name, phone, entity_resolved, observed_seq)
SELECT best.peer_user_id, best.peer_username, best.peer_first_name, best.peer_last_name, best.peer_phone,
       best.peer_entity_resolved, nextval('telegram_peer_observation_seq')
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
