-- revert_call's reads of the CRM. X-- only caller.

-- name: CountContactHoldings :one
-- What a contact holds beyond its own row: methods, notes, live
-- interactions, a household membership, and accepted or proposed assertions
-- that name it. revert_call soft-deletes a contact its call created only when
-- every count is zero, so nothing added to it since is hidden with it.
SELECT
    (SELECT COUNT(*) FROM contact_method m WHERE m.contact_id = sqlc.arg(id)::uuid)::bigint AS methods,
    (SELECT COUNT(*) FROM note n WHERE n.contact_id = sqlc.arg(id)::uuid)::bigint AS notes,
    (SELECT COUNT(*) FROM interaction i WHERE i.contact_id = sqlc.arg(id)::uuid AND i.deleted_at IS NULL)::bigint AS interactions,
    (SELECT COUNT(*) FROM household_member h WHERE h.contact_id = sqlc.arg(id)::uuid)::bigint AS households,
    (SELECT COUNT(*) FROM assertion a
     WHERE (a.subject_node_id = sqlc.arg(id)::uuid OR a.object_node_id = sqlc.arg(id)::uuid)
       AND a.status IN ('accepted', 'proposed'))::bigint AS facts;
