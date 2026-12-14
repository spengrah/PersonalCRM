# PR6 capture: Claude Code through Caddy

Captured 2026-12-14 on the Mac, from the `arc/mcp-server/pr6` worktree, under ruling R26. Through a real Caddy running the repository's Caddyfile, `/mcp` reaches the backend without the global API key and with its own bearer token. A non-loopback `Host` passes because the route rewrites it, and `/api/*`, the daemon path and `/health` behave as before (PR6.c1). Claude Code, configured as the spec's Clients section gives, did every step of Rollout step 2 that is not staging-only, and the call log shows each call with its intent (PR6.c2).

All data is the synthetic `standard` world in a scratch database (`personal_crm_test_pr6capture`). Every contact named here is synthetic. Tokens are redacted, and ids are cut to their first block.

## Setup

- **Backend.** `crm-api` built from the worktree, listening on `127.0.0.1:8080`, the Caddyfile's upstream port. It used `.env.example.testing` with `ENABLE_EXTERNAL_SYNC=false`, an empty `ANTHROPIC_API_KEY`, and a scratch `API_KEY` that existed only in the launching process's environment. The database was reset and seeded with `crm-admin --seed --profile standard`.
- **Caddy.** Caddy v2.11.9 (Homebrew), run in the foreground, never as a service, with `XDG_CONFIG_HOME` and `XDG_DATA_HOME` in the scratch directory and `CRM_API_KEY` set to the backend's scratch key. macOS refuses an unprivileged bind to `127.0.0.1:80`, so the config was `caddy adapt --config infra/caddy/Caddyfile --adapter caddyfile`, with only the listen port changed. The diff of the adapted config against the config that ran is the listen list alone:

  ```
  <             "127.0.0.1:80",
  <             "[::1]:80"
  ---
  >             "127.0.0.1:8081",
  >             "[::1]:8081"
  ```

- **Token.** `crm-admin mcp-agent create --name claude-code-capture --grant crm:read --grant crm:write` against the scratch database printed the token once.
- **Claude Code.** Claude Code 2.1.346 (model `claude-opus-5-5`), configured from a scratch project directory with `claude mcp add --scope local --transport http crm http://127.0.0.1:8081/mcp --header "Authorization: Bearer <token>"`. `claude mcp get crm` reported `✔ Connected`. The session ran as `claude -p ... --allowedTools "mcp__crm__*" --output-format stream-json`.

## PR6.c1: the edge

Each request below went through Caddy on `:8081`. The controls go straight to the backend on `127.0.0.1:8080`.

```
## 1. /mcp through Caddy with a valid bearer token (initialize, then tools/list)
HTTP 200  serverInfo={"name":"personal-crm","version":"1"}
HTTP 200  tools=23

## 2. /mcp through Caddy without a bearer token
HTTP 401  body={"error":{"code":"MISSING_BEARER","message":"Authorization: Bearer <token

## 3. /mcp through Caddy with a non-loopback tailnet-style Host, as Tailscale Serve forwards it
HTTP 200  tools=23
control, the same request straight to the backend on loopback (no Caddy):
HTTP 403  body=Forbidden: invalid Host header "crm-pi.example-tailnet.ts.net"

## 4. /api/v1 through Caddy without a key
HTTP 200  (items in body: 1)
control, straight to the backend without a key:
HTTP 401  code=MISSING_API_KEY

## 5. /api/* through Caddy carrying X-Mac-Host-ID (daemon route, no bearer)
HTTP 401  code=MISSING_BEARER
control, straight to the backend with X-API-Key beside X-Mac-Host-ID (what an injected key would produce):
HTTP 400  code=AMBIGUOUS_AUTH

## 6. /health through Caddy and straight to the backend
HTTP 200  keys=["components","probe","status","system","timestamp","version"]
HTTP 200  keys=["components","probe","status","system","timestamp","version"]
```

How each result shows the claim:

- **No key on `/mcp`.** Requests 1 and 3 succeed. The backend refuses a bearer request that also carries `X-API-Key` (MCP-002.mixed-credentials-refused), so Caddy did not inject one.
- **The non-loopback `Host`.** The backend's MCP SDK answers 403 to a non-loopback `Host` that arrives on a loopback address (control 3). Through Caddy the same request succeeds, because the `/mcp` handle rewrites `Host` to the upstream (`header_up Host {upstream_hostport}`). The localhost protection stays on.
- **`/api/v1`.** Request 4 succeeds without a key, so the key was injected, since the backend refuses a keyless request (control 4).
- **The daemon path.** Request 5 reaches the Mac-host authentication and fails only for its missing bearer. An injected key would have produced the 400 `AMBIGUOUS_AUTH` of control 5.
- **`/health`.** Both routes answer 200 with the same shape.

## PR6.c2: Claude Code's acceptance run

Claude Code listed 23 crm tools: add_contact_method, add_note, append_to_notepad, assert_fact, batch, create_contact, create_household, get_contact, get_holiday_cards, get_note, list_facts, list_interactions, list_notes, list_proposals, log_interaction, review_proposal, search_contacts, send_feedback, set_holiday_card, set_mailing_address, update_contact, update_contact_method, update_household. A read-and-write agent may call exactly these tools. The `calls:read` tools and `submit_research` are absent.

Claude Code was asked to work on "synth-standard-Back Nav 07" and reported each step as follows:

1. **Discover.** It saw the 23 tools above. It noted that `submit_research` is not among them.
2. **Find.** `search_contacts` found the contact (`b66c9cba-…`), and `get_contact` read its profile: one primary email, cadence monthly, no household.
3. **Note.** `add_note` created a note.
4. **Occurrence.** `assert_fact` with `occurrence`, "Ran a 10k race", `occurred_on` 2026-11-02, landed `accepted`.
5. **Interaction.** `log_interaction` logged an outbound call on 2026-12-14 with its description. Claude Code passed a date with no time, which the tool documents as allowed, and the server stored midnight UTC.
6. **Holiday card.** `set_holiday_card` with `contact_id` and `received: true` set received for 2026. It also created a one-person household (`d17f2902-…`), since the contact had none.
7. **Method.** `update_contact_method` changed the email's value to `capture-check-07@example.com`, which stayed primary.
8. **Read back.** `list_notes`, `list_facts`, `list_interactions`, `get_holiday_cards` and `get_contact` each showed the write of steps 3 to 7. The occurrence read back with `valid_from` 2026-11-02, the same day.
9. **Proposal.** `assert_fact` with `partner_of` to "synth-standard-Back Nav 08" landed `proposed`. `list_proposals` showed it with `replaces: []` and producer `agent`. `review_proposal` with `replaces: []` returned `accepted`, and `list_facts` then showed the relationship.
10. **Outside the grants.** `batch` holding one `submit_research` operation, which needs `research:submit`, was refused: `operations[0]: "submit_research" is not a write tool you can batch. A batch holds only write tools listed for you, never batch itself. Nothing was applied.`

Next, `crm-admin mcp-agent revoke --name claude-code-capture` printed `agent "claude-code-capture" is revoked`. The same Claude Code session, resumed, was asked to call `search_contacts` again. Claude Code reported crm as failed with `AUTH_HEADER_REJECTED`: HTTP 401 with `{"error":{"code":"INVALID_KEY","message":"invalid token"},"success":false}`. It had no crm tools left. Its startup status listed `crm` as `failed`, and `claude mcp get crm` printed `✘ Failed to connect`. A `tools/list` through Caddy with the revoked token answered the same 401 `INVALID_KEY`.

### The call log

An operator agent holding only `calls:read` read the capture agent's calls through `list_calls`. Each row carries the intent Claude Code gave:

```
08:50:04  search_contacts        ok      Step 2: find Back Nav 07 contact
08:50:06  get_contact            ok      Step 2: read Back Nav 07 profile
08:50:08  add_note               ok      Step 3: log coffee note on Back Nav 07
08:50:09  assert_fact            ok      Step 4: record 10k race occurrence for Back Nav 07
08:50:11  log_interaction        ok      Step 5: log outgoing call to Back Nav 07
08:50:12  set_holiday_card       ok      Step 6: record holiday card received from Back Nav 07
08:50:13  update_contact_method  ok      Step 7: update Back Nav 07 email address
08:50:15  list_notes             ok      Step 8: read back Back Nav 07 notes
08:50:16  list_facts             ok      Step 8: read back Back Nav 07 facts
08:50:17  get_holiday_cards      ok      Step 8: read back Back Nav 07 holiday cards
08:50:17  list_interactions      ok      Step 8: read back Back Nav 07 interactions
08:50:18  get_contact            ok      Step 8: read back Back Nav 07 profile
08:50:20  search_contacts        ok      Step 9: find Back Nav 08 contact
08:50:22  assert_fact            ok      Step 9: propose Back Nav 07 partner_of Back Nav 08
08:50:24  list_proposals         ok      Step 9: list proposals for Back Nav 07
08:50:26  review_proposal        ok      Step 9: accept partner_of proposal for Back Nav 07
08:50:28  list_facts             ok      Step 9: confirm partner_of fact on Back Nav 07
08:50:30  batch                  denied  Step 10: try submit_research through batch
```

`crm-admin mcp-calls show` printed the overwrites whole:

```
tool: "update_contact_method"   outcome: "ok"
change "contact_method" 66e19a24-… field "value"
  previous: "synth-standard-back.nav-07-78@synthetic.example"
  current: "capture-check-07@example.com"

tool: "review_proposal"   outcome: "ok"
change "assertion" a58a8d9f-… field "state"
  previous: {"status": "proposed", "valid_to": null, "confidence": 80, "trust_tier": "agent", "valid_from": null}
  current: {"status": "accepted", "valid_to": null, "confidence": 80, "trust_tier": "agent", "valid_from": null}

tool: "set_holiday_card"   outcome: "ok"
change "holiday_card" d17f2902-… field "received"
  previous: {"year": 2026, "value": false}
  current: {"year": 2026, "value": true}
change "household_member" b66c9cba-… field "household_id"
  previous: null
  current: "d17f2902-…"

tool: "batch"   outcome: "denied"   error code: "unknown_tool"
```

The backend's request log matches. Every `/mcp` request of the run answered 200, except the denied batch (400, a JSON-RPC error) and the requests after the revocation (401).

## PR6.c3: the tool list as a whole

The full registry was listed with two more temporary agents: one holding `crm:read`, `crm:write` and `calls:read`, and one holding `research:submit`. Together they listed 26 tools. The judgment on that text is recorded in the PR6 build report. Claude Code acted on this text with no extra guidance, and it never called `send_feedback`.

## Cleanup

- `claude mcp remove crm -s local`, run from the scratch project, removed the server. `claude mcp get crm` then printed `No MCP server named "crm"`. The scratch project's entry in `~/.claude.json` remains, with empty `mcpServers`. No user-scope Claude Code configuration changed.
- `crm-admin mcp-agent revoke` revoked `claude-code-capture`, `capture-operator`, `capture-toollist-rw` and `capture-toollist-research`.
- Caddy and `crm-api` were stopped. Ports 80, 8080 and 8081 have no listener. Caddy's autosave stayed in the scratch directory, and `~/Library/Application Support/Caddy` does not exist.
- The token files in the scratch directory were deleted.
- Nothing touched the Pi, the vault, Tailscale or personal-ops.

## Network

Caddy, `crm-api` and PostgreSQL ran on loopback only, and every CRM request stayed on the machine. The nested Claude Code session called the Anthropic API. At startup it also connected to the MCP servers already configured in the user's Claude Code (claude.ai connectors and user-scope servers), since `claude mcp add --scope local` adds a server beside them. The session called only `mcp__crm__*` tools and Claude Code's local `ToolSearch`, so no CRM data went to those servers. A later capture can pass `--strict-mcp-config --mcp-config <file>` to load the crm server alone.
