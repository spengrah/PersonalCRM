-- Restores occurrence's review policy as migration 066 seeded it. Assertions
-- that landed accepted under 110 stay accepted.

UPDATE predicate SET default_review_policy = 'always-confirm' WHERE key = 'occurrence';
