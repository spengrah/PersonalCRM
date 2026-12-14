import { test, expect, type Page } from '@playwright/test'
import { fulfillJson } from './helpers/fulfill-json'
import type { StalenessBreach } from '../../src/types/sync'

// The Settings page's tabs and their addresses. These tests read only the app's own
// state and change none, so they run against the live backend except where a section's
// content needs a state the deployment cannot produce (a stalled sync).

const TABS = [
  { key: 'google', label: 'Google' },
  { key: 'todoist', label: 'Todoist' },
  { key: 'telegram', label: 'Telegram' },
  { key: 'whatsapp', label: 'WhatsApp' },
  { key: 'mac', label: 'Mac Daemon' },
  { key: 'system', label: 'Data & System' },
] as const

type TabKey = (typeof TABS)[number]['key']

const tablist = (page: Page) => page.getByRole('tablist', { name: 'Settings' })
const tab = (page: Page, label: string) => tablist(page).getByRole('tab', { name: label })
const panel = (page: Page) => page.getByRole('tabpanel')

// One element only each tab's own section renders, whatever the provider's state.
const SECTION_MARKERS: Record<TabKey, (page: Page) => ReturnType<Page['getByRole']>> = {
  google: page => page.getByRole('region', { name: 'Google Accounts' }),
  todoist: page => page.getByRole('region', { name: 'Todoist' }),
  telegram: page => page.getByRole('region', { name: 'Telegram' }),
  whatsapp: page => page.getByRole('region', { name: 'WhatsApp' }),
  mac: page => page.getByRole('button', { name: 'Pair new Mac' }),
  system: page => page.getByRole('region', { name: 'System Information' }),
}

async function expectOnlySection(page: Page, key: TabKey) {
  for (const other of TABS) {
    if (other.key !== key) await expect(SECTION_MARKERS[other.key](page)).toHaveCount(0)
  }
}

// What each tab's own content shows once it has rendered, whatever the provider's state.
async function expectTabContent(page: Page, key: TabKey) {
  const content = panel(page)
  switch (key) {
    case 'google':
      await expect(content.getByRole('region', { name: 'Google Accounts' })).toBeVisible()
      return
    case 'todoist':
      await expect(content.getByRole('region', { name: 'Todoist' })).toBeVisible()
      return
    case 'telegram':
      await expect(content.getByRole('region', { name: 'Telegram' })).toBeVisible()
      return
    case 'whatsapp':
      await expect(content.getByRole('region', { name: 'WhatsApp' })).toBeVisible()
      return
    case 'mac':
      await expect(content.getByRole('button', { name: 'Pair new Mac' })).toBeVisible()
      await expect(content.getByRole('button', { name: 'Refresh' })).toBeVisible()
      // The host list: its empty state, or a row per paired host.
      await expect(
        content.getByText('No Mac hosts paired').or(content.getByTestId('mac-host-row').first())
      ).toBeVisible()
      return
    case 'system':
      await expect(content.getByRole('heading', { level: 2 })).toHaveText([
        'Data Backup & Restore',
        'Time Acceleration Status',
        'System Information',
      ])
      return
  }
}

test.describe('Settings tabs @area:settings', () => {
  // spec: SET-038.six-tabs-in-order, SET-038.tab-query-addresses-tab, SET-038.each-tab-holds-its-section, SET-038.only-selected-tab-renders
  test('each tab has its own address and holds only its section', async ({ page }) => {
    await page.goto('/settings')

    await expect(tablist(page).getByRole('tab')).toHaveText(TABS.map(t => t.label))
    for (const { key, label } of TABS) {
      await expect(tab(page, label)).toHaveAttribute('href', `/settings?tab=${key}`)
    }

    for (const { key, label } of TABS) {
      await page.goto(`/settings?tab=${key}`)
      await expect(tab(page, label)).toHaveAttribute('aria-selected', 'true')
      await expect(tablist(page).getByRole('tab', { selected: true })).toHaveCount(1)
      await expect(panel(page)).toHaveAccessibleName(label)
      await expectTabContent(page, key)
      await expectOnlySection(page, key)
    }
  })

  // spec: SET-038.tab-query-addresses-tab
  test('clicking a tab opens its address', async ({ page }) => {
    await page.goto('/settings')
    await tab(page, 'WhatsApp').click()

    await expect(page).toHaveURL('/settings?tab=whatsapp')
    await expect(tab(page, 'WhatsApp')).toHaveAttribute('aria-selected', 'true')
    await expectTabContent(page, 'whatsapp')
  })

  // spec: SET-038.no-or-unknown-tab-opens-google
  test('an address naming no tab, or an unknown tab, opens Google', async ({ page }) => {
    for (const address of ['/settings', '/settings?tab=not-a-tab']) {
      await page.goto(address)
      await expect(tab(page, 'Google')).toHaveAttribute('aria-selected', 'true')
      await expectTabContent(page, 'google')
    }
  })

  // spec: SET-038.only-selected-tab-renders
  test('only the selected tab renders, so other sections fetch nothing', async ({ page }) => {
    // Each other tab's section reads its own endpoints as soon as it mounts.
    const otherSections = [
      '/api/v1/auth/google/',
      '/api/v1/auth/todoist/',
      '/api/v1/todoist/',
      '/api/v1/telegram/',
      '/api/v1/whatsapp/',
      '/api/v1/host',
    ]
    const fetched: string[] = []
    page.on('request', request => {
      const path = new URL(request.url()).pathname
      if (otherSections.some(prefix => path.startsWith(prefix))) fetched.push(path)
    })

    await page.goto('/settings?tab=system')
    await expectTabContent(page, 'system')

    await expectOnlySection(page, 'system')
    expect(fetched).toEqual([])
  })

  // spec: SET-038.staleness-banner-on-every-tab
  test('the staleness banner shows above the tabs on every tab', async ({ page }) => {
    const breach: StalenessBreach = {
      id: 'e2e-tabs-breach',
      source: 'gcal',
      account_id: 'e2e-tabs-account',
      breach_type: 'sync_stale',
      stale_since: '2026-01-01T12:00:00Z',
      threshold_seconds: 3600,
      details: 'no successful sync in 2h',
      detected_at: '2026-01-01T14:00:00Z',
      last_observed_at: '2026-01-01T14:00:00Z',
    }
    await page.route('**/api/v1/sync/staleness', route =>
      fulfillJson(route, { success: true, data: [breach] })
    )

    for (const { key } of TABS) {
      await page.goto(`/settings?tab=${key}`)
      const banner = page.getByTestId('sync-staleness-banner')
      await expect(banner).toBeVisible()
      const bannerBox = await banner.boundingBox()
      const tabsBox = await tablist(page).boundingBox()
      expect(bannerBox!.y + bannerBox!.height).toBeLessThanOrEqual(tabsBox!.y)
    }
  })

  // spec: SET-038.mac-address-opens-mac-tab
  test('the old Mac Daemon address opens the Mac Daemon tab', async ({ page }) => {
    await page.goto('/settings/mac')

    await expect(page).toHaveURL('/settings?tab=mac')
    await expect(tab(page, 'Mac Daemon')).toHaveAttribute('aria-selected', 'true')
    await expectTabContent(page, 'mac')
  })

  test.describe('on a phone', () => {
    test.use({ viewport: { width: 390, height: 844 }, hasTouch: true })

    // spec: SET-038.phone-tab-bar-scrolls-sideways
    test('the tab bar scrolls sideways with the selected tab in view', async ({ page }) => {
      // The last tab is the one furthest out of view when the bar starts scrolled to the left.
      await page.goto('/settings?tab=system')
      await expectTabContent(page, 'system')

      const bar = tablist(page)
      const overflow = await bar.evaluate(el => ({
        scrollWidth: el.scrollWidth,
        clientWidth: el.clientWidth,
      }))
      expect(overflow.scrollWidth).toBeGreaterThan(overflow.clientWidth)

      const barBox = (await bar.boundingBox())!
      const tabs = bar.getByRole('tab')
      for (let i = 0; i < TABS.length; i++) {
        const box = (await tabs.nth(i).boundingBox())!
        // One row: every tab starts at the bar's top rather than wrapping below it.
        expect(box.y).toBeCloseTo(barBox.y, 0)
        expect(box.height).toBeGreaterThanOrEqual(44)
      }

      // Scroll offsets are whole pixels while tab edges are not, so allow a pixel of slack.
      const inView = async (label: string) => {
        const box = (await tab(page, label).boundingBox())!
        return box.x >= barBox.x - 1 && box.x + box.width <= barBox.x + barBox.width + 1
      }
      expect(await inView('Data & System')).toBe(true)
      expect(await inView('Google')).toBe(false)

      // The user can scroll the bar back to the first tab.
      await bar.hover()
      await page.mouse.wheel(-barBox.width * 2, 0)
      await expect.poll(() => inView('Google')).toBe(true)
    })
  })
})
