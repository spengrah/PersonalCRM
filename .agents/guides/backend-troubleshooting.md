# Backend Troubleshooting

Load the entries relevant to the task or observed symptom. Paths in backticks are relative to the repository root. Essential rules remain in [backend/AGENTS.md](../../backend/AGENTS.md).

## Common Gotchas

| Mistake | Fix |
| --- | --- |
| Docs naming an old Go version | Search `go1\.2[0-9]\.` and match `backend/go.mod` |
| String concatenation for OAuth redirect params | Build every redirect query with `url.Values{}.Encode()` to prevent injection |
| SQL query without ORDER BY for the "unsorted" case | Always give a deterministic order; database order varies and breaks list navigation |
| Replacing JSONB metadata wholesale on update | Read the existing metadata, change the keys you own, write it back; a wholesale write drops other keys |
| Inserting a row whose FK parent ID comes from the request | Check the parent exists first (the repository `Get` returns `db.ErrNotFound`, which maps to 404). No repository maps `pgerrcode.ForeignKeyViolation`, so a missing parent returns 500, and the FK accepts a soft-deleted parent |
| Using UUID for external source references | Use TEXT; only GCal uses UUIDs, and Todoist IDs are alphanumeric |
| Adding a struct field used in existing methods | Initialize it in every test factory (`newTestProvider`, `newTestProviderWithExternal`, and the rest), or tests panic on a nil pointer |
| `DESC NULLS FIRST` on a date sort | Use `NULLS LAST` in both directions so NULLs stay at the end |
| Todoist REST `close` used for cleanup | `POST /tasks/{id}/close` completes the task and triggers `handleTaskCompletion` on the next sync; `DELETE /tasks/{id}` removes it. Cleanup scripts use DELETE |
| Todoist Sync API incremental responses include completed/deleted items | The response carries every changed item, including `Checked: true` and `IsDeleted: true`; matching logic must skip them |
| Test cleanup soft-deletes rows in an upserted table | Upsert queries usually leave `deleted_at` set, so a later upsert in the run resurrects the row as a phantom. Hard-delete in integration-test cleanup (for example `DeleteExternalContactsBySourceIDPrefix`) |
| Integration sub-test reuses identifying names across `t.Run` blocks | Fuzzy trigram matching on a shared database lets two sub-tests with the same full_name pollute each other (the collision-gap rule fires on tied scores). Give each sub-test its own namespace (`synthetic.NewHarnessForNamespace`, or `migrationGenerator` with `syntheticNS(t)`) |
| Selecting top-N from a Go map | Map order is random, so equal scores swap between runs. Collect to a slice and `sort.Slice` with an explicit tie-breaker (score desc, then ID asc) |
| Treating LSP "compile error" diagnostics as real | LSP state lags after signature changes. Run `go build ./...` from `backend/`; if it passes, the diagnostics are stale |
| Multi-entity events sharing one `source_ref` on child rows | One event affecting N entities (a calendar event with N attendees gives N interactions) needs a per-entity `source_ref` such as `gcal:event-123:<contact-id>`, or rows 2 to N dedup against row 1 through the `(source, source_ref)` unique. The `(source, source_id)` dedup on `event` does not prevent this |
| Dedup time-window queries missing semantic dimensions | Time-window dedup queries (`FoldInteractionInWindow`) must match on every dimension that distinguishes two rows, not only entity and time. Interaction dedup once omitted `direction`, so an inbound reply within 30 minutes of an outbound message was dropped. When adding a semantic column to a table with dedup logic, update every time-window dedup query and unique constraint, and add a regression test for the false-positive case |
| Mutating state before publishing a tx-bound event | Inside a `pgx.Tx`, call `bus.PublishTx`, then mutate, then commit. The reverse order strands the event on publish failure: the retry sees the mutation committed and skips the publish |
| Holding `pgx.Tx` open across external HTTP calls in consumers | Commit the DB writes, then call external APIs (Todoist and others) in a post-commit closure. Network I/O inside the tx holds a pool connection and risks deadlocks |
| `river.Client.Start(ctx)` with a timeout-derived context | River stops fetching jobs without an error when its fetch-loop ctx cancels. Pass the root context, never `context.WithTimeout(...)`, in test harnesses too |
| `pgx.Tx` insert hitting a unique-violation aborts the outer tx | After a 23505, every further query in the tx fails with "current transaction is aborted". To recover from a concurrent-writer collision (for example on `idx_contact_task_followup_unique_live`), wrap the insert in a savepoint (`tx.Begin(ctx)`): commit it on success; on failure call `sp.Rollback(ctx)`, check `pgconn.PgError.Code == pgerrcode.UniqueViolation` with `ConstraintName`, and re-read state on the outer tx |
| `UpdateX` with `RETURNING *` but the caller discards the return | When the update changes columns a later decision reads (`state`, `external_task_id`), gate on the RETURNING row, not the pre-update read. Another worker can finalize the row in between. Write `updated, err := repo.UpdateXTx(...)` and branch on `updated.Field` |
| Plain GIN on a JSONB array queried with `LOWER()` | PostgreSQL cannot use `GIN(col jsonb_ops)` or `jsonb_path_ops` for `LOWER(elem->>'k') = LOWER($1)`, and a rewrite to `@>` drops case-insensitivity. Index a STRICT IMMUTABLE helper that lowercases the values (`USING GIN(jsonb_array_lower_values(col, 'key'))`) and query with `&& ARRAY[LOWER($1)]`. A JSONB index change usually needs query rewrites too |
| Changing the body of a function that backs a functional index | `CREATE OR REPLACE FUNCTION` accepts the new body and leaves the index holding values the old body computed. REINDEX every dependent index in the same migration |
| EXPLAIN ANALYZE with `SET enable_seqscan = off` | Measure without planner overrides. A forced plan proves only that the index can be used, not that it wins; on small tables a seq scan is faster. Re-run with the override off before claiming the index will be used in prod |
