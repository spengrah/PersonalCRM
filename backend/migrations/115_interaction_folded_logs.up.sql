-- interaction.folded_logs counts the later logs the window dedup (ING-018)
-- folded into the row: a log with no source_ref that found this row of its
-- contact, source and direction within the window, and so wrote no row of
-- its own. The dedup and the count are one statement
-- (FoldInteractionInWindow), so a fold always leaves its count on the row.
--
-- revert_call compares an interaction its agent logged with the row stored
-- now, this count included, so it refuses to remove an interaction that
-- another writer logged again since (MCP-042.changed-since-refused). Rows
-- stored before this migration count 0: a fold before it left no trace.

BEGIN;

ALTER TABLE interaction ADD COLUMN folded_logs INTEGER NOT NULL DEFAULT 0
    CONSTRAINT interaction_folded_logs_nonnegative CHECK (folded_logs >= 0);

COMMIT;
