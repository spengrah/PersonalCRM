# Behavior specs

The `spec/<domain>.yaml` files are the single source of truth for the application's intended behavior. Deterministic tests cite behavior IDs, `make spec-coverage` checks those citations, and `make qa-sanity` reads the intents through `frontend/tests/tours/judge/intent-catalog.ts`.

The checkers own the schema and every mechanical rule: `backend/internal/spec/` (parser, validator, coverage, drift) and `backend/cmd/spec-lint`, `backend/cmd/spec-coverage` and `backend/cmd/spec-drift`. Read their source or their error output for field shapes, enums, ID format, key charset, waiver placement and coverage categories. This README holds the judgment the checkers cannot make.

## Writing a behavior

A behavior is one durable intent with one `when`. Its `then` items are facets of that intent, each one independently checkable fact. If a `then` item deserves its own ID, it is a separate behavior. Write at the intent level, which survives a UI redesign, not one behavior per test assertion.

Pick the `type` by what kind of consumer cares:

- `business-logic`: domain rules observable through outcomes (state machines, computations).
- `api`: the HTTP contract (status codes, validation, response shapes).
- `ux`: what the user can see or do at a surface, stated without selectors or copy.
- `invariant`: an always-true cross-cutting property, such as soft-delete filtering or deterministic ordering.
- `data`: persistence and derived-data correctness (cascades, dedup, derived cache columns).
- `intent`: a high-level UX goal that `ux` behaviors serve, stated as one `statement`. Intents brief feature design and the UX sanity check. No deterministic test proves an intent.

Set `status` by what the app does, not by what it should do. `current` describes today's behavior. `proposed` describes behavior that does not fully hold today. If curation shows today's behavior is a bug, write the intended behavior as `proposed`; never enshrine a bug as `current`. A design mints its goal as a `proposed` intent and its intended `ux` behaviors as `proposed`; the implementation PR flips them to `current`.

Set `surface` by which deterministic-test layer proves the behavior: `ui` for a Playwright E2E test, `api` for a Go API or handler test, `none` for backend unit and integration tests. A browser-facing `ux` behavior is `ui`. A `ux` behavior of a non-browser surface (mac-daemon notifications, CLI flows) is `none`, since no browser test reaches it. Any other type is `ui` only if a `then` item asserts something a user sees in the browser.

Omit `given` when there is no meaningful precondition rather than writing filler.

Use `serves` to link a `ux` behavior or an intent to the intents it contributes to, across domains if needed. An intent may serve a broader intent. When you retire an intent, remove every `serves` edge into it in the same change.

Add a `waivers` entry only for the decision that a `then` item cannot be proven by its owning harness (E2E for `ui`, Go for `api`) and stays uncovered on purpose.

`provenance` records what the behavior was derived from (code symbols, test files, design documents). Set it once; nothing reads it and it may go stale.

`maturity` records how far a file's curation went: `draft` is agent-derived and unreviewed, `reviewed` passed the curation review below, and `ratified` has no defined criteria. No tool reads `maturity`; `settled` is what makes a surface's orphans block.

## Curation

Curate a file by adversarial review. A fresh-context reviewer audits the file for missing in-scope behaviors and for fidelity to code, including each `current`-versus-`proposed` and type-versus-surface choice, until no blocking finding remains. A cross-corpus pass then catches duplication, contradiction and boundary drift between files. Verify every behavior against code before you mark it `current`.

A PR may land one domain or several. Its description records what review rejected or rewrote.

## ID lifecycle

Assign IDs in increasing order per domain. Never reuse or renumber one; gaps are fine.

Edit in place when a change refines or extends the same intent (a cascade set grows, wording is clarified): the ID names the intent, and existing citations stay valid. Retire the old ID and mint a new one when a change reverses or replaces the intent ("deletes are soft" becomes "deletes are hard"): an in-place reversal would silently invalidate every citation of the old meaning.

A retired behavior keeps its full row, with a pointer in `notes` if something superseded it. A behavior that moves domains gets a new ID, and the old one is retired.

Behaviors carry no version or date fields. Git history is the version record.

## Test → behavior citations

A Go test or Playwright E2E spec cites the behavior it proves with a line comment alone on its line: `// spec: IMP-021` cites a whole behavior, and `// spec: CAL-019.contact-appended-each-matching` cites one `then` item by key. Comma-separate several references or stack several lines. The SSOT never points back at tests.

Write the marker only in `backend/**/*_test.go` and `frontend/tests/e2e/**/*.spec.ts`. `spec-coverage` reads no other file, so a marker in a Vitest test, for example, reads as coverage that no gate checks. Reference a behavior from an unscanned test in prose instead (`the overdue card (CAD-026) must not …`).

Place the marker next to the assertions that prove the behavior. A marker on the lines before `func TestXxx`, `test(...)` or `test.describe(...)` claims the whole test. A marker as the first line inside a `t.Run` or `test(...)` body claims that subtest. Prefer the subtest placement when only some subtests prove the behavior.

Prefer a keyed citation. A bare citation claims every `then` item, so use it only when the test proves every item, or for a `statement` behavior, which has no `then` list to key. A bare citation of a partly proven behavior marks unproven items covered and hides their orphans.

Cite a behavior only where the test's assertions prove it holds today. A generic framework-level contract (an unknown-id 404, a malformed-input 400) that no behavior owns carries no marker.

### Citing an item that has no key yet

A `then` item gets a key the first time something cites it by key or waives it. To cite or waive a plain-string item, convert it to a mapping:

```diff
       then:
-      - the row disappears from the overdue list
+      - key: row-leaves-overdue-list
+        text: the row disappears from the overdue list
```

A key is permanent, so name the claim, and keep any negation the item turns on (`no`, `not`, `never`, `without`). A key that reads as the opposite of its item is worse than no key. Renaming or deleting a key is a deliberate act that updates every citing test and every waiver in the same PR.

If a `spec-coverage` orphan line prints `<ID>.<key>`, the item already has a key: cite that reference as printed, and do not mint a second key. If it prints `<ID>[n] (no key yet)`, the reference is a location: convert item `n` as above, then cite the new key.

## Maintenance rule

A behavior-affecting app change updates the affected behaviors in `spec/<domain>.yaml` in the same PR, following the ID lifecycle above. `make spec-lint` and `make spec-coverage` check the result.
