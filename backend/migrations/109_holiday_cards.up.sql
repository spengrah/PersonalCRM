-- Holiday cards: households, their mailing addresses, and per-year card state.
--
-- A household is the only place a mailing address is stored. A contact belongs
-- to at most one household: household_member is keyed by contact_id, so a
-- second membership for the same contact is a primary-key violation. A
-- household may have no members.
--
-- holiday_card holds one row per household and year. sending is the user's
-- Sending switch for that year, NULL when they never set it; sent and received
-- are I sent and They sent. holiday_card_effective derives the rest on read, so
-- no job copies rows into a new year: planned is the switch, or else whether the
-- household was sent a card the year before, and effective Sending is I sent or
-- planned, so I sent implies Sending without storing a choice.
--
-- The unused home_address predicate leaves the catalog, so the household is
-- the only home for an address. No code path writes it; any assertion that
-- names it is deleted with its provenance first, because assertion.predicate_key
-- references predicate(key).

BEGIN;

CREATE TABLE household (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    envelope_name TEXT NOT NULL CHECK (btrim(envelope_name) <> ''),
    address_1 TEXT NOT NULL DEFAULT '',
    address_2 TEXT NOT NULL DEFAULT '',
    city TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT '',
    zip TEXT NOT NULL DEFAULT '',
    country TEXT NOT NULL DEFAULT '',
    -- A household "has an address" when it has at least Address 1 and City.
    -- Every reader takes the rule from this column.
    has_address BOOLEAN NOT NULL GENERATED ALWAYS AS (btrim(address_1) <> '' AND btrim(city) <> '') STORED,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_household_envelope_name_lower ON household (lower(envelope_name));

CREATE TABLE household_member (
    contact_id UUID PRIMARY KEY REFERENCES contact(id) ON DELETE CASCADE,
    household_id UUID NOT NULL REFERENCES household(id) ON DELETE CASCADE
);

CREATE INDEX idx_household_member_household ON household_member (household_id);

-- sending is the user's Sending switch for the year: NULL when the user has
-- not touched it. sent and received are I sent and They sent.
CREATE TABLE holiday_card (
    household_id UUID NOT NULL REFERENCES household(id) ON DELETE CASCADE,
    year INTEGER NOT NULL CHECK (year BETWEEN 1900 AND 9999),
    sending BOOLEAN,
    sent BOOLEAN NOT NULL DEFAULT FALSE,
    received BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (household_id, year)
);

-- One row per household and year that is on that year's list: the household
-- has a holiday_card row for the year, or was sent a card the year before.
-- planned is the Sending switch when the user set it, else whether the
-- household was sent a card the year before. sending is planned or I sent, so
-- a household marked I sent always reads as Sending, and unmarking it returns
-- Sending to the switch or the default. Every reader of Sending reads it here.
CREATE VIEW holiday_card_effective AS
SELECT
    y.household_id,
    y.year,
    -- I sent, else planned: NULLIF turns an unmarked I sent into "no answer".
    COALESCE(NULLIF(cur.sent, FALSE), cur.sending, prev.sent, FALSE) AS sending,
    COALESCE(cur.sending, prev.sent, FALSE) AS planned,
    cur.sending AS sending_choice,
    COALESCE(cur.sent, FALSE) AS sent,
    COALESCE(cur.received, FALSE) AS received
FROM (
    SELECT household_id, year FROM holiday_card
    UNION
    SELECT household_id, year + 1 FROM holiday_card WHERE sent
) y
LEFT JOIN holiday_card cur ON cur.household_id = y.household_id AND cur.year = y.year
LEFT JOIN holiday_card prev ON prev.household_id = y.household_id AND prev.year = y.year - 1;

-- Soft-deleting a contact removes its household membership. A soft delete is
-- an UPDATE, which fires no ON DELETE CASCADE, so the trigger covers every
-- path that sets deleted_at: DeleteContact, a merge's source, or admin SQL.
CREATE FUNCTION drop_household_member_on_contact_soft_delete()
RETURNS TRIGGER AS $$
BEGIN
    DELETE FROM household_member WHERE contact_id = NEW.id;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER contact_soft_delete_drops_household_member
    AFTER UPDATE OF deleted_at ON contact
    FOR EACH ROW
    WHEN (OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL)
    EXECUTE FUNCTION drop_household_member_on_contact_soft_delete();

DELETE FROM assertion_provenance WHERE assertion_id IN (
    SELECT id FROM assertion WHERE predicate_key = 'home_address');
UPDATE assertion SET superseded_by = NULL WHERE superseded_by IN (
    SELECT id FROM assertion WHERE predicate_key = 'home_address');
DELETE FROM assertion WHERE predicate_key = 'home_address';
UPDATE predicate SET inverse_predicate = NULL WHERE inverse_predicate = 'home_address';
DELETE FROM predicate WHERE key = 'home_address';

COMMIT;
