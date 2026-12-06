-- Drop the Telegram peer-identity table and its receipt-order sequence.
-- telegram_message keeps the identity each message carried, which the earlier
-- readers derive identity from.
BEGIN;
DROP TABLE IF EXISTS telegram_peer;
DROP SEQUENCE IF EXISTS telegram_peer_observation_seq;
COMMIT;
