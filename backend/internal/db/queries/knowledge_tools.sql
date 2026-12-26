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

-- name: FindContactsByFact :many
-- Live contacts holding at least one current accepted assertion whose value,
-- entity label/normalized name, or other contact's name matches pattern
-- (case-insensitive substring, ESCAPE '\'), optionally restricted to one
-- predicate key (checked from the contact's side, so symmetric and
-- inverse-paired person edges match under their presented predicate). Never
-- reads judgment, correction, non-curated, proposed, superseded, retracted, or
-- expired assertions, and never exposes soft-deleted contacts or deleted nodes
-- (MCP-031, KNW-019).
SELECT c.id, c.full_name, c.location,
       pm.id AS primary_method_id,
       pm.type AS primary_method_type,
       pm.value AS primary_method_value,
       pm.is_primary AS primary_method_is_primary
FROM live_contact c
JOIN node cn ON cn.id = c.id AND cn.deleted_at IS NULL
LEFT JOIN contact_method pm ON pm.contact_id = c.id AND pm.is_primary = TRUE
WHERE EXISTS (
    SELECT 1
    FROM assertion a
    JOIN predicate p ON p.key = a.predicate_key
    LEFT JOIN node ob ON ob.id = CASE
        WHEN a.subject_node_id = c.id THEN a.object_node_id
        ELSE a.subject_node_id
    END
    LEFT JOIN entity e ON e.node_id = ob.id
    LEFT JOIN live_contact oc ON oc.id = ob.id
    WHERE a.status = 'accepted'
      AND p.status = 'curated'
      AND p.subject_type = 'person'
      AND NOT p.correction
      AND NOT p.judgment
      AND (a.valid_from IS NULL OR a.valid_from <= sqlc.arg(now))
      AND (a.valid_to IS NULL OR a.valid_to > sqlc.arg(now))
      AND (
          a.subject_node_id = c.id
          OR (a.object_node_id = c.id AND (p.symmetric OR p.inverse_predicate IS NOT NULL))
      )
      AND (
          sqlc.narg(predicate)::text IS NULL
          OR (CASE
                  WHEN a.subject_node_id = c.id THEN a.predicate_key
                  ELSE COALESCE(p.inverse_predicate, a.predicate_key)
              END) = sqlc.narg(predicate)::text
      )
      AND (
          (a.object_node_id IS NULL AND (
              (a.value_text IS NOT NULL AND a.value_text ILIKE sqlc.arg(pattern)::text ESCAPE '\')
              OR (a.value_date IS NOT NULL AND to_char(a.value_date, 'YYYY-MM-DD') ILIKE sqlc.arg(pattern)::text ESCAPE '\')
              OR (a.value_num IS NOT NULL AND a.value_num::text ILIKE sqlc.arg(pattern)::text ESCAPE '\')
              OR (a.value_bool IS NOT NULL AND (
                  (a.value_bool = TRUE AND LOWER(sqlc.arg(raw_query)::text) = 'true')
                  OR (a.value_bool = FALSE AND LOWER(sqlc.arg(raw_query)::text) = 'false')
              ))
          ))
          OR (a.object_node_id IS NOT NULL AND ob.id IS NOT NULL AND ob.deleted_at IS NULL AND (
              (ob.type = 'person' AND oc.id IS NOT NULL AND oc.full_name ILIKE sqlc.arg(pattern)::text ESCAPE '\')
              OR (ob.type <> 'person' AND (
                  ob.canonical_label ILIKE sqlc.arg(pattern)::text ESCAPE '\'
                  OR (e.normalized_name IS NOT NULL AND e.normalized_name ILIKE sqlc.arg(pattern)::text ESCAPE '\')
              ))
          ))
      )
)
ORDER BY LOWER(c.full_name) ASC, c.full_name ASC, c.id ASC
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- name: ListMatchingContactFacts :many
-- The current accepted assertions that matched FindContactsByFact for a page
-- of contact_ids, presented from each contact's side in deterministic order.
SELECT c.id AS contact_id,
       a.id,
       (CASE
            WHEN a.subject_node_id = c.id THEN a.predicate_key
            ELSE COALESCE(p.inverse_predicate, a.predicate_key)
        END)::text AS predicate_key,
       a.object_node_id,
       a.value_text, a.value_num, a.value_date, a.value_bool,
       COALESCE(CASE
            WHEN a.object_node_id IS NULL THEN ''
            WHEN ob.type = 'person' THEN oc.full_name
            ELSE ob.canonical_label
        END, '')::text AS object_label,
       oc.id AS object_contact_id,
       a.valid_from, a.valid_to, a.created_at
FROM live_contact c
JOIN node cn ON cn.id = c.id AND cn.deleted_at IS NULL
JOIN assertion a ON (
    a.subject_node_id = c.id
    OR a.object_node_id = c.id
)
JOIN predicate p ON p.key = a.predicate_key
LEFT JOIN node ob ON ob.id = CASE
    WHEN a.subject_node_id = c.id THEN a.object_node_id
    ELSE a.subject_node_id
END
LEFT JOIN entity e ON e.node_id = ob.id
LEFT JOIN live_contact oc ON oc.id = ob.id
WHERE c.id = ANY(sqlc.arg(contact_ids)::uuid[])
  AND a.status = 'accepted'
  AND p.status = 'curated'
  AND p.subject_type = 'person'
  AND NOT p.correction
  AND NOT p.judgment
  AND (a.valid_from IS NULL OR a.valid_from <= sqlc.arg(now))
  AND (a.valid_to IS NULL OR a.valid_to > sqlc.arg(now))
  AND (
      a.subject_node_id = c.id
      OR (a.object_node_id = c.id AND (p.symmetric OR p.inverse_predicate IS NOT NULL))
  )
  AND (
      sqlc.narg(predicate)::text IS NULL
      OR (CASE
              WHEN a.subject_node_id = c.id THEN a.predicate_key
              ELSE COALESCE(p.inverse_predicate, a.predicate_key)
          END) = sqlc.narg(predicate)::text
  )
  AND (
      (a.object_node_id IS NULL AND (
          (a.value_text IS NOT NULL AND a.value_text ILIKE sqlc.arg(pattern)::text ESCAPE '\')
          OR (a.value_date IS NOT NULL AND to_char(a.value_date, 'YYYY-MM-DD') ILIKE sqlc.arg(pattern)::text ESCAPE '\')
          OR (a.value_num IS NOT NULL AND a.value_num::text ILIKE sqlc.arg(pattern)::text ESCAPE '\')
          OR (a.value_bool IS NOT NULL AND (
              (a.value_bool = TRUE AND LOWER(sqlc.arg(raw_query)::text) = 'true')
              OR (a.value_bool = FALSE AND LOWER(sqlc.arg(raw_query)::text) = 'false')
          ))
      ))
      OR (a.object_node_id IS NOT NULL AND ob.id IS NOT NULL AND ob.deleted_at IS NULL AND (
          (ob.type = 'person' AND oc.id IS NOT NULL AND oc.full_name ILIKE sqlc.arg(pattern)::text ESCAPE '\')
          OR (ob.type <> 'person' AND (
              ob.canonical_label ILIKE sqlc.arg(pattern)::text ESCAPE '\'
              OR (e.normalized_name IS NOT NULL AND e.normalized_name ILIKE sqlc.arg(pattern)::text ESCAPE '\')
          ))
      ))
  )
ORDER BY c.id ASC, predicate_key ASC, a.created_at ASC, a.id ASC;
