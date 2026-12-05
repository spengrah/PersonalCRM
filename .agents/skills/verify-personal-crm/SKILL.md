---
name: verify-personal-crm
description: Launch an isolated, seeded Personal CRM instance (Go API + Next.js web UI) from this checkout and drive it with Playwright to prove a change works the way a user sees it, capturing screenshots, API traffic, a trace and database state. Use when asked to verify, demo, screenshot or prove a frontend or backend behavior in the real app, rather than through unit, integration or E2E tests.
---

# Verify Personal CRM

This skill starts a private copy of the web UI and API from the current checkout, on its own ports and its own database seeded with the synthetic `standard` world. It does not cover the Mac daemon or the `crm-admin` CLI. Each script in `bin/` and `lib/pw.mjs` documents what it does in its header.

```bash
V=.agents/skills/verify-personal-crm
$V/bin/launch                                   # ~1 min warm; prints the URLs when ready
$V/bin/run create-contact $V/examples/create-contact.mjs   # runs bin/doctor first
$V/bin/psql -c "SELECT ..."                     # read-only
$V/bin/cleanup                                  # evidence in .agents/log/verify/runs/ survives
```

## Drive

Write an ES module that imports `lib/pw.mjs`, and run it with `bin/run <label> <script.mjs>`. Start from `examples/create-contact.mjs`. Locate elements by role and accessible name, label, placeholder or `data-testid`, as the E2E specs do; read the locators in `frontend/src`.

`lib/pw.mjs` accepts and logs every native dialog, blocks requests to other hosts, and fails the run on a request that triggers an external sync or sets time acceleration. A script that registers its own `dialog` listener handles dialogs itself.

`bin/api <METHOD> <path> [json]` calls the backend with the API key. Use it for reads and for setup the UI cannot reach, never to perform the behavior under proof.

Every seeded name starts with `synth-standard-`. Find contacts through the UI or `bin/api GET /api/v1/contacts?search=...` rather than hardcoding names. Give the records you create a unique whole-word marker (the example uses `Verify <stamp> Person`) so they never collide with seeded records or earlier runs.

## Proof standards

- Take the expected outcome from `spec/<domain>.yaml` by behavior ID, not from the E2E specs. Read the behavior's `waivers` before proving it here. Name the IDs you proved in the report.
- Exercise the real user path: navigate, click and type as a user would. Do not call the API or the `/api/v1/test/*` seeding routes to perform the behavior under test, and do not copy the E2E specs' `page.route` mocks.
- Use one `s.step` per action, so the screenshots show each action and its result.
- Verify the side effect beside what is visible: read the row with `bin/psql` or the resource with `s.apiGet`, and record it with `s.note`.
- Integrations (Google, Todoist, Telegram, WhatsApp, Mac hosts) are not connected. Do not fake a connection. If a behavior needs one, report the attempted path and the unmet precondition instead of proving a nearby path.
- Report the evidence directory that `bin/run` prints.

## Gotchas

- `CRM_ENV=testing` compresses cadences (`CAD-003`), so `days overdue` values are huge. Assert relative order and membership, not counts of days.
- Todoist is not configured, so contact detail pages get 404s from `/api/v1/contacts/<id>/tasks` and task behaviors cannot be proven. Telegram and WhatsApp settings show "Configuration Required".
- The database keeps every change until cleanup, so records created by one run appear in the next. Relaunch for a clean world.
- Queries are cached in the browser. After changing data outside the page, reload instead of waiting for a refetch.
- A backend change needs a relaunch (`bin/cleanup && bin/launch`); frontend changes hot-reload.

`features/README.md` lists, per feature, the seeded data that shows it, entry points the UI does not make obvious, and traps.
