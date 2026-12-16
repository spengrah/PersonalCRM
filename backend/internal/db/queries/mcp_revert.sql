-- revert_call's reads of the CRM. X-- only caller.

-- name: CountContactHoldings :one
-- What a contact holds beyond its own row: methods, notes, interactions it
-- takes part in (effective participation, so an interaction a correction or
-- a revert removed is not counted), a household membership, the accepted or
-- proposed removals of it from an interaction (not_participant_in, a
-- correction list_facts does not show), and every other accepted or proposed
-- assertion that names it. revert_call soft-deletes a contact its call
-- created only when every count is zero, so nothing added to it since is
-- hidden with it.
SELECT
    (SELECT COUNT(*) FROM contact_method m WHERE m.contact_id = sqlc.arg(id)::uuid)::bigint AS methods,
    (SELECT COUNT(*) FROM note n WHERE n.contact_id = sqlc.arg(id)::uuid)::bigint AS notes,
    (SELECT COUNT(*) FROM effective_participation ep WHERE ep.contact_id = sqlc.arg(id)::uuid)::bigint AS interactions,
    (SELECT COUNT(*) FROM household_member h WHERE h.contact_id = sqlc.arg(id)::uuid)::bigint AS households,
    (SELECT COUNT(*) FROM assertion a
     WHERE a.subject_node_id = sqlc.arg(id)::uuid
       AND a.predicate_key = 'not_participant_in'
       AND a.status IN ('accepted', 'proposed'))::bigint AS removals,
    (SELECT COUNT(*) FROM assertion a
     WHERE (a.subject_node_id = sqlc.arg(id)::uuid OR a.object_node_id = sqlc.arg(id)::uuid)
       AND a.predicate_key <> 'not_participant_in'
       AND a.status IN ('accepted', 'proposed'))::bigint AS facts;
