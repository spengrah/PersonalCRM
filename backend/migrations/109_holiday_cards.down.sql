-- Reverses 109. The home_address catalog row comes back as migration 066
-- seeded it; assertions the up migration deleted do not. Dropping the tables
-- would lose every household's address and card history, so the down
-- migration refuses while any household exists.

BEGIN;

-- The lock holds off a first household insert that the check would not see.
LOCK TABLE household IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM household) THEN
        RAISE EXCEPTION 'refusing to drop households: % household rows hold mailing addresses and card history; export or delete them first',
            (SELECT count(*) FROM household);
    END IF;
END
$$;

DROP TRIGGER contact_soft_delete_drops_household_member ON contact;
DROP FUNCTION drop_household_member_on_contact_soft_delete();
DROP VIEW holiday_card_effective;
DROP TABLE holiday_card;
DROP TABLE household_member;
DROP TABLE household;

INSERT INTO predicate (
    key, kind, subject_type, object_type, value_type, cardinality, "symmetric",
    temporal_profile, base_rate_days, typical_duration_days,
    default_salience, default_review_policy, proposition_bucket, status, description
) VALUES
    ('home_address', 'fact', 'person', NULL, 'text', 'single', FALSE, 'mutable', 2190, NULL, 45, 'auto-if-confident', 'year', 'curated', 'Person''s home address')
ON CONFLICT (key) DO NOTHING;

COMMIT;
