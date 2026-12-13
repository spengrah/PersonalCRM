-- Households, their members, and per-year holiday card state (migration 109).

-- name: CreateHousehold :one
INSERT INTO household (envelope_name, address_1, address_2, city, state, zip, country)
VALUES (sqlc.arg(envelope_name), sqlc.arg(address_1), sqlc.arg(address_2), sqlc.arg(city),
        sqlc.arg(state), sqlc.arg(zip), sqlc.arg(country))
RETURNING *;

-- name: UpdateHousehold :one
UPDATE household SET
    envelope_name = sqlc.arg(envelope_name),
    address_1 = sqlc.arg(address_1),
    address_2 = sqlc.arg(address_2),
    city = sqlc.arg(city),
    state = sqlc.arg(state),
    zip = sqlc.arg(zip),
    country = sqlc.arg(country),
    updated_at = NOW()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: UpdateHouseholdAddress :one
UPDATE household SET
    address_1 = sqlc.arg(address_1),
    address_2 = sqlc.arg(address_2),
    city = sqlc.arg(city),
    state = sqlc.arg(state),
    zip = sqlc.arg(zip),
    country = sqlc.arg(country),
    updated_at = NOW()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: GetHousehold :one
SELECT * FROM household WHERE id = sqlc.arg(id);

-- name: LockHousehold :one
-- Serializes writers of one household's card rows and membership.
SELECT id FROM household WHERE id = sqlc.arg(id) FOR UPDATE;

-- name: GetHouseholdForContact :one
-- The household a live contact belongs to.
SELECT h.* FROM household h
JOIN household_member m ON m.household_id = h.id
JOIN live_contact c ON c.id = m.contact_id
WHERE m.contact_id = sqlc.arg(contact_id);

-- name: ListHouseholdMembers :many
-- The live contacts of the given households, ordered by name.
SELECT m.household_id, c.id AS contact_id, c.full_name, c.location
FROM household_member m
JOIN live_contact c ON c.id = m.contact_id
WHERE m.household_id = ANY(sqlc.arg(household_ids)::uuid[])
ORDER BY m.household_id, lower(c.full_name), c.id;

-- name: LockLiveContacts :many
-- Locks the live contacts among the given ids, in id order, and returns them.
-- A membership write holds these locks, so a soft delete or merge of one of
-- the contacts waits for it, or has committed and leaves the contact out.
SELECT id, full_name FROM contact
WHERE id = ANY(sqlc.arg(contact_ids)::uuid[]) AND deleted_at IS NULL
ORDER BY id
FOR UPDATE;

-- name: LockHolidayCardYearHouseholds :many
-- Locks, in id order, every household with card state for the year or the
-- year before: the households Mark all sent can change. SetCard takes the
-- same household lock, so the two never overwrite each other.
SELECT id FROM household
WHERE id IN (SELECT household_id FROM holiday_card WHERE year IN (sqlc.arg(year)::int, sqlc.arg(year)::int - 1))
ORDER BY id
FOR UPDATE;

-- name: AddHouseholdMembers :exec
-- Puts each listed live contact in the household, moving it out of any other
-- household it belonged to.
INSERT INTO household_member (contact_id, household_id)
SELECT c.id, sqlc.arg(household_id) FROM live_contact c
WHERE c.id = ANY(sqlc.arg(contact_ids)::uuid[])
ON CONFLICT (contact_id) DO UPDATE SET household_id = EXCLUDED.household_id
WHERE household_member.household_id <> EXCLUDED.household_id;

-- name: RemoveHouseholdMembersNotIn :exec
DELETE FROM household_member
WHERE household_id = sqlc.arg(household_id)
  AND NOT (contact_id = ANY(sqlc.arg(contact_ids)::uuid[]));

-- name: TransferHouseholdMembershipForMerge :exec
-- A merge carries the source's membership to the target when the target has
-- none. Otherwise the target keeps its own, and the source's row goes when the
-- source is soft-deleted.
UPDATE household_member src SET contact_id = sqlc.arg(target_contact_id)
WHERE src.contact_id = sqlc.arg(source_contact_id)
  AND NOT EXISTS (SELECT 1 FROM household_member tgt WHERE tgt.contact_id = sqlc.arg(target_contact_id));

-- name: SearchHouseholds :many
-- Households whose envelope name or a live member's name contains the term.
SELECT DISTINCT h.id, h.envelope_name, lower(h.envelope_name) AS sort_key
FROM household h
LEFT JOIN household_member m ON m.household_id = h.id
LEFT JOIN live_contact c ON c.id = m.contact_id
WHERE h.envelope_name ILIKE '%' || sqlc.arg(term)::text || '%'
   OR c.full_name ILIKE '%' || sqlc.arg(term)::text || '%'
ORDER BY sort_key, h.id
LIMIT sqlc.arg(row_limit);

-- name: SearchContactsWithHousehold :many
-- Live contacts whose name contains the term, with the household each
-- belongs to, if any.
SELECT c.id, c.full_name, h.id AS household_id, h.envelope_name
FROM live_contact c
LEFT JOIN household_member m ON m.contact_id = c.id
LEFT JOIN household h ON h.id = m.household_id
WHERE c.full_name ILIKE '%' || sqlc.arg(term)::text || '%'
ORDER BY lower(c.full_name), c.id
LIMIT sqlc.arg(row_limit);

-- name: ListRelatedContactsForHousehold :many
-- Live contacts outside the household that a member is related to by a
-- current accepted partner_of, parent_of or child_of edge. relation names what
-- the related contact is to the member. child_of is stored as parent_of with
-- the ends swapped, so both orientations of parent_of are read.
SELECT DISTINCT
    member.id AS member_id,
    member.full_name AS member_name,
    other.id AS contact_id,
    other.full_name,
    (CASE
        WHEN a.predicate_key = 'partner_of' THEN 'partner_of'
        WHEN a.predicate_key = 'parent_of' AND a.subject_node_id = member.id THEN 'child_of'
        WHEN a.predicate_key = 'parent_of' THEN 'parent_of'
        WHEN a.predicate_key = 'child_of' AND a.subject_node_id = member.id THEN 'parent_of'
        ELSE 'child_of'
    END)::text AS relation
FROM household_member m
JOIN live_contact member ON member.id = m.contact_id
JOIN assertion a ON (a.subject_node_id = member.id OR a.object_node_id = member.id)
JOIN live_contact other ON other.id = (CASE WHEN a.subject_node_id = member.id THEN a.object_node_id ELSE a.subject_node_id END)
WHERE m.household_id = sqlc.arg(household_id)
  AND a.predicate_key IN ('partner_of', 'parent_of', 'child_of')
  AND a.status = 'accepted'
  AND a.knowledge_to IS NULL
  AND (a.valid_from IS NULL OR a.valid_from <= sqlc.arg(now))
  AND (a.valid_to IS NULL OR a.valid_to > sqlc.arg(now))
  AND NOT EXISTS (
      SELECT 1 FROM household_member mine
      WHERE mine.contact_id = other.id AND mine.household_id = m.household_id
  )
ORDER BY member.full_name, other.full_name, relation;

-- name: ListHolidayCardYear :many
-- The households on one year's list, with last year's card state.
SELECT
    h.id, h.envelope_name, h.address_1, h.address_2, h.city, h.state, h.zip, h.country, h.has_address,
    e.sending, e.sent, e.received,
    COALESCE(prev.sent, FALSE)::boolean AS last_year_sent,
    COALESCE(prev.received, FALSE)::boolean AS last_year_received
FROM holiday_card_effective e
JOIN household h ON h.id = e.household_id
LEFT JOIN holiday_card_effective prev ON prev.household_id = e.household_id AND prev.year = e.year - 1
WHERE e.year = sqlc.arg(year)
ORDER BY lower(h.envelope_name), h.id;

-- name: GetHolidayCardEffective :one
-- One household's effective card state for a year. No row means the household
-- is not on that year's list.
SELECT * FROM holiday_card_effective
WHERE household_id = sqlc.arg(household_id) AND year = sqlc.arg(year);

-- name: ListHouseholdCardHistory :many
-- One household's card state for every year up to the given one, newest first.
SELECT * FROM holiday_card_effective
WHERE household_id = sqlc.arg(household_id) AND year <= sqlc.arg(through_year)
ORDER BY year DESC;

-- name: UpsertHolidayCard :exec
INSERT INTO holiday_card (household_id, year, sending, sent, received)
VALUES (sqlc.arg(household_id), sqlc.arg(year), sqlc.narg(sending), sqlc.arg(sent), sqlc.arg(received))
ON CONFLICT (household_id, year) DO UPDATE SET
    sending = EXCLUDED.sending,
    sent = EXCLUDED.sent,
    received = EXCLUDED.received,
    updated_at = NOW();

-- name: MarkAllHolidayCardsSent :execrows
-- Marks I sent on every household among the given ids that is Sending for
-- the year and has an address. The caller passes the households it locked.
INSERT INTO holiday_card (household_id, year, sending, sent)
SELECT e.household_id, e.year, TRUE, TRUE
FROM holiday_card_effective e
JOIN household h ON h.id = e.household_id
WHERE e.year = sqlc.arg(year) AND e.sending AND h.has_address AND NOT e.sent
  AND e.household_id = ANY(sqlc.arg(household_ids)::uuid[])
ON CONFLICT (household_id, year) DO UPDATE SET sending = TRUE, sent = TRUE, updated_at = NOW();
