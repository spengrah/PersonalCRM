// The intent-behavior catalog: the `type: intent` rows of the behavior SSOT
// (spec/*.yaml), including retired tombstones, plus `servedBy` — the corpus-wide INVERSION of the YAML's
// `serves:` edges. The judge binds an intent's evidence to captures tagged with
// the intent's own ID or any behavior in servedBy (see intent-input.ts).
//
// Kept in sync with the YAML by a unit test that parses the spec files and
// asserts ids/titles/statements/status AND the inverted edges match
// (intent-catalog.test.ts) — catalog drift fails offline tests, not a live run.

export type IntentStatus = 'current' | 'proposed' | 'retired'

export interface IntentSpec {
  id: string
  title: string
  statement: string
  status: IntentStatus
  /** Behavior IDs whose `serves:` lists name this intent (inverted edges). */
  servedBy: string[]
  /**
   * The goal is inherently visual (scannability, hierarchy, salience): an
   * aria-only verdict under-observes it, so the report carries an evidence
   * caveat unless screenshots were attached. Harness-side judgment, not SSOT.
   */
  visual?: boolean
  /**
   * Override the default INTENT_CAPTURE_CAP for this intent. Raise it when the
   * intent's evidence legitimately spans more capture families than the default
   * holds, so the latest-sorting family is not silently evicted (bindIntentCaptures
   * slices by `(tour, seq)`). Harness-side tuning, not SSOT.
   */
  captureCap?: number
}

export const INTENT_CATALOG: Record<string, IntentSpec> = {
  'DSH-010': {
    id: 'DSH-010',
    title: 'The dashboard tells the user who to reach out to, at a glance',
    statement:
      "a user opening the dashboard can decide who to contact next and how to reach them without opening any contact's page — the overdue surface is scannable rather than a wall of undifferentiated entries, and more urgent relationships stand out from less urgent ones",
    status: 'current',
    servedBy: ['CAD-026', 'CAD-027', 'CAD-046'],
    visual: true,
  },
  'DSH-011': {
    id: 'DSH-011',
    title: 'The dashboard never dead-ends',
    statement:
      'whatever state the dashboard is in — populated, all caught up, still loading, or failed — the user always has a clear next action available and is never stranded on a blank or ambiguous screen',
    status: 'retired',
    servedBy: [],
  },
  'DSH-012': {
    id: 'DSH-012',
    title: 'The dashboard reflects reality without manual refreshes',
    statement:
      'any action in the app that changes who is overdue is reflected on an open dashboard without the user reloading the page — the overdue list can be trusted as live',
    status: 'retired',
    servedBy: [],
  },
  'CON-050': {
    id: 'CON-050',
    title: 'Destructive contact actions are deliberate',
    statement:
      'contact data is never lost through a single accidental interaction — destructive flows demand an explicit, informed confirmation, and what will happen is visible before it happens',
    status: 'current',
    servedBy: ['CON-042', 'CON-043'],
  },
  'CON-051': {
    id: 'CON-051',
    title: "Browsing contacts never loses the user's place",
    statement:
      'moving between the contact list and contact detail feels like traversing one consistent, ordered list — sort, search, and filter context carries across navigation in both directions, with keyboard and mouse as equals',
    status: 'current',
    servedBy: ['CON-038', 'CON-040', 'CON-041', 'CON-057', 'CON-059', 'CON-060', 'CON-065'],
    // Contacts-tour evidence, in seq order: CON-038×3, CON-065×2, CON-041×2,
    // then CON-040×11. Cap 8 kept 038×3 + 041×2 + the first 040×3 before CON-065
    // existed; cap 10 (added for CON-065×2) still truncated the back half of the
    // CON-040 keyboard-nav sequence, including its own Escape-to-list capture.
    // Cap 18 keeps the full retained set (038×3 + 065×2 + 041×2 + 040×11) so the
    // judge sees every current-behavior capture this tour records for CON-051.
    captureCap: 18,
  },
  'CON-052': {
    id: 'CON-052',
    title: 'The Birthdays tab is a planning surface, not a data dump',
    statement:
      'the Birthdays tab answers whose birthday needs attention now and soon — imminent birthdays stand apart from distant ones, celebrated ones recede, and the user never has to compute dates themselves',
    status: 'current',
    servedBy: ['CON-045'],
    visual: true,
  },
  'CAD-036': {
    id: 'CAD-036',
    title: 'A contact page answers where the relationship stands',
    statement:
      "a contact's detail page answers where things stand with this person — when we last talked in each direction, whether a reply is pending, and what work is queued — without the user digging through raw history",
    status: 'current',
    servedBy: ['CAD-029', 'CAD-030', 'CAD-031'],
  },
  'CAD-037': {
    id: 'CAD-037',
    title: 'CRM task actions are safe for remote task state',
    statement:
      "managing a linked task from the CRM never silently mutates or destroys the user's task in the remote app — remote state changes only where the user expects them to happen",
    status: 'retired',
    servedBy: [],
  },
  // The core value loop, judged as ONE journey. Evidence comes from
  // relationship-loop.tour.ts, whose captures are tagged CAD-038 directly.
  //
  // servedBy is DELIBERATELY EMPTY, and that is the whole design. A journey binds
  // by DIRECT TAG, never by serves edges: `bindIntentCaptures` unions {id} with
  // servedBy, and the behaviors this journey walks (DSH-001/DSH-005/CAD-026/
  // CAD-046/CAD-029) are ALSO tagged all over the per-surface tours. Adding those
  // edges would pull their captures in, and since binding sorts alphabetically by
  // tour name and truncates at INTENT_CAPTURE_CAP, 'cadence-followup' and
  // 'dashboard' would fill the cap and silently evict 'relationship-loop' — the
  // judge would grade the journey on everything except the journey. It would also
  // mix tours, whose uuid placeholders are per-test, so the same contact would
  // appear under two identities. Keep it empty.
  'CAD-038': {
    id: 'CAD-038',
    title: 'The relationship loop closes — notice, act, and the app remembers',
    statement:
      'a user who opens the app to find out who they are losing touch with can go from that signal to having acted, in one continuous pass — the contact they are sent to answers where the relationship stands, the action they take is acknowledged where they take it, and the surface that sent them reflects it when they come back; at no point do they lose their place, have to re-derive context the app already showed them, or have to guess whether the action landed',
    status: 'current',
    servedBy: [],
    visual: true,
  },
  'OCC-001': {
    id: 'OCC-001',
    title: 'Holiday cards are planned, recorded and mailed from the CRM',
    statement:
      'the user keeps their holiday card list where their contacts already are — who to send to this year, who they sent to, who sent to them, and a mailing list ready to upload — without a spreadsheet and without the cards disturbing cadence',
    status: 'current',
    servedBy: [
      'OCC-002',
      'OCC-018',
      'OCC-019',
      'OCC-020',
      'OCC-021',
      'OCC-022',
      'OCC-024',
      'OCC-025',
      'OCC-026',
    ],
    visual: true,
  },
  'MCP-001': {
    id: 'MCP-001',
    title: 'Agents read and update the CRM through MCP within their own grants',
    statement:
      "the user's own agents (a chief-of-staff agent, Claude Code, Codex, agy) do the CRM's first jobs without the GUI — logging notes, holiday cards, facts learned in conversation and interactions no channel captures, and keeping contacts up to date — each through tools its own grants allow, with every call recorded with the agent's intent and every overwrite recoverable from the record",
    status: 'proposed',
    servedBy: ['MCP-036'],
  },
  'MCP-036': {
    id: 'MCP-036',
    title: 'Tool text is short, clear and actionable',
    statement:
      'the tool text — tool descriptions, input field descriptions, results and error messages — balances token efficiency with clarity and actionability',
    status: 'proposed',
    servedBy: [],
  },
}

export function intentSpec(id: string): IntentSpec | undefined {
  return INTENT_CATALOG[id]
}

export function allIntents(): IntentSpec[] {
  return Object.keys(INTENT_CATALOG)
    .sort()
    .map(id => INTENT_CATALOG[id])
}
