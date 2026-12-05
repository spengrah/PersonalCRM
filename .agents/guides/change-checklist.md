# Change Checklist and Troubleshooting

Read relevant entries when changing shared contracts, database semantics, generators, or verification tooling, or when diagnosing the listed symptoms. Paths below are relative to the repository root. Core policy remains in [core.md](../rules/core.md).

## Common Gotchas

Domain entry files retain essential constraints. For detailed symptoms, read the relevant entries in [backend troubleshooting](backend-troubleshooting.md) or [frontend troubleshooting](frontend-troubleshooting.md).

| Mistake | Fix |
| --- | --- |
| Using `\n` in `gh` CLI body/comment strings (renders as literal `\n`) | Use a heredoc or multi-line string for `gh pr create/edit/comment` |
| `git diff --quiet` to detect new files | It sees only tracked files; add `git ls-files --others --exclude-standard` for untracked ones |
| Feature removal that greps only source files | Grep every file type (tests, docs, comments) for the feature name |
| Trusting that a new gate (CI check, hook, lint rule) works because it passed | Inject the defect, `grep` the source to confirm the injection landed, then read the exit code directly (`cmd >/tmp/out 2>&1; echo $?`); a pipe returns the last command's status, so `\| tail` masks it. BSD `sed` ignores GNU's `0,/re/` address without an error, so an injection can fail to land. For CI, confirm the step ran by name (`gh api repos/{owner}/{repo}/actions/jobs/<id> --jq '.steps[].name'`); a renamed or mis-gated step that stops running looks green. Also falsify with an input you expect the gate to miss |
| Echoing API keys or other secrets in bash commands or tool descriptions | Session transcripts persist. Read the secret on the target host without printing it: `ssh host "API_KEY=\$(grep -oP '^API_KEY=\\K.*' /path/.env) curl ..."`. If a secret already leaked into a transcript, rotate it |
| Test failures during PR rebase work | Run the failing suite on `develop` first (`git checkout develop && make test-integration`). Failures there, such as flaky LONG_TESTS-gated scheduler rescuer tests, are not regressions from the rebase |
| Deleting tests in one commit with a "Step N adds replacements" note | Delete tests in the same commit as their replacements, or keep them until the replacements land. A deletion stranded between commits (agent work interrupted mid-task) leaves the branch without the tests |

## When You Change X, Check Y

Cross-cutting concerns that require checking multiple locations:

| When You Change | Also Check/Update |
| --- | --- |
| OAuth flow | Both the callback route and the auth URL endpoint |
| Contact method types | The `contact_method` CHECK constraint, `repository.ContactMethodTypes`, the `oneof` tags in `backend/internal/api/handlers/contact_dto.go` and `import.go`, and the `ContactMethodType` union in `backend/tygo.yaml`. No check compares them |
| Cadence options | `contact_cadence_check`, `backend/internal/cadence/`, every `oneof=weekly` tag in `backend/internal/api/handlers/`, and the frontend option lists (`git grep biannual -- frontend/src`). No check compares them |
| New sortable contact field | The ORDER BY ladder in `backend/internal/db/querygen/contact_list.sql.tmpl`, then `make contact-queries`, the handler `oneof`, the `SortField` type, and `ContactListParams.sort` |
| New contact list filter param | The WHERE fragment in `backend/internal/db/querygen/contact_list.sql.tmpl`, then `make contact-queries`, the repository params, the handler query struct, `frontend/src/lib/contact-list-params.ts`, the `ContactListParams` type, and the API client |
| New JSON payload struct in a domain `backend/tygo.yaml` covers | Put it in that domain's `*_dto.go` file. tygo reads only the files `include_files` lists, so a struct in the handler file gets no generated frontend type |
| New build or run site for `crm-api` or `crm-admin`, or a new worker or type the binary needs | Build the package (`./cmd/crm-api`, `./cmd/crm-admin`), never a file. Put new workers, types and adapters in sibling `package main` files (`cmd/crm-api/wire_*.go`), not in `main.go`. Build sites: `Makefile` (build, crm-admin, ci-build-backend, api-build, test-cadence-\*), `.github/workflows/ci.yml`, `.github/workflows/build-images.yml`, `frontend/playwright.config.ts`, `scripts/start-backend.sh`, `scripts/dev-seed.sh`, `infra/install-systemd.sh`. The one file-mode build is `swag init -g cmd/crm-api/main.go` (`api-docs`). Confirm the ldflags stamp still lands (`build-images.yml` grep and `TestHealthEndpoint_StampedBuildInfo`) |
| Path-filter groups (`path-filters.yml`) | The CI consumers in `.github/workflows/ci.yml`, the check groups in `.agents/pre-push.json`, and the selection tests in `scripts/hooks/test/test-pre-push-filters.sh`. A `.agents/pre-push.json` group missing from `path-filters.yml` selects nothing, and no check reports it |
| A `type: ux` behavior that carries a `serves:` edge to an intent (or adding such an edge) | Extend the tour that walks that surface (`frontend/tests/tours/*.tour.ts`) so a capture exercises the behavior and is tagged with its ID. Without one, `make qa-sanity` grades the intent without the evidence the edge implies (see CON-065/CON-051), and no gate catches it. `bindIntentCaptures` (`frontend/tests/tours/judge/intent-input.ts`) drops captures that sort past the per-intent cap, so place the capture early or raise the intent's `captureCap` (`judge/intent-catalog.ts`). The sanity report prints only counts, so confirm the capture's `(tour, seq)` sorts inside the cap |
