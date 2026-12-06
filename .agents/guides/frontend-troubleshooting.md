# Frontend Troubleshooting

Load the entries relevant to the task or observed symptom. Paths in backticks are relative to the repository root. Essential rules remain in [frontend/AGENTS.md](../../frontend/AGENTS.md).

## Common Gotchas

| Mistake | Fix |
| --- | --- |
| `git add path/[id]/file` fails | Quote the path: `git add "path/[id]/file"` (zsh treats brackets as a glob and errors with "no matches found") |
| Building multi-step wizard modals | Use a single-view scrollable modal with every step visible |
| Hand-rolling contact-list URL params (sort/order/search/filters) | Build all list URL state through `frontend/src/lib/contact-list-params.ts` (`parseListContext`, `buildContactListUrl`, `buildContactDetailUrl`). Never build a `URLSearchParams` for list context inline; a param one builder drops breaks the list↔detail round trip without an error |
| E2E `getByText` in strict mode with non-unique values | Use `.first()` or scope to the row when the database may hold several matches |
| `bunx playwright test` directly fails with 401 | Use `make test-e2e-local` or `make test-e2e`, which set up API keys and environment |
| E2E parallel workers see each other's candidates in import/link modal | The resolver modal is keyed by candidate id, so clicking your own prefixed card opens your own candidate. Assert it with `expectModalCandidate(page, name)`. The "X of Y" pager counts every worker's candidates, so never assert Y; to reach a second own candidate with the modal open, use the modal's Prev/Next buttons |
| New API module endpoint paths | Include `/api/v1` in the path passed to `apiClient`; it adds no prefix |
| `leading-7` + `truncate` on a heading clips descenders (y, g, j, p, q) | Use `leading-normal` on truncated text |
| React Query hooks in child components | Move them to the parent so queries load in parallel; hooks in children mount in sequence and create a waterfall |
| E2E sort test comparing row positions with DATE columns | Accelerated cadences collapse contact_by dates to the same day. Assert the request params (`page.waitForResponse` with `sort=field&order=direction`), not row order |
| One-time action query params (e.g., `?action=edit`) left in URL | Clear them with `router.replace()` in a mount-only `useEffect` after reading them, or a refresh re-triggers the action |
| Portal dropdown without ARIA attributes | Add `aria-label`, `aria-haspopup="menu"` and `aria-expanded` on the trigger, and `role="menu"` on the dropdown container |
| Adding `role="menuitem"` without updating tests | `getByRole('button')` no longer matches an element with `role="menuitem"`; change E2E selectors to `getByRole('menuitem')` |
| Adding `aria-label` to buttons with text content | `aria-label` replaces the text as the accessible name, so `getByRole('button', { name: 'Previous' })` breaks once `aria-label="Go to previous page"` is added |
| E2E `waitForResponse` for param removal | When removing a URL param (resetting a filter), the response can arrive before the listener is set up. Assert visibility instead |
| Capturing a tour's post-mutation state right after `waitForApi` | The response arrives before the DOM re-renders (about 515ms for the dashboard's overdue widget). A capture in that window pairs the pre-mutation UI with the post-mutation response, and the judge reports a false regression with real citations. Wait for the rendered consequence (`page.waitForFunction` on a row gone or a count moved) with a timeout, and record whether it happened in `fields` (`targetStillListed`, `reflectedWithinMs`). Do not throw on timeout: the judge must receive the capture to grade a real regression |
