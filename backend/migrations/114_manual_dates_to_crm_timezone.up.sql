-- Manual interactions given a date and no time read as that date in the CRM's
-- timezone (CAD-062).
--
-- Until 2026-12-16 the CRM read calendar days in UTC, and a manual interaction
-- given a date and no time was stored at 00:00 UTC that day: the Log
-- Interaction modal sent a picked date that way, and a date-only occurred_at
-- to POST /contacts/:id/interactions or log_interaction was parsed so. The CRM
-- now reads days in America/Chicago, where 00:00 UTC is 18:00 or 19:00 the day
-- before. This moves each such interaction to 00:00 of the same date in
-- America/Chicago, the time a date-only occurred_at takes now, so it reads as
-- the date it was given. A manual interaction at any other time keeps it.
--
-- A contact's last_contacted, last_interaction_at, last_outreach_at and
-- last_response_at that hold a moved interaction's old time take its new time,
-- and so do a task's synced_last_contacted and synced_last_outreach_at, so the
-- Todoist sync does not read the move as a new contact. Nothing is
-- recomputed: contact_by, awaiting_reply_until and follow-up due dates are
-- dates, and the new time has the same date in America/Chicago that the old
-- time had in UTC. interaction.recorded_at keeps its value, because the move
-- records no new effect, so a correction replays the interaction in the order
-- it was recorded. An interaction whose new time would be after now keeps its
-- time, since an interaction is never in the future.
--
-- Every conversion names its zone, so the result does not depend on the
-- session TimeZone.

BEGIN;

SET LOCAL crm.derived_writer = 'cadence';

CREATE TEMP TABLE manual_date_move AS
SELECT
    i.id,
    i.contact_id,
    i.occurred_at AS old_at,
    ((i.occurred_at AT TIME ZONE 'UTC')::date::timestamp AT TIME ZONE 'America/Chicago') AS new_at
FROM interaction i
WHERE i.source = 'manual'
  AND (i.occurred_at AT TIME ZONE 'UTC')::time = '00:00'
  AND ((i.occurred_at AT TIME ZONE 'UTC')::date::timestamp AT TIME ZONE 'America/Chicago') <= now();

ALTER TABLE interaction DISABLE TRIGGER set_interaction_recorded_at;

UPDATE interaction i
SET occurred_at = m.new_at
FROM manual_date_move m
WHERE i.id = m.id;

ALTER TABLE interaction ENABLE TRIGGER set_interaction_recorded_at;

-- One new time per contact and old time: every moved interaction with the same
-- old time has the same date, so the same new time.
CREATE TEMP TABLE manual_date_shift AS
SELECT DISTINCT contact_id, old_at, new_at FROM manual_date_move;

UPDATE contact c
SET
    last_contacted = COALESCE(
        (SELECT s.new_at FROM manual_date_shift s WHERE s.contact_id = c.id AND s.old_at = c.last_contacted),
        c.last_contacted),
    last_interaction_at = COALESCE(
        (SELECT s.new_at FROM manual_date_shift s WHERE s.contact_id = c.id AND s.old_at = c.last_interaction_at),
        c.last_interaction_at),
    last_outreach_at = COALESCE(
        (SELECT s.new_at FROM manual_date_shift s WHERE s.contact_id = c.id AND s.old_at = c.last_outreach_at),
        c.last_outreach_at),
    last_response_at = COALESCE(
        (SELECT s.new_at FROM manual_date_shift s WHERE s.contact_id = c.id AND s.old_at = c.last_response_at),
        c.last_response_at),
    updated_at = NOW()
WHERE EXISTS (
    SELECT 1 FROM manual_date_shift s
    WHERE s.contact_id = c.id
      AND s.old_at IN (c.last_contacted, c.last_interaction_at, c.last_outreach_at, c.last_response_at)
);

-- The sync writes these keys in RFC 3339; a value that does not parse is left
-- alone, as the sync itself ignores it.
WITH synced AS (
    SELECT
        t.id,
        t.contact_id,
        CASE WHEN pg_input_is_valid(t.metadata->>'synced_last_contacted', 'timestamptz')
             THEN (t.metadata->>'synced_last_contacted')::timestamptz END AS last_contacted,
        CASE WHEN pg_input_is_valid(t.metadata->>'synced_last_outreach_at', 'timestamptz')
             THEN (t.metadata->>'synced_last_outreach_at')::timestamptz END AS last_outreach_at
    FROM contact_task t
    WHERE t.contact_id IN (SELECT contact_id FROM manual_date_shift)
), moved AS (
    SELECT
        y.id,
        jsonb_strip_nulls(jsonb_build_object(
            'synced_last_contacted', to_char(lc.new_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
            'synced_last_outreach_at', to_char(lo.new_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
        )) AS keys
    FROM synced y
    LEFT JOIN manual_date_shift lc ON lc.contact_id = y.contact_id AND lc.old_at = y.last_contacted
    LEFT JOIN manual_date_shift lo ON lo.contact_id = y.contact_id AND lo.old_at = y.last_outreach_at
    WHERE lc.new_at IS NOT NULL OR lo.new_at IS NOT NULL
)
UPDATE contact_task t
SET metadata = t.metadata || m.keys
FROM moved m
WHERE t.id = m.id;

-- Dropped by name, not ON COMMIT, so sqlc, which reads migrations as the
-- schema, sees no table remain.
DROP TABLE manual_date_shift;
DROP TABLE manual_date_move;

COMMIT;
