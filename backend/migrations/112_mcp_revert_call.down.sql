-- Reverses 112. A change row naming a note or an interaction cannot satisfy
-- 111's entity check, so the down migration refuses to run while one exists
-- rather than delete the change log, which is kept without expiry.

BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM mcp_change WHERE entity IN ('note', 'interaction')) THEN
        RAISE EXCEPTION 'mcp_change holds note or interaction rows; 112 cannot be reversed without deleting change log rows';
    END IF;
END $$;

DROP INDEX idx_mcp_call_reverts;
ALTER TABLE mcp_call DROP COLUMN reverts;
ALTER TABLE mcp_call DROP COLUMN records_creations;

ALTER TABLE mcp_change DROP CONSTRAINT mcp_change_entity_check;
ALTER TABLE mcp_change ADD CONSTRAINT mcp_change_entity_check
    CHECK (entity IN ('contact', 'contact_method', 'assertion', 'household', 'household_member', 'holiday_card'));

COMMIT;
