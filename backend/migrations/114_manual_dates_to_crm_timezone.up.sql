-- Manual interactions given a date and no time read as that date in the CRM's
-- timezone (CAD-062).
--
-- Until the backend image set TZ (infra/images/backend.Dockerfile), the CRM
-- read calendar days in UTC, and a manual interaction given a date and no time
-- was stored at 00:00 UTC that day: the Log Interaction modal sent a picked
-- date that way, and a date-only occurred_at to POST /contacts/:id/interactions
-- or log_interaction was parsed so. In a zone behind UTC that time reads as the
-- evening before. This moves each such live interaction to 00:00 of the same
-- date in the zone TZ names, the time a date-only occurred_at takes now, so it
-- reads as the date it was given. The zone is named once below, as a literal,
-- because a migration cannot read the image's environment; it is the value TZ
-- held when this migration was written. A manual interaction at any other time
-- keeps it, and so does one whose new time would be after now, since an
-- interaction is never in the future. A soft-deleted interaction keeps its
-- time: no derived value reads it.
--
-- interaction.recorded_at keeps its value, because the move records no new
-- effect, so a correction replays the interaction in the order it was recorded.
--
-- A contact's last_contacted, last_interaction_at, last_response_at and
-- last_outreach_at that the move can change are set to what the delete
-- recompute derives (ComputeContactDatesAfterDelete): the latest effective
-- participation of the column's directions, up to the latest moved time that
-- passed the column, and never earlier than the column was, as the forward
-- writer only moves a column forward. A column the move can change is one at
-- or after a moved interaction's old time and before its new time. A task's
-- synced_last_contacted and synced_last_outreach_at that held a changed
-- column's old value, to the second, take its new value, so the Todoist sync
-- does not read the move as a new contact. contact_by, awaiting_reply_until
-- and follow-up due dates are kept: they are dates, the moved time has the
-- same date in the new zone that the old time had in UTC, and the delete
-- recompute's override guard reads a contact_by written in UTC as derived
-- (CAD-010). A later recompute adds the cadence's hours to the new time, so
-- an interval that spans the autumn clock change then gives a date one day
-- earlier (CAD-002).
--
-- Every conversion names its zone, so the result does not depend on the
-- session TimeZone.

BEGIN;

SET LOCAL crm.derived_writer = 'cadence';

CREATE TEMP TABLE manual_date_move (
    id uuid PRIMARY KEY,
    contact_id uuid NOT NULL,
    old_at timestamptz NOT NULL,
    new_at timestamptz NOT NULL
);

INSERT INTO manual_date_move (id, contact_id, old_at, new_at)
SELECT d.id, d.contact_id, d.old_at, d.new_at
FROM (
    SELECT
        i.id,
        i.contact_id,
        i.occurred_at AS old_at,
        ((i.occurred_at AT TIME ZONE 'UTC')::date::timestamp AT TIME ZONE 'America/Chicago') AS new_at
    FROM interaction i
    WHERE i.source = 'manual'
      AND i.deleted_at IS NULL
      AND (i.occurred_at AT TIME ZONE 'UTC')::time = '00:00'
) d
WHERE d.new_at <= now();

ALTER TABLE interaction DISABLE TRIGGER set_interaction_recorded_at;

UPDATE interaction i
SET occurred_at = m.new_at
FROM manual_date_move m
WHERE i.id = m.id;

ALTER TABLE interaction ENABLE TRIGGER set_interaction_recorded_at;

-- One row per contact column the move can change, with the value the delete
-- recompute's aggregate gives it now. The directions follow
-- ComputeContactDatesAfterDelete: outbound and mutual for last_outreach_at,
-- inbound and mutual for the other three.
CREATE TEMP TABLE manual_date_column (
    contact_id uuid NOT NULL,
    name text NOT NULL,
    old_value timestamptz NOT NULL,
    new_value timestamptz NOT NULL,
    PRIMARY KEY (contact_id, name)
);

INSERT INTO manual_date_column (contact_id, name, old_value, new_value)
WITH columns AS (
    SELECT c.id AS contact_id, v.name, v.value, v.directions
    FROM contact c
    CROSS JOIN LATERAL (VALUES
        ('last_contacted', c.last_contacted, ARRAY['inbound', 'mutual']),
        ('last_interaction_at', c.last_interaction_at, ARRAY['inbound', 'mutual']),
        ('last_response_at', c.last_response_at, ARRAY['inbound', 'mutual']),
        ('last_outreach_at', c.last_outreach_at, ARRAY['outbound', 'mutual'])
    ) AS v(name, value, directions)
    WHERE c.id IN (SELECT contact_id FROM manual_date_move)
), passed AS (
    SELECT k.contact_id, k.name, k.value, k.directions, MAX(m.new_at) AS up_to
    FROM columns k
    JOIN manual_date_move m
      ON m.contact_id = k.contact_id AND m.old_at <= k.value AND k.value < m.new_at
    GROUP BY k.contact_id, k.name, k.value, k.directions
)
SELECT
    p.contact_id,
    p.name,
    p.value AS old_value,
    GREATEST(p.value, (
        SELECT MAX(e.occurred_at)
        FROM effective_participation e
        WHERE e.contact_id = p.contact_id
          AND e.direction = ANY (p.directions)
          AND e.occurred_at <= p.up_to
    )) AS new_value
FROM passed p;

DELETE FROM manual_date_column WHERE new_value = old_value;

UPDATE contact c
SET
    last_contacted = COALESCE(
        (SELECT k.new_value FROM manual_date_column k WHERE k.contact_id = c.id AND k.name = 'last_contacted'),
        c.last_contacted),
    last_interaction_at = COALESCE(
        (SELECT k.new_value FROM manual_date_column k WHERE k.contact_id = c.id AND k.name = 'last_interaction_at'),
        c.last_interaction_at),
    last_response_at = COALESCE(
        (SELECT k.new_value FROM manual_date_column k WHERE k.contact_id = c.id AND k.name = 'last_response_at'),
        c.last_response_at),
    last_outreach_at = COALESCE(
        (SELECT k.new_value FROM manual_date_column k WHERE k.contact_id = c.id AND k.name = 'last_outreach_at'),
        c.last_outreach_at),
    updated_at = NOW()
WHERE c.id IN (SELECT contact_id FROM manual_date_column);

-- The sync writes these keys in RFC 3339, whole seconds (Format(time.RFC3339)
-- of the column), and compares the column truncated to the second, so a key
-- matches a column's old value at whole seconds. A value that does not parse
-- is left alone, as the sync itself ignores it.
WITH synced AS (
    SELECT
        t.id,
        t.contact_id,
        CASE WHEN pg_input_is_valid(t.metadata->>'synced_last_contacted', 'timestamptz')
             THEN (t.metadata->>'synced_last_contacted')::timestamptz END AS last_contacted,
        CASE WHEN pg_input_is_valid(t.metadata->>'synced_last_outreach_at', 'timestamptz')
             THEN (t.metadata->>'synced_last_outreach_at')::timestamptz END AS last_outreach_at
    FROM contact_task t
    WHERE t.contact_id IN (SELECT contact_id FROM manual_date_column)
), moved AS (
    SELECT
        y.id,
        jsonb_strip_nulls(jsonb_build_object(
            'synced_last_contacted', to_char(lc.new_value AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
            'synced_last_outreach_at', to_char(lo.new_value AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
        )) AS keys
    FROM synced y
    LEFT JOIN manual_date_column lc
      ON lc.contact_id = y.contact_id AND lc.name = 'last_contacted'
     AND lc.old_value >= y.last_contacted AND lc.old_value < y.last_contacted + interval '1 second'
    LEFT JOIN manual_date_column lo
      ON lo.contact_id = y.contact_id AND lo.name = 'last_outreach_at'
     AND lo.old_value >= y.last_outreach_at AND lo.old_value < y.last_outreach_at + interval '1 second'
    WHERE lc.new_value IS NOT NULL OR lo.new_value IS NOT NULL
)
UPDATE contact_task t
SET metadata = t.metadata || m.keys
FROM moved m
WHERE t.id = m.id;

-- Dropped by name, not ON COMMIT, so sqlc, which reads migrations as the
-- schema, sees no table remain.
DROP TABLE manual_date_column;
DROP TABLE manual_date_move;

COMMIT;
