import { readFile } from 'node:fs/promises'
import { test, expect, type APIRequestContext, type Locator, type Page } from '@playwright/test'
import {
  API_BASE_URL,
  API_HEADERS,
  createTestAPI,
  declaredWorldNamePrefix,
  type SeedBehaviorResult,
  type TestAPI,
} from './helpers/test-api'
import { SLOW_TIMEOUT_MS } from './helpers/timeouts'
import type {
  ContactHouseholdResponse,
  HolidayCardPatchRequest,
  HolidayCardYearResponse,
  HouseholdResponse,
  MailingAddress,
} from '../../src/types/generated/contact'

// The holiday card list is one list per year for the whole database, so a test
// that reads totals, filter counts, the export or Mark all sent opens a past
// year of its own: each such test draws from a band of years no other test
// uses. Households are named from the declared world's prefix, so cleanup
// removes them with the world.

const NO_ADDRESS: MailingAddress = {
  address_1: '',
  address_2: '',
  city: '',
  state: '',
  zip: '',
  country: '',
}

// Each test that writes card state picks a random year in its own band, so
// parallel runs rarely share a year. A band leaves a gap below it, since a
// year's list also reads the year before.
function isolatedYear(bandStart: number): number {
  return bandStart + Math.floor(Math.random() * 25)
}

function entity(seeded: SeedBehaviorResult, handle: string) {
  const e = seeded.entities[handle]
  if (!e) throw new Error(`declared world has no entity ${handle}`)
  return e
}

async function createHousehold(
  request: APIRequestContext,
  envelope: string,
  contactIds: string[],
  address: MailingAddress = NO_ADDRESS
): Promise<HouseholdResponse> {
  const response = await request.post(`${API_BASE_URL}/api/v1/households`, {
    headers: API_HEADERS,
    data: { envelope_name: envelope, contact_ids: contactIds, address },
  })
  expect(response.status(), await response.text()).toBe(201)
  return (await response.json()).data
}

async function setCard(
  request: APIRequestContext,
  year: number,
  householdId: string,
  patch: HolidayCardPatchRequest
): Promise<void> {
  const response = await request.put(
    `${API_BASE_URL}/api/v1/holiday-cards/${year}/households/${householdId}`,
    {
      headers: API_HEADERS,
      data: patch,
    }
  )
  expect(response.status(), await response.text()).toBe(200)
}

async function currentYear(request: APIRequestContext): Promise<number> {
  const response = await request.get(`${API_BASE_URL}/api/v1/holiday-cards/1900`, {
    headers: API_HEADERS,
  })
  expect(response.status()).toBe(200)
  return ((await response.json()).data as HolidayCardYearResponse).current_year
}

async function openYear(page: Page, year: number) {
  await page.goto(`/occasions?tab=holiday-cards&year=${year}`)
  await expect(page.getByRole('tab', { name: 'Holiday Cards', selected: true })).toBeVisible({
    timeout: SLOW_TIMEOUT_MS,
  })
}

function householdRow(page: Page, envelope: string) {
  return page.getByRole('row').filter({
    has: page.getByRole('rowheader').getByRole('button', { name: envelope, exact: true }),
  })
}

// A row of the contact page, or a labeled line within one: its term and the
// details beside it.
function termGroup(scope: Page | Locator, term: string) {
  return scope.locator('dt', { hasText: new RegExp(`^${term}$`) }).locator('..')
}

const locationRow = (page: Page) => termGroup(page, 'Location')
const occasionsRow = (page: Page) => termGroup(page, 'Occasions')

async function contactHousehold(request: APIRequestContext, contactId: string) {
  const response = await request.get(`${API_BASE_URL}/api/v1/contacts/${contactId}/household`, {
    headers: API_HEADERS,
  })
  expect(response.status()).toBe(200)
  return (await response.json()).data as ContactHouseholdResponse
}

const firstName = (fullName: string) => fullName.trim().split(/\s+/)[0]

const TAOS = (prefix: string): MailingAddress => ({
  address_1: 'PO Box 88',
  address_2: '',
  // The city carries the world prefix because adopting it writes a place node
  // that cleanup finds by that prefix.
  city: `${prefix}Taos`,
  state: 'NM',
  zip: '87571',
  country: 'United States',
})

test.describe('Occasions @area:occasions', () => {
  let testApi: TestAPI

  test.beforeEach(async ({ request }, testInfo) => {
    testApi = createTestAPI(request, testInfo)
  })

  test.afterEach(async () => {
    await testApi.cleanup()
  })

  test('the Occasions page replaces Birthdays and addresses its tabs', async ({ page }) => {
    // spec: OCC-002.nav-item-is-occasions, OCC-002.tabs-birthdays-holiday-cards, OCC-002.birthdays-redirects-to-tab
    await page.goto('/dashboard')
    const nav = page.getByRole('navigation')
    await expect(nav.getByRole('link', { name: 'Occasions', exact: true })).toHaveAttribute(
      'href',
      '/occasions'
    )
    await expect(nav.getByRole('link', { name: 'Birthdays', exact: true })).toHaveCount(0)

    await nav.getByRole('link', { name: 'Occasions', exact: true }).click()
    await expect(page).toHaveURL(/\/occasions$/)
    await expect(page.getByRole('tab', { name: 'Birthdays', selected: true })).toBeVisible({
      timeout: SLOW_TIMEOUT_MS,
    })

    await page.getByRole('tab', { name: 'Holiday Cards' }).click()
    await expect(page).toHaveURL(/tab=holiday-cards/)
    await expect(page.getByRole('tabpanel', { name: 'Holiday Cards' })).toBeVisible()

    await page.goto('/occasions?tab=gifts')
    await expect(page.getByRole('tab', { name: 'Birthdays', selected: true })).toBeVisible()

    await page.goto('/birthdays')
    await expect(page).toHaveURL(/\/occasions\?tab=birthdays$/)
    await expect(page.getByRole('heading', { name: 'Birthday Tracker' })).toBeVisible({
      timeout: SLOW_TIMEOUT_MS,
    })
  })

  test('the tab lists a year with totals, filters and card controls', async ({ page, request }) => {
    // spec: OCC-018.year-picker-current-year, OCC-018.totals, OCC-018.filters-with-counts, OCC-018.row-shows-household, OCC-018.sent-disabled-when-not-sending, OCC-018.controls-save, OCC-018.mark-all-sent-confirms-count
    const seeded = await testApi.seedBehavior('OCC-018')
    const prefix = declaredWorldNamePrefix(seeded)
    const year = isolatedYear(1902)
    const theo = entity(seeded, 'theo')

    const couple = await createHousehold(
      request,
      `${prefix}Couple`,
      [theo.id, entity(seeded, 'ana').id],
      TAOS(prefix)
    )
    const priya = await createHousehold(request, `${prefix}Priya`, [entity(seeded, 'priya').id])
    const marcus = await createHousehold(
      request,
      `${prefix}Marcus`,
      [entity(seeded, 'marcus').id],
      {
        ...TAOS(prefix),
        address_1: '9 Pine St',
      }
    )
    await setCard(request, year, couple.id, { sending: true })
    // Priya was sent a card last year, so she starts this year as Sending.
    await setCard(request, year - 1, priya.id, { sending: true, sent: true })
    await setCard(request, year, marcus.id, { sending: false, received: true })

    await openYear(page, year)
    await expect(page.getByRole('button', { name: 'Next year' })).toBeEnabled()

    // Totals: Sending (couple, priya), Addressed of Sending (couple), Sent, They sent (marcus).
    const totals = page.locator('dl').filter({ hasText: 'Addressed' })
    await expect(totals.getByText('Sending', { exact: true }).locator('..')).toContainText('2')
    await expect(totals.getByText('Addressed', { exact: true }).locator('..')).toContainText(
      '1of 2'
    )
    await expect(totals.getByText('They sent', { exact: true }).locator('..')).toContainText('1')

    const coupleRow = householdRow(page, couple.envelope_name)
    await expect(coupleRow).toContainText('PO Box 88')
    await expect(coupleRow).toContainText(`${prefix}Taos, NM 87571`)
    await expect(coupleRow.getByRole('link', { name: theo.name, exact: true })).toBeVisible()
    await expect(coupleRow).toContainText(`Location is now ${prefix}Denver, CO`)

    const priyaRow = householdRow(page, priya.envelope_name)
    await expect(priyaRow.getByRole('button', { name: 'Missing: add address' })).toBeVisible()
    await expect(priyaRow).toContainText('I sent')
    await expect(
      priyaRow.getByRole('switch', { name: `Sending a card to ${priya.envelope_name}` })
    ).toHaveAttribute('aria-checked', 'true')

    const marcusRow = householdRow(page, marcus.envelope_name)
    await expect(
      marcusRow.getByRole('checkbox', { name: `Sent to ${marcus.envelope_name}` })
    ).toBeDisabled()
    await expect(
      marcusRow.getByRole('checkbox', { name: `Card from ${marcus.envelope_name}` })
    ).toBeChecked()

    const filters = page.getByRole('tablist', { name: 'Filter households' })
    await expect(filters.getByRole('tab', { name: 'All 3' })).toBeVisible()
    await expect(filters.getByRole('tab', { name: 'Needs address 2' })).toBeVisible()
    await filters.getByRole('tab', { name: /^Needs address/ }).click()
    await expect(coupleRow).toBeVisible()
    await expect(priyaRow).toBeVisible()
    await expect(marcusRow).toHaveCount(0)
    await filters.getByRole('tab', { name: "They sent, I'm not 1" }).click()
    await expect(marcusRow).toBeVisible()
    await expect(coupleRow).toHaveCount(0)
    await filters.getByRole('tab', { name: /^All/ }).click()

    // Turning Sending on enables I sent, and the change is stored.
    await marcusRow
      .getByRole('switch', { name: `Sending a card to ${marcus.envelope_name}` })
      .click()
    await expect(
      marcusRow.getByRole('checkbox', { name: `Sent to ${marcus.envelope_name}` })
    ).toBeEnabled()
    await expect
      .poll(async () => {
        const res = await request.get(`${API_BASE_URL}/api/v1/holiday-cards/${year}`, {
          headers: API_HEADERS,
        })
        const body = (await res.json()).data as HolidayCardYearResponse
        return body.rows.find(r => r.household_id === marcus.id)?.sending
      })
      .toBe(true)

    // A change the server refuses is undone on screen, and the totals never
    // show it.
    await page.route(
      `**/api/v1/holiday-cards/${year}/households/${couple.id}`,
      route =>
        route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({
            success: false,
            error: { code: 'CONFLICT', message: 'Simulated refusal' },
          }),
        }),
      { times: 1 }
    )
    const coupleReceived = coupleRow.getByRole('checkbox', {
      name: `Card from ${couple.envelope_name}`,
    })
    await coupleReceived.click()
    await expect(page.getByRole('alert').filter({ hasText: 'Simulated refusal' })).toBeVisible()
    await expect(coupleReceived).not.toBeChecked()
    await expect(totals.getByText('They sent', { exact: true }).locator('..')).toContainText('1')

    // Mark all sent states its count: couple and marcus are Sending with an address.
    page.once('dialog', dialog => {
      expect(dialog.message()).toBe(`Mark 2 households as sent for ${year}?`)
      void dialog.accept()
    })
    await page.getByRole('button', { name: 'Mark all sent' }).click()
    await expect(
      coupleRow.getByRole('checkbox', { name: `Sent to ${couple.envelope_name}` })
    ).toBeChecked()
    await expect(
      marcusRow.getByRole('checkbox', { name: `Sent to ${marcus.envelope_name}` })
    ).toBeChecked()
    await expect(
      priyaRow.getByRole('checkbox', { name: `Sent to ${priya.envelope_name}` })
    ).not.toBeChecked()
    // Nothing is left to mark: Priya is Sending but has no address.
    await expect(page.getByRole('button', { name: 'Mark all sent' })).toBeDisabled()

    // The current year is as far as the picker goes.
    await page.goto('/occasions?tab=holiday-cards')
    await expect(page.getByText(String(await currentYear(request)), { exact: true })).toBeVisible({
      timeout: SLOW_TIMEOUT_MS,
    })
    await expect(page.getByRole('button', { name: 'Next year' })).toBeDisabled()
  })

  test('a card someone sent is logged by searching for them', async ({ page, request }) => {
    // spec: OCC-019.matches-households-and-contacts, OCC-019.logging-marks-they-sent, OCC-019.confirmation-belongs-to-year
    const seeded = await testApi.seedBehavior('OCC-019')
    const prefix = declaredWorldNamePrefix(seeded)
    const solo = entity(seeded, 'solo')
    const member = entity(seeded, 'member')
    const household = await createHousehold(request, `${prefix}Household`, [member.id])
    const year = await currentYear(request)

    await openYear(page, year)
    const search = page.getByRole('searchbox', { name: 'Log a card someone sent you' })

    await search.fill(solo.name)
    const matches = page.getByRole('list', { name: 'Matches' })
    await expect(matches).toContainText('no household')
    await matches.getByRole('button', { name: `Log card from ${solo.name}` }).click()
    await expect(page.getByText(`Logged a card from ${solo.name}.`, { exact: true })).toBeVisible()
    // The contact got a household of one, named for them, marked They sent.
    await expect(
      householdRow(page, solo.name).getByRole('checkbox', { name: `Card from ${solo.name}` })
    ).toBeChecked()

    // A contact in a household is found through the household.
    await search.fill(member.name)
    await matches.getByRole('button', { name: `Log card from ${household.envelope_name}` }).click()
    await expect(
      householdRow(page, household.envelope_name).getByRole('checkbox', {
        name: `Card from ${household.envelope_name}`,
      })
    ).toBeChecked()
    const confirmation = page.getByText(`Logged a card from ${household.envelope_name}.`, {
      exact: true,
    })
    await expect(confirmation).toBeVisible()

    // The confirmation belongs to the year it was logged in.
    await page.getByRole('button', { name: 'Previous year' }).click()
    await expect(page.getByText(String(year - 1), { exact: true })).toBeVisible()
    await expect(confirmation).toHaveCount(0)
  })

  test('export downloads the mailing list and reports what it left out', async ({
    page,
    request,
  }) => {
    // spec: OCC-020.downloads-csv, OCC-020.dialog-reports-export
    const seeded = await testApi.seedBehavior('OCC-020')
    const prefix = declaredWorldNamePrefix(seeded)
    const year = isolatedYear(1932)
    const addressed = await createHousehold(
      request,
      `${prefix}Addressed, "the" family`,
      [entity(seeded, 'theo').id],
      TAOS(prefix)
    )
    const unaddressed = await createHousehold(request, `${prefix}Unaddressed`, [
      entity(seeded, 'priya').id,
    ])
    await setCard(request, year, addressed.id, { sending: true })
    await setCard(request, year, unaddressed.id, { sending: true })

    await openYear(page, year)
    const downloadPromise = page.waitForEvent('download')
    await page.getByRole('button', { name: 'Export CSV' }).click()
    const download = await downloadPromise
    expect(download.suggestedFilename()).toBe(`holiday-cards-${year}.csv`)
    const csv = await readFile(await download.path(), 'utf8')
    const lines = csv.trim().split('\n')
    expect(lines[0]).toBe('Name on Envelope,Address 1,Address 2,City,State,Zip,Country,Email,Phone')
    expect(lines.slice(1)).toEqual([
      `"${prefix}Addressed, ""the"" family",PO Box 88,,${prefix}Taos,NM,87571,United States,,`,
    ])

    const dialog = page.getByRole('dialog', { name: `Downloaded holiday-cards-${year}.csv` })
    await expect(dialog).toContainText('1 household exported.')
    await expect(dialog).toContainText('1 household left out')
    await expect(dialog).toContainText(`${unaddressed.envelope_name}: no mailing address`)
    await expect(dialog).toContainText('1 exported with a warning')
    await expect(dialog).toContainText(
      `${addressed.envelope_name}: Location is now ${prefix}Denver, CO`
    )
    await dialog.getByRole('button', { name: 'Show Needs address' }).click()
    await expect(dialog).toHaveCount(0)
    await expect(page.getByRole('tab', { name: /^Needs address/, selected: true })).toBeVisible()
  })

  test('the household editor builds a household and offers the Location update', async ({
    page,
    request,
  }) => {
    // spec: OCC-021.edits-name-contacts-address, OCC-021.suggests-related-contacts, OCC-021.offers-location-update, OCC-021.shows-history
    const seeded = await testApi.seedBehavior('OCC-021')
    const prefix = declaredWorldNamePrefix(seeded)
    const theo = entity(seeded, 'theo')
    const ana = entity(seeded, 'ana')
    const sam = entity(seeded, 'sam')
    const year = await currentYear(request)
    const envelope = `${prefix}Couple`

    await openYear(page, year)
    await page.getByRole('button', { name: 'Add household' }).click()
    const drawer = page.getByRole('dialog', { name: 'Add household' })

    for (const contact of [theo, ana]) {
      await drawer.getByRole('textbox', { name: 'Add a contact' }).fill(contact.name)
      await drawer.getByRole('button', { name: `Add ${contact.name}`, exact: true }).click()
      await expect(drawer.getByRole('button', { name: `Remove ${contact.name}` })).toBeVisible()
    }
    // The envelope name was prefilled from the contacts; the user's own wins.
    await expect(drawer.getByLabel('Name on envelope')).not.toHaveValue('')
    await drawer.getByLabel('Name on envelope').fill(envelope)
    const address = TAOS(prefix)
    await drawer.getByLabel('Address 1').fill(address.address_1)
    await drawer.getByLabel('City').fill(address.city)
    await drawer.getByLabel('State').fill(address.state)
    await drawer.getByLabel('Zip').fill(address.zip)
    await drawer.getByLabel('Country').fill(address.country)
    await drawer.getByRole('button', { name: 'Save' }).click()

    // The saved address contradicts Theo's Location, so the editor stays open on the offer.
    const editor = page.getByRole('dialog', { name: 'Edit household' })
    const adopt = editor.getByRole('button', { name: `Set Location to ${prefix}Taos, NM` })
    await expect(adopt).toBeVisible({ timeout: SLOW_TIMEOUT_MS })
    await expect(editor).toContainText(
      `Location is ${prefix}Denver, CO, but this address is in ${prefix}Taos, NM`
    )

    // Saving did not touch the Location; only the offer does.
    const location = async () => {
      const res = await request.get(`${API_BASE_URL}/api/v1/contacts/${theo.id}`, {
        headers: API_HEADERS,
      })
      return (await res.json()).data.location as string
    }
    expect(await location()).toBe(`${prefix}Denver, CO`)

    // Saving a second city while Theo is still stale offers the new city.
    await editor.getByLabel('City').fill(`${prefix}Santa Fe`)
    await editor.getByRole('button', { name: 'Save' }).click()
    const adoptSecond = editor.getByRole('button', {
      name: `Set Location to ${prefix}Santa Fe, NM`,
    })
    await expect(adoptSecond).toBeVisible({ timeout: SLOW_TIMEOUT_MS })
    expect(await location()).toBe(`${prefix}Denver, CO`)

    // After Keep, a save that changes only the State closes the drawer
    // without bringing the offer back.
    await editor.getByRole('button', { name: `Keep ${prefix}Denver` }).click()
    await expect(adoptSecond).toHaveCount(0)
    await editor.getByLabel('State').fill('AZ')
    await editor.getByRole('button', { name: 'Save' }).click()
    await expect(editor).toHaveCount(0, { timeout: SLOW_TIMEOUT_MS })
    expect(await location()).toBe(`${prefix}Denver, CO`)

    // Reopening the household offers its city again.
    await householdRow(page, envelope).getByRole('button', { name: envelope, exact: true }).click()
    const adoptThird = editor.getByRole('button', {
      name: `Set Location to ${prefix}Santa Fe, AZ`,
    })
    await expect(adoptThird).toBeVisible({ timeout: SLOW_TIMEOUT_MS })
    await adoptThird.click()
    await expect(adoptThird).toHaveCount(0)
    await expect.poll(location).toBe(`${prefix}Santa Fe, AZ`)

    // Sam is Theo's confirmed partner, so the saved household suggests them.
    await expect(editor).toContainText(`Suggested: ${sam.name}, partner of`)
    await editor.getByRole('button', { name: `Add ${sam.name}`, exact: true }).click()
    await expect(editor.getByRole('button', { name: `Remove ${sam.name}` })).toBeVisible()

    // History shows this year as planned: a household added here starts Sending.
    await expect(editor.getByRole('row', { name: `${year} Planned` })).toBeVisible()

    await editor.getByRole('button', { name: 'Save' }).click()
    await expect(editor).toHaveCount(0)
    const row = householdRow(page, envelope)
    await expect(row.getByRole('link', { name: sam.name, exact: true })).toBeVisible()
    await expect(row).not.toContainText('Location is now')

    // spec: OCC-021.adds-existing-household
    // An existing household found from Add household joins the year's list
    // rather than being created again.
    const past = isolatedYear(1992)
    await openYear(page, past)
    await expect(householdRow(page, envelope)).toHaveCount(0)
    await page.getByRole('button', { name: 'Add household' }).click()
    const adder = page.getByRole('dialog', { name: 'Add household' })
    await adder.getByRole('textbox', { name: 'Add a contact' }).fill(envelope)
    await adder.getByRole('button', { name: `Send a card to ${envelope} in ${past}` }).click()
    await expect(adder).toHaveCount(0)
    await expect(
      householdRow(page, envelope).getByRole('switch', { name: `Sending a card to ${envelope}` })
    ).toBeChecked({ timeout: SLOW_TIMEOUT_MS })
  })

  test.describe('at phone width', () => {
    test.use({ viewport: { width: 390, height: 844 }, hasTouch: true })

    test('the list is stacked cards with 44px controls and scrolling filters', async ({
      page,
      request,
    }) => {
      // spec: OCC-022.rows-become-cards, OCC-022.controls-44px, OCC-022.filters-scroll-horizontally
      const seeded = await testApi.seedBehavior('OCC-022')
      const prefix = declaredWorldNamePrefix(seeded)
      const year = isolatedYear(1962)
      const theo = entity(seeded, 'theo')
      const priya = entity(seeded, 'priya')
      const addressed = await createHousehold(
        request,
        `${prefix}Addressed`,
        [theo.id, priya.id],
        TAOS(prefix)
      )
      const unaddressed = await createHousehold(request, `${prefix}Unaddressed`, [])
      await setCard(request, year, addressed.id, { sending: true })
      await setCard(request, year, unaddressed.id, { sending: true })

      await openYear(page, year)
      await expect(page.getByRole('table')).toBeHidden()
      const card = page.getByRole('article').filter({ hasText: addressed.envelope_name })
      await expect(card).toBeVisible()
      await expect(page.getByText('Sending 2 · Addressed 1 · Sent 0 · They sent 0')).toBeVisible()

      const atLeast44 = async (control: Locator) => {
        const box = await control.boundingBox()
        expect(box?.height ?? 0, (await control.textContent()) ?? '').toBeGreaterThanOrEqual(44)
      }
      const controls = [
        page.getByRole('tablist', { name: 'Occasions' }).getByRole('tab', { name: 'Birthdays' }),
        page
          .getByRole('tablist', { name: 'Occasions' })
          .getByRole('tab', { name: 'Holiday Cards' }),
        card.getByRole('button', { name: addressed.envelope_name, exact: true }),
        card.getByRole('link', { name: theo.name, exact: true }),
        card.getByRole('switch', { name: `Sending a card to ${addressed.envelope_name}` }),
        card.getByText('I sent', { exact: true }),
        card.getByText('They sent', { exact: true }),
        page
          .getByRole('article')
          .filter({ hasText: unaddressed.envelope_name })
          .getByRole('button', { name: 'Missing: add address' }),
        page.getByRole('button', { name: 'Export CSV' }),
      ]
      for (const control of controls) await atLeast44(control)

      await page
        .getByRole('searchbox', { name: 'Log a card someone sent you' })
        .fill(`${prefix}nobody`)
      await atLeast44(page.getByRole('button', { name: 'Create one from a contact' }))

      const filters = page.getByRole('tablist', { name: 'Filter households' })
      const tops = await filters
        .getByRole('tab')
        .evaluateAll(tabs => tabs.map(t => t.getBoundingClientRect().top))
      expect(new Set(tops).size).toBe(1)
      const scroll = await filters.evaluate(el => ({
        scrollWidth: el.scrollWidth,
        clientWidth: el.clientWidth,
      }))
      expect(scroll.scrollWidth).toBeGreaterThan(scroll.clientWidth)
      const viewport = page.viewportSize()?.width ?? 0
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(
        viewport
      )

      await card.getByRole('button', { name: addressed.envelope_name, exact: true }).click()
      const editor = page.getByRole('dialog', { name: 'Edit household' })
      await atLeast44(editor.getByRole('button', { name: `Remove ${theo.name}` }))
      await editor.getByRole('button', { name: 'Close' }).click()

      await page.goto('/occasions?tab=birthdays')
      await atLeast44(
        page
          .getByTestId('birthday-card')
          .filter({ has: page.getByRole('heading', { name: theo.name, exact: true }) })
          .getByRole('link', { name: theo.name, exact: true })
      )

      await page.goto(`/contacts/${theo.id}`)
      const location = locationRow(page)
      const householdLine = termGroup(location, 'Household')
      await expect(householdLine).toBeVisible({ timeout: SLOW_TIMEOUT_MS })
      for (const control of [
        householdLine.getByRole('button', { name: addressed.envelope_name, exact: true }),
        householdLine.getByRole('link', { name: priya.name, exact: true }),
        location.getByRole('button', { name: 'Edit address' }),
        location.getByRole('button', { name: /^Set to / }),
        location.getByRole('button', { name: /^Keep / }),
        occasionsRow(page).getByRole('switch'),
      ])
        await atLeast44(control)

      // The inline address editor's fields and buttons, which moved into the
      // Location row.
      await location.getByRole('button', { name: 'Edit address' }).click()
      for (const field of ['Address 1', 'Address 2', 'City', 'State', 'Zip', 'Country'])
        await atLeast44(location.getByLabel(field, { exact: true }))
      await atLeast44(location.getByRole('button', { name: 'Save address' }))
      await atLeast44(location.getByRole('button', { name: 'Cancel' }))
      await location.getByRole('button', { name: 'Cancel' }).click()
      await expect(location.getByRole('button', { name: 'Edit address' })).toBeVisible()

      // spec: OCC-022.controls-44px, OCC-022.contact-lines-stack
      const lines: [Locator, string][] = [
        [location, 'Lives in'],
        [location, 'Mailing address'],
        [location, 'Household'],
        [occasionsRow(page), 'Birthday'],
        [occasionsRow(page), 'Holiday card'],
      ]
      for (const [row, label] of lines) {
        const group = termGroup(row, label)
        const box = await group.boundingBox()
        const term = await group.locator('dt').boundingBox()
        const value = await group.locator('dd').first().boundingBox()
        expect(box && term && value, label).toBeTruthy()
        if (!box || !term || !value) continue
        expect(value.y, `${label} value sits below its label`).toBeGreaterThanOrEqual(
          term.y + term.height - 1
        )
        expect(Math.abs(value.x - term.x), `${label} value lines up with its label`).toBeLessThan(2)
        expect(value.width, `${label} value spans the line`).toBeGreaterThanOrEqual(box.width - 2)
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(
        viewport
      )

      const solo = entity(seeded, 'solo')
      await page.goto(`/contacts/${solo.id}`)
      const soloLocation = locationRow(page)
      await expect(soloLocation.getByRole('button', { name: 'Add address' })).toBeVisible({
        timeout: SLOW_TIMEOUT_MS,
      })
      await atLeast44(soloLocation.getByRole('button', { name: 'Add address' }))
      await atLeast44(soloLocation.getByRole('button', { name: 'Set up household' }))
      await soloLocation.getByRole('button', { name: 'Set up household' }).click()
      const adder = page.getByRole('dialog', { name: 'Add household' })
      const join = adder.getByLabel('Or join an existing household')
      await atLeast44(join)
      await join.fill(priya.name)
      await atLeast44(
        adder
          .getByRole('listitem')
          .filter({ hasText: addressed.envelope_name })
          .getByRole('button', { name: /^Add .+ here$/ })
      )
      await adder.getByRole('button', { name: 'Close' }).click()
      await expect(adder).toHaveCount(0)
    })
  })

  test('the contact page Location row shows the household and offers the Location update', async ({
    page,
    request,
  }) => {
    // spec: OCC-024.row-always-shows, OCC-024.lives-in-line, OCC-024.mailing-address-line, OCC-024.household-line, OCC-024.location-offer, OCC-024.edit-address-inline, OCC-024.no-household-actions, OCC-024.no-card-history
    const seeded = await testApi.seedBehavior('OCC-024')
    const prefix = declaredWorldNamePrefix(seeded)
    const theo = entity(seeded, 'theo')
    const ana = entity(seeded, 'ana')
    const priya = entity(seeded, 'priya')
    const household = await createHousehold(
      request,
      `${prefix}Couple`,
      [theo.id, ana.id],
      TAOS(prefix)
    )
    // The declared Location carries the world prefix, so read it back.
    const theoLocation = household.contacts.find(c => c.contact_id === theo.id)?.location ?? ''
    expect(theoLocation).not.toBe('')

    await page.goto(`/contacts/${theo.id}`)
    const row = locationRow(page)
    await expect(termGroup(row, 'Mailing address')).toContainText('PO Box 88', {
      timeout: SLOW_TIMEOUT_MS,
    })
    await expect(page.locator('dt', { hasText: /^Mailing address$/ })).toHaveCount(1)
    await expect(termGroup(row, 'Lives in')).toContainText(theoLocation)
    const householdLine = termGroup(row, 'Household')
    await expect(
      householdLine.getByRole('button', { name: household.envelope_name, exact: true })
    ).toBeVisible()
    await expect(householdLine).toContainText(`with ${ana.name}`)
    await expect(householdLine.getByRole('link', { name: ana.name, exact: true })).toHaveAttribute(
      'href',
      `/contacts/${ana.id}`
    )

    // The Location offer: Keep hides it without storing anything, so a reload
    // offers it again; Set changes Lives in through the editor's endpoint.
    const setTo = row.getByRole('button', { name: `Set to ${prefix}Taos, NM` })
    await expect(row).toContainText(`but this address is in ${prefix}Taos, NM`)
    // Keep names the city of the street-form Location, not its street.
    await row.getByRole('button', { name: 'Keep Denver', exact: true }).click()
    await expect(setTo).toHaveCount(0)
    // Editing only the State, there and back, keeps the answered offer hidden.
    for (const state of ['New Mexico', 'NM']) {
      await row.getByRole('button', { name: 'Edit address' }).click()
      await row.getByLabel('State').fill(state)
      await row.getByRole('button', { name: 'Save address' }).click()
      await expect(termGroup(row, 'Mailing address')).toContainText(`Taos, ${state}`)
      await expect(row.getByRole('button', { name: /^Set to / })).toHaveCount(0)
    }
    // Editing the address and cancelling keeps the answered offer hidden.
    await row.getByRole('button', { name: 'Edit address' }).click()
    await row.getByRole('button', { name: 'Cancel' }).click()
    await expect(row.getByRole('button', { name: 'Edit address' })).toBeVisible()
    await expect(setTo).toHaveCount(0)
    await page.reload()
    await expect(setTo).toBeVisible({ timeout: SLOW_TIMEOUT_MS })
    await setTo.click()
    await expect(setTo).toHaveCount(0)
    await expect(termGroup(row, 'Lives in')).toContainText(`${prefix}Taos, NM`)

    // The page shows no card history, and neither does the editor opened here.
    await setCard(request, await currentYear(request), household.id, { sending: true, sent: true })
    await page.reload()
    await expect(householdLine).toBeVisible({ timeout: SLOW_TIMEOUT_MS })
    await expect(page.getByText('I sent', { exact: true })).toHaveCount(0)
    await householdLine.getByRole('button', { name: household.envelope_name, exact: true }).click()
    const editor = page.getByRole('dialog', { name: 'Edit household' })
    await expect(editor.getByLabel('Name on envelope')).toHaveValue(household.envelope_name)
    await expect(editor.getByRole('table')).toHaveCount(0)

    // spec: OCC-021.drawer-is-modal
    for (let i = 0; i < 12; i++) await page.keyboard.press('Tab')
    expect(await editor.evaluate(dialog => dialog.contains(document.activeElement))).toBe(true)
    // The page's arrow navigation is suspended while the editor is open: an
    // arrow toward an existing neighbour leaves the page where it is.
    const arrow = (await page.getByRole('button', { name: 'Next contact' }).isEnabled())
      ? 'ArrowRight'
      : 'ArrowLeft'
    await editor.getByRole('button', { name: 'Close' }).focus()
    // A listener added after the page's own sees whether that handler claimed
    // the key (it calls preventDefault when it navigates).
    await page.evaluate(() =>
      window.addEventListener(
        'keydown',
        e => {
          ;(window as unknown as { arrowClaimed?: boolean }).arrowClaimed = e.defaultPrevented
        },
        { once: true }
      )
    )
    await page.keyboard.press(arrow)
    expect(
      await page.evaluate(() => (window as unknown as { arrowClaimed?: boolean }).arrowClaimed)
    ).toBe(false)
    await expect(editor.getByLabel('Name on envelope')).toHaveValue(household.envelope_name)
    await page.keyboard.press('Escape')
    await expect(editor).toHaveCount(0)
    await expect(termGroup(row, 'Mailing address')).toContainText('PO Box 88')
    await expect(page).toHaveURL(new RegExp(`/contacts/${theo.id}$`))
    await expect(page.getByRole('heading', { name: theo.name, exact: true })).toBeVisible()
    // With the editor closed the page's keyboard handling is back: the same
    // arrow moves to that neighbour.
    await page.keyboard.press(arrow)
    await expect(page).not.toHaveURL(new RegExp(`/contacts/${theo.id}$`))

    await page.goto(`/contacts/${theo.id}`)
    await row.getByRole('button', { name: 'Edit address' }).click({ timeout: SLOW_TIMEOUT_MS })
    await row.getByLabel('Address 1').fill('77 Ridge Rd')
    await row.getByRole('button', { name: 'Save address' }).click()
    await expect(termGroup(row, 'Mailing address')).toContainText('77 Ridge Rd')

    // A household-mate's name opens their page, which shows the same household.
    await householdLine.getByRole('link', { name: ana.name, exact: true }).click()
    await expect(page).toHaveURL(new RegExp(`/contacts/${ana.id}$`))
    await expect(termGroup(row, 'Mailing address')).toContainText('77 Ridge Rd', {
      timeout: SLOW_TIMEOUT_MS,
    })
    await expect(householdLine).toContainText(`with ${theo.name}`)

    await page.goto(`/contacts/${priya.id}`)
    await expect(termGroup(row, 'Mailing address')).toContainText('None', {
      timeout: SLOW_TIMEOUT_MS,
    })
    await expect(termGroup(row, 'Lives in')).toHaveCount(0)
    await expect(householdLine).toHaveCount(0)
    await expect(row.getByRole('button', { name: 'Set up household' })).toBeVisible()
    await row.getByRole('button', { name: 'Add address' }).click()
    await expect(row).toContainText('in a household of one. You can add others later.')
    await row.getByLabel('Address 1').fill('310 Maple Ct')
    await row.getByLabel('City').fill(`${prefix}Ann Arbor`)
    await row.getByRole('button', { name: 'Save address' }).click()
    await expect(termGroup(row, 'Mailing address')).toContainText('310 Maple Ct')
    // A household of one still shows its Household line.
    await expect(householdLine.getByRole('button', { name: priya.name, exact: true })).toBeVisible()

    const created = (await contactHousehold(request, priya.id)).household
    expect(created?.envelope_name).toBe(priya.name)
    expect(created?.contacts.map(c => c.contact_id)).toEqual([priya.id])
  })

  test("the contact page Occasions row holds the birthday and this year's Sending switch", async ({
    page,
    request,
  }) => {
    // spec: OCC-025.birthday-line, OCC-025.holiday-card-current-year, OCC-025.sending-switch, OCC-025.sent-state, OCC-025.refreshes-on-focus, OCC-025.no-household-opens-editor
    const seeded = await testApi.seedBehavior('OCC-025')
    const prefix = declaredWorldNamePrefix(seeded)
    const theo = entity(seeded, 'theo')
    const ana = entity(seeded, 'ana')
    const marcus = entity(seeded, 'marcus')
    const priya = entity(seeded, 'priya')
    const year = await currentYear(request)
    const couple = await createHousehold(
      request,
      `${prefix}Couple`,
      [theo.id, ana.id],
      TAOS(prefix)
    )
    const single = await createHousehold(request, `${prefix}Single`, [marcus.id], TAOS(prefix))
    await setCard(request, year - 1, single.id, { sending: true, sent: true })

    await page.goto(`/contacts/${theo.id}`)
    const row = occasionsRow(page)
    const cardLine = termGroup(row, 'Holiday card')
    const sendingSwitch = row.getByRole('switch', { name: `Send a holiday card in ${year}` })
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'false', {
      timeout: SLOW_TIMEOUT_MS,
    })
    await expect(termGroup(row, 'Birthday')).toBeVisible()
    await expect(cardLine).toContainText(`Not sending in ${year}`)
    await sendingSwitch.click()
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'true')
    await expect(cardLine).toContainText(`Sending in ${year}`)
    // The switch changes before the write lands, so poll the stored state.
    await expect
      .poll(async () => (await contactHousehold(request, theo.id)).card.sending)
      .toBe(true)

    // The switch is the household's: Ana's page shows it on, and no Birthday.
    await page.goto(`/contacts/${ana.id}`)
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'true', {
      timeout: SLOW_TIMEOUT_MS,
    })
    await expect(termGroup(row, 'Birthday')).toHaveCount(0)

    // Last year's I sent makes this year Sending by default; turning it off
    // records an explicit choice.
    await page.goto(`/contacts/${marcus.id}`)
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'true', {
      timeout: SLOW_TIMEOUT_MS,
    })
    await sendingSwitch.click()
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'false')
    await expect(cardLine).toContainText(`Not sending in ${year}`)
    await expect
      .poll(async () => (await contactHousehold(request, marcus.id)).card.sending)
      .toBe(false)

    // Once I sent is marked, the line says so and has no switch. Marked from
    // another tab, it shows as soon as this tab regains focus.
    await page.goto(`/contacts/${theo.id}`)
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'true', {
      timeout: SLOW_TIMEOUT_MS,
    })
    await setCard(request, year, couple.id, { sent: true })
    await page.evaluate(() => window.dispatchEvent(new Event('visibilitychange')))
    await expect(cardLine).toContainText(`Sent in ${year}`)
    await expect(row.getByRole('switch')).toHaveCount(0)

    // With no household the switch opens the editor, which writes nothing
    // until Save.
    await page.goto(`/contacts/${priya.id}`)
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'false', {
      timeout: SLOW_TIMEOUT_MS,
    })
    await sendingSwitch.click()
    const editor = page.getByRole('dialog', { name: 'Add household' })
    await expect(editor).toContainText(
      `Opened from Sending: saving creates this household, Sending in ${year}. Cancel creates nothing.`
    )
    await editor.getByRole('button', { name: 'Cancel' }).click()
    await expect(editor).toHaveCount(0)
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'false')
    expect((await contactHousehold(request, priya.id)).household).toBeNull()

    await sendingSwitch.click()
    await editor.getByRole('button', { name: 'Save' }).click()
    await expect(editor).toHaveCount(0)
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'true')
    await expect(
      termGroup(locationRow(page), 'Household').getByRole('button', {
        name: priya.name,
        exact: true,
      })
    ).toBeVisible()
    const saved = await contactHousehold(request, priya.id)
    expect(saved.household?.contacts.map(c => c.contact_id)).toEqual([priya.id])
    expect(saved.card).toMatchObject({ year, sending: true })
  })

  test('the household editor opened from a contact joins an existing household', async ({
    page,
    request,
  }) => {
    // spec: OCC-026.add-mode-lists-contact, OCC-026.sending-note, OCC-026.join-search-lists-households, OCC-026.joining-edits-that-household, OCC-026.join-from-sending-marks-sending, OCC-026.join-writes-nothing-before-save, OCC-024.editor-discards-inline-draft
    const seeded = await testApi.seedBehavior('OCC-026')
    const prefix = declaredWorldNamePrefix(seeded)
    const arjun = entity(seeded, 'arjun')
    const meera = entity(seeded, 'meera')
    const priya = entity(seeded, 'priya')
    const sol = entity(seeded, 'sol')
    const year = await currentYear(request)
    const existing = await createHousehold(
      request,
      `${prefix}Shared home`,
      [arjun.id, meera.id],
      TAOS(prefix)
    )

    await page.goto(`/contacts/${priya.id}`)
    await locationRow(page)
      .getByRole('button', { name: 'Set up household' })
      .click({ timeout: SLOW_TIMEOUT_MS })
    const adder = page.getByRole('dialog', { name: 'Add household' })
    await expect(adder.getByLabel('Name on envelope')).toHaveValue(priya.name)
    await expect(adder.getByRole('button', { name: `Remove ${priya.name}` })).toBeVisible()
    await expect(adder.getByLabel('Address 1')).toHaveValue('')
    await expect(adder).not.toContainText('Opened from Sending')

    // A member's name finds the household, shown with its members and city.
    await adder.getByLabel('Or join an existing household').fill(arjun.name)
    const match = adder.getByRole('listitem').filter({ hasText: existing.envelope_name })
    await expect(match).toContainText(arjun.name)
    await expect(match).toContainText(meera.name)
    await expect(match).toContainText(`${prefix}Taos, NM`)
    await match.getByRole('button', { name: `Add ${firstName(priya.name)} here` }).click()

    const editor = page.getByRole('dialog', { name: 'Edit household' })
    await expect(editor.getByLabel('Name on envelope')).toHaveValue(existing.envelope_name)
    await expect(editor.getByLabel('Address 1')).toHaveValue('PO Box 88')
    for (const member of [arjun, meera, priya])
      await expect(editor.getByRole('button', { name: `Remove ${member.name}` })).toBeVisible()
    // Arjun's Location contradicts the address, but a household not yet
    // joined offers no write on it.
    await expect(editor.getByRole('button', { name: /^Set Location to / })).toHaveCount(0)
    expect((await contactHousehold(request, priya.id)).household, 'unsaved until Save').toBeNull()
    await editor.getByRole('button', { name: 'Save' }).click()
    await expect(editor).toHaveCount(0)
    const householdLine = termGroup(locationRow(page), 'Household')
    await expect(
      householdLine.getByRole('button', { name: existing.envelope_name, exact: true })
    ).toBeVisible()
    await expect(householdLine.getByRole('link', { name: arjun.name, exact: true })).toBeVisible()
    await expect(householdLine.getByRole('link', { name: meera.name, exact: true })).toBeVisible()
    expect((await contactHousehold(request, priya.id)).card.sending).toBe(false)
    // Once joined, the editor makes the Location offer for Arjun as usual.
    await householdLine.getByRole('button', { name: existing.envelope_name, exact: true }).click()
    const adopt = editor.getByRole('button', { name: /^Set Location to / })
    await expect(adopt).toBeVisible()
    // spec: OCC-021.offers-location-update
    await expect(editor.getByRole('button', { name: 'Keep Denver', exact: true })).toBeVisible()

    // spec: OCC-021.edits-survive-failed-refresh
    // Adopting the city refreshes the household. When that refresh fails on
    // every retry, the unsaved edit stays and no load error replaces the form.
    const draftName = `${existing.envelope_name} draft`
    await editor.getByLabel('Name on envelope').fill(draftName)
    const detailPath = `**/api/v1/households/${existing.id}`
    let failedReads = 0
    await page.route(detailPath, route => {
      if (route.request().method() !== 'GET') return route.fallback()
      failedReads++
      return route.fulfill({ status: 503, contentType: 'application/json', body: '{}' })
    })
    await adopt.click()
    await expect(adopt).toHaveCount(0)
    // The first try and its three retries.
    await expect.poll(() => failedReads, { timeout: SLOW_TIMEOUT_MS }).toBe(4)
    await page.unroute(detailPath)
    await expect(editor.getByLabel('Name on envelope')).toHaveValue(draftName)
    await expect(editor.getByRole('alert')).toHaveCount(0)
    await editor.getByRole('button', { name: 'Close' }).click()
    await expect(editor).toHaveCount(0)

    // Joined from the Sending switch, Save also marks the household Sending.
    await page.goto(`/contacts/${sol.id}`)
    const sendingSwitch = occasionsRow(page).getByRole('switch', {
      name: `Send a holiday card in ${year}`,
    })
    // An inline address draft left open is discarded when the editor opens,
    // so it cannot later overwrite the joined household's address.
    await locationRow(page)
      .getByRole('button', { name: 'Add address' })
      .click({ timeout: SLOW_TIMEOUT_MS })
    await sendingSwitch.click()
    await adder.getByLabel('Or join an existing household').fill(arjun.name)
    await match.getByRole('button', { name: `Add ${firstName(sol.name)} here` }).click()
    await expect(editor.getByLabel('Name on envelope')).toHaveValue(existing.envelope_name)
    // Removing Sol's chip leaves a save that only marks the household Sending,
    // and the note says so.
    await expect(editor).toContainText(`saving adds ${firstName(sol.name)} to this household`)
    await editor.getByRole('button', { name: `Remove ${sol.name}` }).click()
    await expect(editor).toContainText(
      `Opened from Sending: saving marks this household Sending in ${year}.`
    )
    await expect(editor).not.toContainText(`saving adds ${firstName(sol.name)}`)
    // Cancelling and choosing the same household again opens it again.
    await editor.getByRole('button', { name: 'Cancel' }).click()
    await expect(editor).toHaveCount(0)
    await sendingSwitch.click()
    await adder.getByLabel('Or join an existing household').fill(arjun.name)
    await match.getByRole('button', { name: `Add ${firstName(sol.name)} here` }).click()
    await expect(editor).toContainText(
      `Opened from Sending: saving adds ${firstName(sol.name)} to this household and marks it Sending in ${year}.`
    )
    await editor.getByRole('button', { name: 'Save' }).click()
    await expect(editor).toHaveCount(0)
    await expect(sendingSwitch).toHaveAttribute('aria-checked', 'true')
    await expect(termGroup(locationRow(page), 'Mailing address')).toContainText('PO Box 88')
    await expect(page.getByRole('button', { name: 'Save address' })).toHaveCount(0)
    const joined = await contactHousehold(request, sol.id)
    expect(joined.household?.id).toBe(existing.id)
    expect(joined.card).toMatchObject({ year, sending: true })
  })

  test('the household editor is modal on the contact page in every mode it opens in', async ({
    page,
    request,
  }) => {
    // spec: OCC-026.modal-on-contact-page
    const seeded = await testApi.seedBehavior('OCC-026')
    const prefix = declaredWorldNamePrefix(seeded)
    const arjun = entity(seeded, 'arjun')
    const meera = entity(seeded, 'meera')
    const priya = entity(seeded, 'priya')
    const sol = entity(seeded, 'sol')
    const household = await createHousehold(
      request,
      `${prefix}Kapoor home`,
      [arjun.id, meera.id],
      TAOS(prefix)
    )

    // Opens the contact's page and returns an arrow key toward an existing
    // neighbour, once the page's navigation list has loaded.
    const openContact = async (id: string) => {
      await page.goto(`/contacts/${id}`)
      await expect(page.getByText(/\d+ of \d+/)).toBeVisible({ timeout: SLOW_TIMEOUT_MS })
      return (await page.getByRole('button', { name: 'Next contact' }).isEnabled())
        ? 'ArrowRight'
        : 'ArrowLeft'
    }
    // Presses the arrow and reports whether the page's own keyboard handler
    // claimed it: a listener added after the page's sees defaultPrevented,
    // which the handler sets when it navigates.
    const arrowClaimed = async (arrow: string) => {
      await page.evaluate(() =>
        window.addEventListener(
          'keydown',
          e => {
            ;(window as unknown as { arrowClaimed?: boolean }).arrowClaimed = e.defaultPrevented
          },
          { once: true }
        )
      )
      await page.keyboard.press(arrow)
      return page.evaluate(() => (window as unknown as { arrowClaimed?: boolean }).arrowClaimed)
    }
    // While the editor is open, focus stays inside it and arrows do nothing
    // to the page; after it closes the same arrow navigates again.
    const expectModal = async (editor: Locator, arrow: string) => {
      for (let i = 0; i < 12; i++) await page.keyboard.press('Tab')
      expect(await editor.evaluate(dialog => dialog.contains(document.activeElement))).toBe(true)
      expect(await arrowClaimed(arrow), 'arrow ignored while open').toBe(false)
    }
    const expectResumed = async (editor: Locator, id: string, arrow: string) => {
      await expect(editor).toHaveCount(0)
      await expect(page).toHaveURL(new RegExp(`/contacts/${id}$`))
      expect(await arrowClaimed(arrow), 'arrow navigates after close').toBe(true)
      await expect(page).not.toHaveURL(new RegExp(`/contacts/${id}$`))
    }

    const edit = page.getByRole('dialog', { name: 'Edit household' })
    const add = page.getByRole('dialog', { name: 'Add household' })
    const openEdit = async () => {
      const arrow = await openContact(arjun.id)
      await termGroup(locationRow(page), 'Household')
        .getByRole('button', { name: household.envelope_name, exact: true })
        .click()
      await expect(edit.getByLabel('Name on envelope')).toHaveValue(household.envelope_name)
      await expectModal(edit, arrow)
      return arrow
    }

    // Edit, by the envelope name: closed by Escape, by Close and by Save.
    let arrow = await openEdit()
    await page.keyboard.press('Escape')
    await expectResumed(edit, arjun.id, arrow)
    arrow = await openEdit()
    await edit.getByRole('button', { name: 'Close' }).click()
    await expectResumed(edit, arjun.id, arrow)
    arrow = await openEdit()
    await edit.getByRole('button', { name: 'Save' }).click()
    await expectResumed(edit, arjun.id, arrow)

    // Add, from Set up household: closed by Cancel.
    arrow = await openContact(priya.id)
    await locationRow(page).getByRole('button', { name: 'Set up household' }).click()
    await expect(add.getByRole('button', { name: `Remove ${priya.name}` })).toBeVisible()
    await expectModal(add, arrow)
    await add.getByRole('button', { name: 'Cancel' }).click()
    await expectResumed(add, priya.id, arrow)

    // Add, from the Sending switch: closed by Escape.
    arrow = await openContact(sol.id)
    await occasionsRow(page).getByRole('switch').click()
    await expect(add.getByRole('button', { name: `Remove ${sol.name}` })).toBeVisible()
    await expectModal(add, arrow)
    await page.keyboard.press('Escape')
    await expectResumed(add, sol.id, arrow)
  })
})
