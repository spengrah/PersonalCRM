-- revert_call: an agent reverses one of its own earlier write calls.
--
-- mcp_change gains the entities note, interaction and entity, so a change
-- row can name a note, an interaction or a knowledge entity a call created,
-- and a notepad body a call appended to. The entity check constraint stays the database's one copy of
-- the change entities the mcp package defines.
--
-- mcp_call.records_creations says whether the call's change rows record the
-- rows it created. Every row written before this migration says false, and
-- every row written after it says true, so revert_call refuses a call made
-- before creations were recorded rather than leave its created rows behind.
--
-- mcp_call.reverts names the call a revert_call call reversed. The unique
-- index makes a second reversal of one call fail at commit, whatever reads
-- it raced with.

BEGIN;

ALTER TABLE mcp_change DROP CONSTRAINT mcp_change_entity_check;
ALTER TABLE mcp_change ADD CONSTRAINT mcp_change_entity_check
    CHECK (entity IN ('contact', 'contact_method', 'assertion', 'household', 'household_member', 'holiday_card', 'note', 'interaction', 'entity'));

ALTER TABLE mcp_call ADD COLUMN records_creations BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE mcp_call ALTER COLUMN records_creations SET DEFAULT TRUE;

ALTER TABLE mcp_call ADD COLUMN reverts UUID REFERENCES mcp_call(id);
CREATE UNIQUE INDEX idx_mcp_call_reverts ON mcp_call (reverts) WHERE reverts IS NOT NULL;

COMMIT;
