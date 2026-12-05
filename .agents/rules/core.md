# Core Rules

These rules apply to all AI agents working on this project. They hold only what no check can decide. Checks enforce the rest: golangci-lint (`.golangci.yml`, `.golangci.forward.yml`), the static tests in `backend/tests/*static_test.go`, the ESLint rules in `frontend/eslint-rules/`, `scripts/hooks/repo-hygiene-check.sh`, the pre-push checks in `.agents/pre-push.json`, and the workflows in `.github/workflows/`. A failing check's message states its rule.

## Architecture

- **A layer exists where it earns its keep.** The write path is `Handler → Service → Repository → sqlc → PostgreSQL`. Anything with business logic, multi-repository orchestration, or a transaction goes in a service. A handler may call a repository directly when a service would only forward the call.
- **Service dependencies are required.** Every dependency is a constructor input, and the constructor panics when one is nil; no method checks whether a dependency is set. A feature that can be off gets an explicit disabled implementation, chosen in the composition root, never a nil dependency. Convert an existing service when a change already rewrites its construction.
- **Soft deletes fire no cascade.** `UPDATE ... SET deleted_at` does not trigger `ON DELETE CASCADE`, so a soft-deleted parent's rows stay. Every query filters `deleted_at IS NULL`. A child-table read that joins `contact` only for liveness selects from the `live_contact` view, which hides a soft-deleted contact's rows; `contact.sql`'s own queries filter `contact` directly. Where no view hides the children, the soft delete marks them too (`IngestService.handleMeetingNoteDeleted` does this for a session's interactions).
- **Never modify a migration's statements after it merges.** Write a new migration. Test both the up and the down migration, then discard the transition tests: prove the down migration, data backfills, and refusal guards in a test you run locally and do not commit, and record what you ran and the result in the PR body. Commit tests only for schema the code relies on going forward (constraints, indexes, views).

## Code quality

Keep solutions simple and direct. Do not add unrequested features. Search for related defects to understand impact; fix those within the task's scope and report unrelated cleanup separately. Do not expand a narrow fix into a repository-wide refactor.

When changing shared contracts, database semantics, generators, or verification tooling, read the relevant entries in the [change checklist](../guides/change-checklist.md). When changing product behavior, read `spec/README.md` and the relevant domain spec, and follow its [maintenance rule](../../spec/README.md#maintenance-rule).

### Second-order verification

Seed, fixture, and harness code is verification layer. A test of it is second-order and presumed unnecessary.

One thing overcomes the presumption: a silent failure there would make first-order tests pass vacuously. Diagnostics never count.

1. If this fixture broke silently, would any currently-passing test become meaningless?
2. No → delete it. The consuming test is the verification.
3. Yes → add the smallest assertion that catches the lie, in the lane that gates a merge.
4. Never add a guard whose own correctness requires a further guard.

A second-order test that does not gate a merge is deleted — unless it qualifies above, in which case move it into the gating lane.

### Ephemeral second-order verification

When adding or changing a gate or guard, prove it rejects bad input, then delete the temporary proof. This does not require mutation testing for every application change.

Write the second-order test — the injected defect, the mutation, the probe — run it, confirm it turns red, discard it. Keep mutants outside the repository (`/tmp`, `go test -overlay`) so nothing is committed by accident. Record in the PR body: the defect injected, the command run, and the exit code observed. Commit nothing.

### Proportionality

Before adding a permanent gate (lint rule, CI step, hook phase, guard script):

1. Name the concrete failure it prevents.
2. Determine whether that failure is already impossible — a type, an enum's `default:` arm, a compile error, a runtime `unknown X` error.
3. If the only remaining risk is stale documentation or comments, do a one-time audit instead: record the hit list and per-occurrence justification in the PR body, and commit no machinery. A one-time audit needs no test.
4. If the gate plus its test exceeds the code it guards, drop the gate.
5. Measure runtime and state the required tools, services, and environment. For a pre-push gate, explain why the check must block a push rather than a merge, and how it fits the roughly 30-second warm-checkout hook budget. Record this evidence in the PR description.

A gate whose self-test needs its own falsification is the wrong tool.

## Testing

- Test changed behavior and meaningful regression risks, in proportion to the change. Documentation, formatting, and mechanical edits do not automatically require new tests.
- Unit tests for business logic, integration tests for database operations, E2E for user flows.
- Run focused tests for the changed behavior; broaden for shared or high-risk changes. Pre-push runs static checks only; tests run in CI, and required CI suites gate merging. Report verification you deferred to CI.
- Do not rerun a successful check unless its source, test, configuration, dependency, or environment inputs changed, or new evidence warrants it.
- Run `make test-e2e` only for the full suite (CI, or when asked). For the affected behavior, run `make test-e2e-local PLAYWRIGHT_GREP='...'`.

### Writing tests

These rules govern new and substantially rewritten tests; an existing test converts only when a change already rewrites it. Each serves one of the suite's goals, and reviewers enforce them ([code-review.md](code-review.md)).

The goals:

1. **Proof:** every behavior the product promises has a test that fails when it breaks, cited to its spec ID.
2. **Gating:** regressions are caught before merge.
3. **Fidelity:** the repository's own code runs against real PostgreSQL; fakes stand in only for what cannot run, and for injected failures.
4. **Independence:** tests are parallel-safe and deterministic.
5. **Speed:** the gating lanes stay cheap enough to run on every PR.
6. **One way:** each kind of test plumbing has one home, so an agent copying the nearest example copies the right one.

The rules:

- **Cite the behavior the assertions exercise** (Proof), following the [citation rules](../../spec/README.md#test--behavior-citations).
- **The proving test gates a merge** (Gating). The test that proves a spec behavior runs in a lane that `.github/workflows/ci.yml` runs on every pull request. The nightly slow lane (`make test-integration-slow`) holds only extra coverage whose measured cost outweighs catching its regression a day late; cost alone never moves a behavior's last proving test there. To route a test to the slow lane, call `testsupport.RequireLongTests(t)` in it and give it a name that `BACKEND_SLOW_TESTS_REGEX` in the `Makefile` matches.
- **Fake only what a test cannot run** (Fidelity). Fake third-party APIs and their clients, the network, the clock, and a failure the real dependency cannot produce on demand. The repository's own repositories and services run against real PostgreSQL; a fake of the repository's own code exists only to inject a failure. When a failure matters, assert its outcome (retried, skipped, rolled back, or mapped to a status), not only that an error came back. Tests supply every service dependency.
- **Test production code, not a copy of it** (Fidelity). Reach unexported logic from a same-package test or through an exported entry point; never copy it into a test.
- **Build domain state with the synthetic toolkit** (One way). When a test needs reusable domain state, build it with `synthetic/factory` in a unit test or the replay harness (`synthetic.NewHarnessForNamespace`) in an integration test, and extend the toolkit when it cannot express that state. A small repository fixture and a same-package test of unexported logic stay as they are: the harness cannot be imported from the packages it depends on.
- **Isolate by namespace, or by a clone when the database is the state** (Independence). On a shared package database, scope every read and assertion to the test's own namespace, never to a database-wide count. Open a per-test clone (`newIsolatedRiverTestDB`) when correctness depends on database-wide state: a database-wide count or delete, a fixed ID, a singleton table, or a started River client. A synthetic-harness test opens nothing: the harness runs on a clone of the test's own.
- **Isolate E2E specs by prefix and declared seeds** (Independence). An E2E spec seeds through `testApi.seedBehavior` and builds the identifying strings of rows it creates through the product from `testApi.prefix`, so its cleanup finds them and its assertions read only its own rows. Use serial mode (`test.describe.configure({ mode: 'serial' })`) only to order the tests of one file when a sibling test changes shared state the file reads, and the global lock (`acquireGlobalLock`) for a singleton that several files change. How-to: `frontend/tests/e2e/helpers/test-api.ts`.

## Git and review

- Use conventional branch names (feat/, fix/, refactor/, docs/, test/, chore/), unless the workflow or tool creating the branch prescribes its own. Commit logical units of work, not partial changes.
- All PRs target `develop`. Merge into `develop` autonomously once required CI passes and the workflow that produced the PR calls for the merge, such as an arc's landing after its gates.
- `main` is production. Never commit or open a PR against it. Promotion (`make promote`) requires human approval; never promote autonomously.
- Review by [code-review.md](code-review.md).
