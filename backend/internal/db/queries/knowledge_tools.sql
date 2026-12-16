-- The MCP knowledge tools' reads of the assertion store (KNW-092). The reads
-- leave out correction and judgment predicates: those hold the user's
-- corrections of interactions and the decision model's judgments, which no
-- MCP tool serves.

-- name: ListContactFacts :many
-- A contact's facts and edges for list_facts: the assertions whose subject is
-- the contact, and the edges whose object is the contact under a symmetric or
-- inverse-paired predicate, which the store keeps in canonical form with the
-- other end as subject. A row is current when it is accepted and its validity
-- holds at now. With include_history, superseded rows and accepted rows whose
-- validity ended by now come too. Both ends of a row are live nodes. Keyset
-- paging on (created_at, id).
SELECT a.id, a.subject_node_id, a.predicate_key, a.object_node_id,
       a.value_text, a.value_num, a.value_date, a.value_bool,
       a.valid_from, a.valid_to, a.status, a.created_at,
       p.symmetric, p.inverse_predicate
FROM assertion a
JOIN predicate p ON p.key = a.predicate_key
JOIN node sn ON sn.id = a.subject_node_id AND sn.deleted_at IS NULL
LEFT JOIN node ob ON ob.id = a.object_node_id
WHERE NOT p.correction AND NOT p.judgment
  AND (a.subject_node_id = sqlc.arg(contact_id)
       OR (a.object_node_id = sqlc.arg(contact_id) AND (p.symmetric OR p.inverse_predicate IS NOT NULL)))
  AND (a.object_node_id IS NULL OR ob.deleted_at IS NULL)
  AND (
    (a.status = 'accepted'
      AND (a.valid_from IS NULL OR a.valid_from <= sqlc.arg(now))
      AND (a.valid_to IS NULL OR a.valid_to > sqlc.arg(now)))
    OR (sqlc.arg(include_history)::boolean
      AND (a.status = 'superseded' OR (a.status = 'accepted' AND a.valid_to <= sqlc.arg(now))))
  )
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (a.created_at, a.id) > (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY a.created_at, a.id
LIMIT sqlc.arg(row_limit);

-- name: ListContactProposals :many
-- Proposed assertions about live contacts, oldest first, for list_proposals
-- and review_proposal, each with the contact it is about (side_id). A
-- proposal may be about its subject, and about the object of a symmetric or
-- inverse-paired edge, which the store keeps in canonical form with the other
-- end as subject. When contact_ids is empty, a proposal is about its subject.
-- Otherwise it is about whichever of those contacts is among contact_ids, its
-- subject when both are, so a proposal between two of them comes once. The
-- proposal's other end is a live node. proposal_id, when given, keeps that one proposal.
-- Keyset paging on (created_at, id).
SELECT a.id, a.subject_node_id, a.predicate_key, a.object_node_id,
       a.value_text, a.value_num, a.value_date, a.value_bool,
       a.valid_from, a.valid_to, a.created_at,
       p.symmetric, p.inverse_predicate,
       side.id AS side_id
FROM assertion a
JOIN predicate p ON p.key = a.predicate_key
JOIN node sn ON sn.id = a.subject_node_id AND sn.deleted_at IS NULL
LEFT JOIN node ob ON ob.id = a.object_node_id
JOIN LATERAL (
  SELECT lc.id
  FROM live_contact lc
  WHERE (lc.id = a.subject_node_id
         OR (lc.id = a.object_node_id AND (p.symmetric OR p.inverse_predicate IS NOT NULL)))
    AND CASE WHEN cardinality(sqlc.arg(contact_ids)::uuid[]) > 0
             THEN lc.id = ANY(sqlc.arg(contact_ids)::uuid[])
             ELSE lc.id = a.subject_node_id END
  ORDER BY lc.id = a.subject_node_id DESC
  LIMIT 1
) side ON TRUE
WHERE a.status = 'proposed'
  AND NOT p.correction AND NOT p.judgment
  AND (a.object_node_id IS NULL OR ob.deleted_at IS NULL)
  AND (sqlc.narg(proposal_id)::uuid IS NULL OR a.id = sqlc.narg(proposal_id))
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (a.created_at, a.id) > (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY a.created_at, a.id
LIMIT sqlc.arg(row_limit);

-- name: ListNodeLabels :many
-- The label of each live node among ids: a person node's live contact's id
-- and full name, and any other node's canonical label. A deleted node, or a
-- person node whose contact is not live, returns no row, so no tool names it
-- (KNW-019).
SELECT n.id, n.canonical_label, c.id AS contact_id, c.full_name AS contact_name
FROM node n
LEFT JOIN live_contact c ON c.id = n.id
WHERE n.id = ANY(sqlc.arg(ids)::uuid[])
  AND n.deleted_at IS NULL
  AND (n.type <> 'person' OR c.id IS NOT NULL);

-- name: ListAssertionProducerKinds :many
-- The producer kinds of an assertion's provenance, each once.
SELECT DISTINCT producer_kind FROM assertion_provenance
WHERE assertion_id = sqlc.arg(assertion_id)
ORDER BY producer_kind;

-- name: ListAssertionCallNotes :many
-- The newest notes of live contacts whose source_ref names a call whose
-- agent_session locator backs the assertion: the notes an MCP call wrote with
-- the evidence it asserted.
SELECT n.id, n.body, n.created_at
FROM note n
JOIN live_contact c ON c.id = n.contact_id
WHERE n.source_ref IN (
  SELECT ap.source_id FROM assertion_provenance ap
  WHERE ap.assertion_id = sqlc.arg(assertion_id) AND ap.source_kind = 'agent_session'
)
ORDER BY n.created_at DESC, n.id DESC
LIMIT sqlc.arg(row_limit);

-- name: TestInsertCallNote :one
-- Test-only: inserts a note as an MCP call writes one, its source_ref naming
-- the call, at a given time. Production code MUST NOT call this.
INSERT INTO note (contact_id, body, category, source_ref, created_at, updated_at)
VALUES (sqlc.arg(contact_id), sqlc.arg(body), 'note', sqlc.arg(source_ref), sqlc.arg(created_at), sqlc.arg(created_at))
RETURNING id;
