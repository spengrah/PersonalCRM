-- Reverses 115. Without the count, revert_call would remove an agent's
-- interaction that another writer logged again since, so the down migration
-- refuses to run while an agent's interaction (source_ref mcp:<call id>)
-- holds a fold.

BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM interaction WHERE folded_logs > 0 AND source_ref LIKE 'mcp:%') THEN
        RAISE EXCEPTION 'an agent''s interaction holds a folded log; 115 cannot be reversed without letting revert_call remove it';
    END IF;
END $$;

ALTER TABLE interaction DROP COLUMN folded_logs;

COMMIT;
