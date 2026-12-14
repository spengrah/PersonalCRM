-- An occurrence lands accepted by default (KNW-094). occurrence is not a
-- judgment predicate, so no confidence threshold gates it, and it is
-- multi-valued, so an accepted occurrence supersedes nothing. A writer that
-- wants review still sets ForceConfirm. Only this catalog row changes.

UPDATE predicate SET default_review_policy = 'auto-if-confident' WHERE key = 'occurrence';
