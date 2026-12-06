-- Drop the Telegram peer-identity table. telegram_message keeps the identity
-- each message carried, which the earlier readers derive identity from.
BEGIN;
DROP TABLE IF EXISTS telegram_peer;
COMMIT;
