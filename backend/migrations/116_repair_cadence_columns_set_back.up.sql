-- Cadence columns a backdated manual entry set back (CAD-063).
--
-- Until CAD-063, a manual interaction, logged in the Log Interaction modal or
-- by an agent's log_interaction, wrote the cadence columns unconditionally: one
-- older than the contact's latest interaction set last_contacted,
-- last_interaction_at, last_response_at and last_outreach_at back to its time,
-- rescheduled contact_by from it, and set awaiting_reply_until back for an
-- outbound. This moves each live contact's column that is earlier than what
-- effective participation derives forward to that value: the latest effective
-- participation of the column's directions, as the delete recompute's
-- aggregate (ComputeContactDatesAfterDelete) reads it, with outbound and
-- mutual for last_outreach_at and inbound and mutual for the other three. A
-- column at or after that value keeps it.
--
-- The other fields follow the delete recompute's rules for a contact whose
-- last_contacted moved (decideContactByAfterDelete), and never move back:
--
--   - contact_by becomes the date the cadence derives from the new
--     last_contacted when it is the date the cadence gave for the old one
--     (created_at when that was empty), as ContactByIsDerived reads it: in
--     the CRM's timezone, or in UTC for a date written before the backend
--     image set TZ unless a skip is in effect or it is the date the user set
--     directly (CAD-010). Any other date is an override and stays.
--   - A skip in effect is withdrawn, and undo no longer offered (CAD-045,
--     CAD-047); its contact_by is an override and stays.
--   - awaiting_reply_until moves forward to the date the awaiting-reply
--     window gives the new last_outreach_at. An empty one stays empty: a skip
--     or the user's confirmation ended that wait.
--   - A task's synced_last_contacted and synced_last_outreach_at that held a
--     changed column's old value, to the second, take its new value, so the
--     Todoist sync does not read the repair as a new contact.
--
-- The cadence intervals and awaiting-reply windows are one-time snapshots of
-- cadence.ProductionCadenceConfig (days x 24 hours) and the WatchdogConfig
-- defaults in backend/internal/config/config.go, as migrations 082 and 084
-- took them. The CRM's timezone is named once below, as a literal, as
-- migration 114 names it. Every conversion names its zone, so the result does
-- not depend on the session TimeZone.

BEGIN;

SET LOCAL crm.derived_writer = 'cadence';

CREATE TEMP TABLE cadence_repair (
    contact_id uuid PRIMARY KEY,
    old_last_contacted timestamptz,
    new_last_contacted timestamptz,
    new_last_interaction_at timestamptz,
    new_last_response_at timestamptz,
    old_last_outreach_at timestamptz,
    new_last_outreach_at timestamptz,
    new_contact_by date,
    new_awaiting_reply_until date,
    clear_skip boolean NOT NULL
);

INSERT INTO cadence_repair
WITH derived AS (
    SELECT
        e.contact_id,
        MAX(e.occurred_at) FILTER (WHERE e.direction IN ('inbound', 'mutual')) AS non_outbound,
        MAX(e.occurred_at) FILTER (WHERE e.direction IN ('outbound', 'mutual')) AS outreach
    FROM effective_participation e
    GROUP BY e.contact_id
), projected AS (
    SELECT
        c.id AS contact_id,
        c.created_at,
        c.last_contacted AS old_last_contacted,
        GREATEST(c.last_contacted, d.non_outbound) AS new_last_contacted,
        GREATEST(c.last_interaction_at, d.non_outbound) AS new_last_interaction_at,
        GREATEST(c.last_response_at, d.non_outbound) AS new_last_response_at,
        c.last_outreach_at AS old_last_outreach_at,
        GREATEST(c.last_outreach_at, d.outreach) AS new_last_outreach_at,
        c.last_interaction_at AS old_last_interaction_at,
        c.last_response_at AS old_last_response_at,
        c.contact_by,
        c.contact_by_direct_set_value,
        c.last_skipped_at,
        c.awaiting_reply_until,
        CASE c.cadence
            WHEN 'weekly' THEN INTERVAL '168 hours'
            WHEN 'biweekly' THEN INTERVAL '336 hours'
            WHEN 'monthly' THEN INTERVAL '720 hours'
            WHEN 'quarterly' THEN INTERVAL '2160 hours'
            WHEN 'biannual' THEN INTERVAL '4320 hours'
            WHEN 'annual' THEN INTERVAL '8760 hours'
        END AS cadence_interval,
        CASE c.cadence
            WHEN 'weekly' THEN 3
            WHEN 'biweekly' THEN 5
            WHEN 'monthly' THEN 7
            WHEN 'quarterly' THEN 14
            WHEN 'biannual' THEN 21
            WHEN 'annual' THEN 21
        END AS window_days
    FROM contact c
    JOIN derived d ON d.contact_id = c.id
    WHERE c.deleted_at IS NULL
), moved AS (
    SELECT
        p.*,
        p.new_last_contacted IS DISTINCT FROM p.old_last_contacted AS contacted_moved,
        p.new_last_outreach_at IS DISTINCT FROM p.old_last_outreach_at AS outreach_moved,
        (p.last_skipped_at IS NOT NULL
         AND p.new_last_contacted IS DISTINCT FROM p.old_last_contacted) AS clear_skip
    FROM projected p
    WHERE p.new_last_contacted IS DISTINCT FROM p.old_last_contacted
       OR p.new_last_interaction_at IS DISTINCT FROM p.old_last_interaction_at
       OR p.new_last_response_at IS DISTINCT FROM p.old_last_response_at
       OR p.new_last_outreach_at IS DISTINCT FROM p.old_last_outreach_at
)
SELECT
    m.contact_id,
    m.old_last_contacted,
    m.new_last_contacted,
    m.new_last_interaction_at,
    m.new_last_response_at,
    m.old_last_outreach_at,
    m.new_last_outreach_at,
    CASE
        WHEN m.contacted_moved
         AND m.cadence_interval IS NOT NULL
         AND (m.contact_by IS NULL
              OR m.contact_by = ((COALESCE(m.old_last_contacted, m.created_at) + m.cadence_interval) AT TIME ZONE 'America/Chicago')::date
              OR (m.contact_by = ((COALESCE(m.old_last_contacted, m.created_at) + m.cadence_interval) AT TIME ZONE 'UTC')::date
                  AND m.last_skipped_at IS NULL
                  AND m.contact_by IS DISTINCT FROM m.contact_by_direct_set_value))
        THEN GREATEST(m.contact_by, ((m.new_last_contacted + m.cadence_interval) AT TIME ZONE 'America/Chicago')::date)
        ELSE m.contact_by
    END AS new_contact_by,
    CASE
        WHEN m.outreach_moved AND m.awaiting_reply_until IS NOT NULL AND m.window_days IS NOT NULL
        THEN GREATEST(m.awaiting_reply_until, (m.new_last_outreach_at AT TIME ZONE 'America/Chicago')::date + m.window_days)
        ELSE m.awaiting_reply_until
    END AS new_awaiting_reply_until,
    m.clear_skip
FROM moved m;

UPDATE contact c
SET
    last_contacted = r.new_last_contacted,
    last_interaction_at = r.new_last_interaction_at,
    last_response_at = r.new_last_response_at,
    last_outreach_at = r.new_last_outreach_at,
    contact_by = r.new_contact_by,
    awaiting_reply_until = r.new_awaiting_reply_until,
    last_skipped_at = CASE WHEN r.clear_skip THEN NULL ELSE c.last_skipped_at END,
    last_skipped_contact_by = CASE WHEN r.clear_skip THEN NULL ELSE c.last_skipped_contact_by END,
    last_skip_reason = CASE WHEN r.clear_skip THEN NULL ELSE c.last_skip_reason END,
    updated_at = NOW()
FROM cadence_repair r
WHERE c.id = r.contact_id;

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
    WHERE t.contact_id IN (SELECT contact_id FROM cadence_repair)
), moved AS (
    SELECT
        y.id,
        jsonb_strip_nulls(jsonb_build_object(
            'synced_last_contacted', CASE
                WHEN r.new_last_contacted IS DISTINCT FROM r.old_last_contacted
                 AND r.old_last_contacted >= y.last_contacted
                 AND r.old_last_contacted < y.last_contacted + interval '1 second'
                THEN to_char(r.new_last_contacted AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') END,
            'synced_last_outreach_at', CASE
                WHEN r.new_last_outreach_at IS DISTINCT FROM r.old_last_outreach_at
                 AND r.old_last_outreach_at >= y.last_outreach_at
                 AND r.old_last_outreach_at < y.last_outreach_at + interval '1 second'
                THEN to_char(r.new_last_outreach_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') END
        )) AS keys
    FROM synced y
    JOIN cadence_repair r ON r.contact_id = y.contact_id
)
UPDATE contact_task t
SET metadata = t.metadata || m.keys
FROM moved m
WHERE t.id = m.id
  AND m.keys <> '{}'::jsonb;

-- Dropped by name, not ON COMMIT, so sqlc, which reads migrations as the
-- schema, sees no table remain.
DROP TABLE cadence_repair;

COMMIT;
