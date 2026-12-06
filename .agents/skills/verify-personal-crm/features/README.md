# Feature notes

Each section names the seeded data that shows a feature, entry points the UI does not make obvious, and traps. Read locators, labels and routes in `frontend/src` and `backend/internal/api/handlers/*_routes.go`, and expected behavior in `spec/*.yaml`.

## Dashboard

- The `standard` world has overdue contacts, one of them awaiting a reply (`awaiting_reply: true` in `GET /api/v1/contacts/overdue`), so the caught-up state cannot be shown here.
- A failed skip shows nothing in the UI; find it in `api.jsonl`.
- Not reachable here: the `CAD-023` 1000-entry bound (the world seeds far fewer contacts), the `DSH-004` error state (needs a real backend failure), and `CAD-044` `cadence-task-follows` (needs Todoist).

## Contacts

- Pressing Enter in the search box does nothing, and every keystroke refetches. Wait for the expected row, not for one response.

## Birthdays

- The world seeds birthdays today (one with a year-less birthday, stored as year 1900), tomorrow and on February 29. Find them with `bin/psql -c "SELECT full_name, birthday FROM contact WHERE deleted_at IS NULL AND (EXTRACT(YEAR FROM birthday) = 1900 OR to_char(birthday, 'MM-DD') = '02-29')"`.
- The instance runs without time acceleration, so the page groups by the browser's local day. Near midnight the time zone moves contacts between groups; give a new birthday a date several days out.

## Imports

- The world seeds Google Contacts, Gmail, calendar and WhatsApp candidates, one method suggestion, one title-derived name group and two orphan meeting notes. List them with `bin/api GET '/api/v1/imports/suggestions?limit=20'` and `bin/api GET /api/v1/meeting-notes/needs-attention`. After resolving or dismissing the one method suggestion, relaunch to drive the other path.
- A paired Mac's notification opens `/imports?tab=interactions&session=<anarlog_session_id>`. Without a Mac, open that address directly; it is the entry point under test. `?tab=needs-attention` also opens the Interactions tab.
- The suggestions feed is paginated and re-sorted on every fetch. Find a candidate by its heading, not its position.
- After an import, link or ignore, the resolver dialog moves to the next candidate instead of closing (`IMP-028`).
- Result banners have no role and dismiss themselves after 5 seconds. Assert the text straight after the click, or rely on the database read.
- Do not click `Open Anarlog`: it is a `hyprnote://` link.

## Settings

- The world seeds one paired Mac. Uninstalling it revokes it until relaunch. Pairing a new Mac cannot complete without a Mac daemon; stop at the token.
- `api.jsonl` records a multipart upload, such as backup validation, as `request: null`.

## Interactions

- The world seeds the `IXN-080` chats (a 30-message group chat of three contacts, a 3-message chat and a 2-message chat) and the `IXN-076` threads, but no judgment run. To review a thread, first record a run with `bin/api POST /api/v1/test/judgment-runs '<json>'`; `frontend/tests/e2e/thread-page/helpers.ts` and `backend/internal/api/handlers/judgment_seed.go` show the body.
- The instance names no `DECISION_PRODUCTION_METHOD`, so every reply item reads `Not acting`, and the `live` and `suggested` states and their corrections (`IXN-086`) cannot be shown.
- To prove `IXN-085`, hold a save's response with `page.route` and then continue it. Delaying a real response is allowed; replacing one is not.
- A client-side move to another thread fires no `load` event: wait with `page.waitForURL(re, { waitUntil: 'commit' })`.
- Times show in the browser's time zone, so a run `from` at UTC midnight can read as the previous day.
- A rejected `POST /api/v1/test/judgment-runs` can leave an unfinished run. Relaunch for a clean run list.
- Only rows of kind `interaction` offer `More actions`; `message_burst` rows do not.
