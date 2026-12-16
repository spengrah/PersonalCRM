-- Reverses 113. A change row naming a note, an interaction or an entity cannot satisfy
-- 111's entity check, and dropping mcp_call.reverts would lose which call a
-- revert reversed, so the down migration refuses to run while either exists
-- rather than delete from the call log, which is kept without expiry. Calls
-- written between 113 and its reversal lose records_creations, so a later
-- 113 marks them as written before creations were recorded and revert_call
-- refuses them.

BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM mcp_change WHERE entity IN ('note', 'interaction', 'entity')) THEN
        RAISE EXCEPTION 'mcp_change holds note, interaction or entity rows; 113 cannot be reversed without deleting change log rows';
    END IF;
    IF EXISTS (SELECT 1 FROM mcp_call WHERE reverts IS NOT NULL) THEN
        RAISE EXCEPTION 'mcp_call holds revert_call rows; 113 cannot be reversed without losing which call each reversed';
    END IF;
END $$;

DROP INDEX idx_mcp_call_reverts;
ALTER TABLE mcp_call DROP COLUMN reverts;
ALTER TABLE mcp_call DROP COLUMN records_creations;

ALTER TABLE mcp_change DROP CONSTRAINT mcp_change_entity_check;
ALTER TABLE mcp_change ADD CONSTRAINT mcp_change_entity_check
    CHECK (entity IN ('contact', 'contact_method', 'assertion', 'household', 'household_member', 'holiday_card'));

COMMIT;
