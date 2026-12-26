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

-- name: CountLiveContacts :one
-- How many of the given ids name live contacts; the caller compares it with
-- the number it asked about.
SELECT COUNT(*) FROM live_contact WHERE id = ANY(sqlc.arg(contact_ids)::uuid[]);

-- name: LockLiveContact :one
-- Locks a live contact and returns its name. Creating a contact's first
-- household holds it, so two first writes for one contact make one household.
SELECT id, full_name FROM contact
WHERE id = sqlc.arg(id) AND deleted_at IS NULL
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
-- Households whose envelope name or a live member's name contains the term,
-- with the city and state the contact page's join search shows.
SELECT DISTINCT h.id, h.envelope_name, h.city, h.state, lower(h.envelope_name) AS sort_key
FROM household h
LEFT JOIN household_member m ON m.household_id = h.id
LEFT JOIN live_contact c ON c.id = m.contact_id
WHERE h.envelope_name ILIKE '%' || sqlc.arg(term)::text || '%'
   OR c.full_name ILIKE '%' || sqlc.arg(term)::text || '%'
ORDER BY sort_key, h.id
LIMIT sqlc.arg(row_limit);

-- name: SearchHouseholdsPage :many
-- Households whose envelope name or a live member's name contains the term,
-- ordered deterministically by envelope name then id, paged by limit and offset.
SELECT DISTINCT h.id, h.envelope_name, h.city, h.state, lower(h.envelope_name) AS sort_key
FROM household h
LEFT JOIN household_member m ON m.household_id = h.id
LEFT JOIN live_contact c ON c.id = m.contact_id
WHERE h.envelope_name ILIKE '%' || sqlc.arg(term)::text || '%'
   OR c.full_name ILIKE '%' || sqlc.arg(term)::text || '%'
ORDER BY sort_key, h.id
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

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
-- the ends swapped, so both orientations of parent_of are read. The related
-- contact's own household, when it has one, comes with it: adding the contact
-- moves it out of that household.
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
    END)::text AS relation,
    other_household.id AS other_household_id,
    other_household.envelope_name AS other_envelope_name
FROM household_member m
JOIN live_contact member ON member.id = m.contact_id
JOIN assertion a ON (a.subject_node_id = member.id OR a.object_node_id = member.id)
JOIN live_contact other ON other.id = (CASE WHEN a.subject_node_id = member.id THEN a.object_node_id ELSE a.subject_node_id END)
LEFT JOIN household_member other_member ON other_member.contact_id = other.id
LEFT JOIN household other_household ON other_household.id = other_member.household_id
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

-- name: PatchHolidayCard :exec
-- Applies a patch to a household's card row for a year in one statement; a
-- NULL field leaves that field as it is. Turning Sending off clears I sent.
INSERT INTO holiday_card AS hc (household_id, year, sending, sent, received)
VALUES (
    sqlc.arg(household_id), sqlc.arg(year), sqlc.narg(sending)::boolean,
    COALESCE(sqlc.narg(sent)::boolean, FALSE) AND sqlc.narg(sending)::boolean IS DISTINCT FROM FALSE,
    COALESCE(sqlc.narg(received)::boolean, FALSE)
)
ON CONFLICT (household_id, year) DO UPDATE SET
    sending = COALESCE(sqlc.narg(sending)::boolean, hc.sending),
    sent = CASE WHEN sqlc.narg(sending)::boolean IS FALSE THEN FALSE
                ELSE COALESCE(sqlc.narg(sent)::boolean, hc.sent) END,
    received = COALESCE(sqlc.narg(received)::boolean, hc.received),
    updated_at = NOW();

-- name: MarkAllHolidayCardsSent :execrows
-- Marks I sent on every household that is Sending for the year, has an
-- address and is not yet marked. It records no Sending choice.
INSERT INTO holiday_card (household_id, year, sent)
SELECT e.household_id, e.year, TRUE
FROM holiday_card_effective e
JOIN household h ON h.id = e.household_id
WHERE e.year = sqlc.arg(year) AND e.sending AND h.has_address AND NOT e.sent
ON CONFLICT (household_id, year) DO UPDATE SET sent = TRUE, updated_at = NOW();

-- name: MarkAllHolidayCardsSentReturning :many
-- Marks I sent on every household that is Sending for the year, has an
-- address and is not yet marked, returning each changed household and
-- whether its card row for the year was newly inserted. It records no
-- Sending choice.
WITH targets AS (
    SELECT
        e.household_id,
        h.envelope_name,
        (hc.household_id IS NULL)::boolean AS card_created
    FROM holiday_card_effective e
    JOIN household h ON h.id = e.household_id
    LEFT JOIN holiday_card hc ON hc.household_id = e.household_id AND hc.year = e.year
    WHERE e.year = sqlc.arg(year) AND e.sending AND h.has_address AND NOT e.sent
),
upserted AS (
    INSERT INTO holiday_card (household_id, year, sent)
    SELECT household_id, sqlc.arg(year), TRUE
    FROM targets
    ON CONFLICT (household_id, year) DO UPDATE SET sent = TRUE, updated_at = NOW()
    RETURNING household_id
)
SELECT t.household_id, t.envelope_name, t.card_created
FROM targets t
JOIN upserted u ON u.household_id = t.household_id
ORDER BY lower(t.envelope_name), t.household_id;

-- name: LockHousehold :one
-- Locks a household for the rest of the transaction and returns it, so a
-- write reads the values it replaces under the lock it updates them under.
SELECT * FROM household WHERE id = sqlc.arg(id) FOR UPDATE;

-- name: LockHouseholdMemberships :many
-- Locks the memberships of the given contacts and returns the household each
-- belongs to. A contact in no household has no row.
SELECT contact_id, household_id FROM household_member
WHERE contact_id = ANY(sqlc.arg(contact_ids)::uuid[])
ORDER BY contact_id
FOR UPDATE;

-- name: AddFirstHouseholdMemberships :many
-- Puts each listed live contact that belongs to no household in the
-- household, and returns the contacts it put there. A contact whose first
-- membership another transaction committed meanwhile is skipped, not moved,
-- so the caller can read the household it joined.
INSERT INTO household_member (contact_id, household_id)
SELECT c.id, sqlc.arg(household_id) FROM live_contact c
WHERE c.id = ANY(sqlc.arg(contact_ids)::uuid[])
ON CONFLICT (contact_id) DO NOTHING
RETURNING contact_id;

-- name: EnsureHolidayCard :execrows
-- Inserts a household's card row for a year with nothing stored, when it has
-- none, and reports whether it inserted one. Such a row puts the household on
-- the year's list in holiday_card_effective, as any card row does.
INSERT INTO holiday_card (household_id, year)
VALUES (sqlc.arg(household_id), sqlc.arg(year))
ON CONFLICT (household_id, year) DO NOTHING;

-- name: LockHolidayCard :one
-- Locks a household's card row for a year and returns its stored values.
SELECT * FROM holiday_card
WHERE household_id = sqlc.arg(household_id) AND year = sqlc.arg(year)
FOR UPDATE;

-- name: RemoveHouseholdMember :execrows
-- Takes a contact out of the household, when it belongs to it.
DELETE FROM household_member
WHERE contact_id = sqlc.arg(contact_id) AND household_id = sqlc.arg(household_id);

-- name: CountHouseholdMemberships :one
-- How many contacts, live or not, belong to the household.
SELECT COUNT(*) FROM household_member WHERE household_id = sqlc.arg(household_id);

-- name: ListHolidayCardYears :many
-- The years for which the household has a card row, each of which puts it
-- on that year's list.
SELECT year FROM holiday_card
WHERE household_id = sqlc.arg(household_id)
ORDER BY year;

-- name: DeleteHolidayCard :exec
-- Deletes a household's card row for a year.
DELETE FROM holiday_card WHERE household_id = sqlc.arg(household_id) AND year = sqlc.arg(year);

-- name: DeleteHousehold :exec
-- Deletes a household; its card rows and memberships go with it.
DELETE FROM household WHERE id = sqlc.arg(id);

-- name: SetHolidayCardStored :exec
-- Sets the stored values of a household's card row for a year, which must
-- exist, exactly as given: a NULL sending stores no Sending choice.
UPDATE holiday_card SET
    sending = sqlc.narg(sending)::boolean,
    sent = sqlc.arg(sent),
    received = sqlc.arg(received),
    updated_at = NOW()
WHERE household_id = sqlc.arg(household_id) AND year = sqlc.arg(year);
