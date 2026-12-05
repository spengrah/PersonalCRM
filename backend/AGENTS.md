# Backend Rules

Follow [core rules](../.agents/rules/core.md).

- Order deterministically: every `ORDER BY` ends in a unique tie-breaker. Decide null and empty-string semantics on purpose.
- When updating one JSONB metadata key, preserve the others.
- Publish transaction-bound events before the mutation; commit before an external HTTP call. Start River with the root context.

Read the relevant entries in [backend troubleshooting](../.agents/guides/backend-troubleshooting.md) when changing SQL or schema, repositories, OAuth or sync providers, transactions, or integration-test infrastructure. For contact deletion or merge, derived fields, migrations, or cross-layer contracts, also read the [change checklist](../.agents/guides/change-checklist.md).
