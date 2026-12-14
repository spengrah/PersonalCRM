import { test, expect, type Page } from '@playwright/test'
import { SHORT_TIMEOUT_MS } from './helpers/timeouts'

// The telegram section talks to the app's own /api/v1/telegram/* endpoints,
// which cannot run live in E2E (MTProto needs real credentials and a real
// account). Every test here route-mocks that boundary — the sanctioned
// technique — and asserts the real surface branches the mocked states drive.

async function mockStatus(page: Page, data: Record<string, unknown>) {
  await page.route('**/api/v1/telegram/auth/status', route =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, data }),
    })
  )
}

const telegramRegion = (page: Page) => page.getByRole('region', { name: 'Telegram' })

test.describe('Telegram Settings @area:settings', () => {
  // spec: SET-027.section-present-settings-surface
  test('shows Telegram section on settings page', async ({ page }) => {
    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    // Telegram section should be visible
    await expect(page.getByRole('heading', { name: 'Telegram', exact: true })).toBeVisible()
  })

  // spec: SET-027.not-configured-state-when-disabled
  test('not-configured backend collapses to configuration guidance', async ({ page }) => {
    // Force the not-configured branch deterministically: the section keys it
    // off a 404 from the status endpoint (telegram routes are not registered
    // when the feature is off, per SET-005).
    await page.route('**/api/v1/telegram/auth/status', route =>
      route.fulfill({
        status: 404,
        contentType: 'application/json',
        body: JSON.stringify({
          success: false,
          error: { code: 'NOT_FOUND', message: 'not found' },
        }),
      })
    )

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    const section = telegramRegion(page)
    await expect(section.getByText('Configuration Required')).toBeVisible()
    // The behavior mandates naming the configuration the deployment must
    // supply; match the keys loosely so copy rewording survives.
    await expect(section.getByText(/ENABLE_TELEGRAM_SYNC/)).toBeVisible()
    await expect(section.getByText('TELEGRAM_API_ID')).toBeVisible()
    await expect(section.getByText('TELEGRAM_API_HASH')).toBeVisible()
  })

  // spec: TGM-038.starting-connect-reveals-phone
  test('auth flow: phone input shows on Connect click', async ({ page }) => {
    await mockStatus(page, { status: 'disconnected', connected: false })

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(page.getByRole('heading', { name: 'Telegram', exact: true })).toBeVisible()

    // Click Connect
    await page.getByRole('button', { name: /Connect Telegram/i }).click()

    // Phone input should appear
    await expect(page.getByLabel('Phone Number')).toBeVisible()
    await expect(page.getByRole('button', { name: 'Send Code' })).toBeVisible()
    await expect(page.getByRole('button', { name: 'Cancel' })).toBeVisible()
  })

  // spec: TGM-038.started-flow-advances-code
  test('auth flow: phone input → code input transition', async ({ page }) => {
    await mockStatus(page, { status: 'disconnected', connected: false })

    // Mock start auth
    await page.route('**/api/v1/telegram/auth/start', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: {
            auth_token: 'mock-token',
            status: 'awaiting_code',
            code_type: 'app',
            expires_in: 300,
          },
        }),
      })
    )

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(page.getByRole('heading', { name: 'Telegram', exact: true })).toBeVisible()

    // Start auth flow, asserting the start request carries the entered phone
    // (network-param proof that the input is wired to the API).
    await page.getByRole('button', { name: /Connect Telegram/i }).click()
    await page.getByLabel('Phone Number').fill('+15551234567')
    const startRequest = page.waitForRequest(
      req => req.url().includes('/api/v1/telegram/auth/start') && req.method() === 'POST'
    )
    await page.getByRole('button', { name: 'Send Code' }).click()
    const req = await startRequest
    expect(req.postDataJSON()).toMatchObject({ phone_number: '+15551234567' })

    // Should show code input, reflecting the mocked delivery channel (app).
    await expect(page.getByText(/code was sent to your Telegram app/i)).toBeVisible({
      timeout: SHORT_TIMEOUT_MS,
    })
    await expect(page.getByLabel('Verification Code')).toBeVisible()
  })

  // spec: TGM-038.valid-code-either-connects
  test('auth flow: code → connected transition', async ({ page }) => {
    await mockStatus(page, { status: 'disconnected', connected: false })

    // Mock start auth
    await page.route('**/api/v1/telegram/auth/start', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: {
            auth_token: 'mock-token',
            status: 'awaiting_code',
            code_type: 'app',
            expires_in: 300,
          },
        }),
      })
    )

    // Mock verify code → connected
    await page.route('**/api/v1/telegram/auth/verify-code', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: { status: 'connected', username: 'testuser', user_id: 12345 },
        }),
      })
    )

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(page.getByRole('heading', { name: 'Telegram', exact: true })).toBeVisible()

    // Complete auth flow
    await page.getByRole('button', { name: /Connect Telegram/i }).click()
    await page.getByLabel('Phone Number').fill('+15551234567')
    await page.getByRole('button', { name: 'Send Code' }).click()

    await expect(page.getByLabel('Verification Code')).toBeVisible({ timeout: SHORT_TIMEOUT_MS })
    await page.getByLabel('Verification Code').fill('12345')
    await page.getByRole('button', { name: 'Verify' }).click()

    // A valid code connects: the success indication carries the verify
    // response's username, and the view switches to the connected state
    // (its disconnect affordance appears). The connected VIEW's username
    // display is TGM-038.connected-state-shows-account, proven by the pre-connected-status test.
    await expect(page.getByText(/Connected.*@testuser/)).toBeVisible({ timeout: SHORT_TIMEOUT_MS })
    await expect(page.getByRole('button', { name: /Disconnect/i })).toBeVisible()
  })

  // spec: TGM-038.valid-code-either-connects, TGM-038.valid-password-connects-account
  test('auth flow: code → 2FA → connected transition', async ({ page }) => {
    await mockStatus(page, { status: 'disconnected', connected: false })

    await page.route('**/api/v1/telegram/auth/start', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: {
            auth_token: 'mock-token',
            status: 'awaiting_code',
            code_type: 'app',
            expires_in: 300,
          },
        }),
      })
    )

    // Mock verify code → needs 2FA
    await page.route('**/api/v1/telegram/auth/verify-code', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: { status: 'awaiting_password' },
        }),
      })
    )

    // Mock verify password → connected
    await page.route('**/api/v1/telegram/auth/verify-password', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: { status: 'connected', username: 'testuser2fa', user_id: 67890 },
        }),
      })
    )

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(page.getByRole('heading', { name: 'Telegram', exact: true })).toBeVisible()

    // Start and enter code
    await page.getByRole('button', { name: /Connect Telegram/i }).click()
    await page.getByLabel('Phone Number').fill('+15551234567')
    await page.getByRole('button', { name: 'Send Code' }).click()
    await expect(page.getByLabel('Verification Code')).toBeVisible({ timeout: SHORT_TIMEOUT_MS })
    await page.getByLabel('Verification Code').fill('12345')
    await page.getByRole('button', { name: 'Verify' }).click()

    // Should show 2FA password step (the awaiting_password branch)
    await expect(page.getByLabel('2FA Password')).toBeVisible({ timeout: SHORT_TIMEOUT_MS })

    // Enter password
    await page.getByLabel('2FA Password').fill('mypassword')
    await page.getByRole('button', { name: 'Verify' }).click()

    // A valid password connects: success indication plus the view's
    // disconnect affordance.
    await expect(page.getByText(/Connected.*@testuser2fa/)).toBeVisible({
      timeout: SHORT_TIMEOUT_MS,
    })
    await expect(page.getByRole('button', { name: /Disconnect/i })).toBeVisible()
  })

  // spec: TGM-038.connected-state-shows-account, TGM-039.account-username-phone-number, TGM-039.disconnect-offered-and-confirmed
  test('shows connected state with username', async ({ page }) => {
    // Mock status as connected
    await mockStatus(page, {
      status: 'connected',
      connected: true,
      username: 'existinguser',
      phone_number: '+15559876543',
    })

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(page.getByRole('heading', { name: 'Telegram', exact: true })).toBeVisible()

    // Identity from the mocked status is reflected in the section.
    await expect(page.getByText(/Connected.*@existinguser/)).toBeVisible({
      timeout: SHORT_TIMEOUT_MS,
    })
    await expect(page.getByText('+15559876543')).toBeVisible()
    await expect(page.getByRole('button', { name: /Disconnect/i })).toBeVisible()
  })

  // spec: TGM-039.disconnect-offered-and-confirmed
  test('disconnect returns the section to the disconnected state', async ({ page }) => {
    // One handler covers DELETE /auth and GET /auth/status: the glob matches
    // both, so branch on method + path and route.fallback() anything else.
    let disconnected = false
    await page.route('**/api/v1/telegram/auth**', route => {
      const req = route.request()
      const path = new URL(req.url()).pathname
      if (req.method() === 'DELETE' && path.endsWith('/telegram/auth')) {
        disconnected = true
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ success: true, data: { status: 'disconnected' } }),
        })
      }
      if (req.method() === 'GET' && path.endsWith('/auth/status')) {
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            success: true,
            data: disconnected
              ? { status: 'disconnected', connected: false }
              : {
                  status: 'connected',
                  connected: true,
                  username: 'disconnectme',
                  phone_number: '+15550001111',
                },
          }),
        })
      }
      return route.fallback()
    })
    await page.route('**/api/v1/telegram/chats', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ success: true, data: [] }),
      })
    )

    // The disconnect affordance confirms via a native dialog.
    page.on('dialog', dialog => dialog.accept())

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')
    await expect(page.getByText(/Connected.*@disconnectme/)).toBeVisible()

    const deleteRequest = page.waitForRequest(
      req => req.method() === 'DELETE' && req.url().includes('/api/v1/telegram/auth')
    )
    await page.getByRole('button', { name: /Disconnect/i }).click()
    await deleteRequest

    // The section returns to the disconnected state (connect affordance back).
    await expect(page.getByRole('button', { name: /Connect Telegram/i })).toBeVisible({
      timeout: SHORT_TIMEOUT_MS,
    })
  })

  // spec: TGM-040.failure-reason-shown-user, TGM-040.flow-stays-code-entry
  test('shows error on invalid code', async ({ page }) => {
    await mockStatus(page, { status: 'disconnected', connected: false })

    await page.route('**/api/v1/telegram/auth/start', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: {
            auth_token: 'mock-token',
            status: 'awaiting_code',
            code_type: 'app',
            expires_in: 300,
          },
        }),
      })
    )

    // Mock verify code → 401 error
    await page.route('**/api/v1/telegram/auth/verify-code', route =>
      route.fulfill({
        status: 401,
        contentType: 'application/json',
        body: JSON.stringify({
          success: false,
          error: { code: 'UNAUTHORIZED', message: 'Invalid verification code' },
        }),
      })
    )

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(page.getByRole('heading', { name: 'Telegram', exact: true })).toBeVisible()

    await page.getByRole('button', { name: /Connect Telegram/i }).click()
    await page.getByLabel('Phone Number').fill('+15551234567')
    await page.getByRole('button', { name: 'Send Code' }).click()

    await expect(page.getByLabel('Verification Code')).toBeVisible({ timeout: SHORT_TIMEOUT_MS })
    await page.getByLabel('Verification Code').fill('99999')
    await page.getByRole('button', { name: 'Verify' }).click()

    // The rejection reason (the mocked error payload's message) is surfaced,
    // and the flow stays on the code step so the user can retry.
    await expect(page.getByText(/Invalid verification code/i)).toBeVisible({
      timeout: SHORT_TIMEOUT_MS,
    })
    await expect(page.getByLabel('Verification Code')).toBeVisible()
  })

  // spec: TGM-041.discovered-group-chats-listed
  test('group chat management: shows chat list', async ({ page }) => {
    await mockStatus(page, { status: 'connected', connected: true, username: 'testuser' })

    await page.route('**/api/v1/telegram/chats', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: [
            {
              telegram_chat_id: -100111,
              chat_title: 'Close Friends',
              chat_type: 'group',
              member_count: 5,
              status: 'auto',
              effective_tracked: true,
            },
            {
              telegram_chat_id: -100222,
              chat_title: 'Work Team',
              chat_type: 'group',
              member_count: 25,
              status: 'auto',
              effective_tracked: false,
            },
          ],
        }),
      })
    )

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    const section = telegramRegion(page)
    await expect(section.getByText('Close Friends')).toBeVisible()
    await expect(section.getByText('Work Team')).toBeVisible()
    await expect(section.getByText('5 members').first()).toBeVisible()
    await expect(section.getByText('25 members').first()).toBeVisible()
  })

  // spec: TGM-041.before-any-chats-discovered
  test('group chat management: empty state', async ({ page }) => {
    await mockStatus(page, { status: 'connected', connected: true, username: 'testuser' })

    await page.route('**/api/v1/telegram/chats', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ success: true, data: [] }),
      })
    )

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(telegramRegion(page).getByText(/No group chats/i)).toBeVisible()
  })

  // spec: TGM-039.backfill-progress-counts-shown
  test('group chat management: backfill progress', async ({ page }) => {
    await mockStatus(page, {
      status: 'connected',
      connected: true,
      username: 'testuser',
      backfill_in_progress: true,
      backfill_total: 42,
      backfill_completed: 15,
    })

    await page.route('**/api/v1/telegram/chats', route =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ success: true, data: [] }),
      })
    )

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    // The 15/42 figures are the mocked backfill progress reflected in the UI.
    await expect(page.getByText(/Syncing messages.*15\/42/)).toBeVisible()
  })

  // spec: TGM-041.changing-tracking-choice-persists
  test('group chat management: toggle auto to ignored', async ({ page }) => {
    let currentStatus = 'auto'
    let currentTracked = true

    await mockStatus(page, { status: 'connected', connected: true, username: 'testuser' })

    await page.route('**/api/v1/telegram/chats**', route => {
      if (route.request().method() === 'GET') {
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            success: true,
            data: [
              {
                telegram_chat_id: -100111,
                chat_title: 'Toggle Test Group',
                chat_type: 'group',
                member_count: 5,
                status: currentStatus,
                effective_tracked: currentTracked,
              },
            ],
          }),
        })
      }
      // PATCH — update mock state
      const body = route.request().postDataJSON()
      currentStatus = body.status
      currentTracked = body.status !== 'ignored'
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: {
            telegram_chat_id: -100111,
            chat_title: 'Toggle Test Group',
            chat_type: 'group',
            member_count: 5,
            status: currentStatus,
            effective_tracked: currentTracked,
          },
        }),
      })
    })

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(page.getByText('Toggle Test Group')).toBeVisible()

    const select = page.getByRole('combobox', { name: 'Tracking for Toggle Test Group' })
    await expect(select).toHaveValue('auto')

    // Toggle to "Ignored", asserting the persistence request carries the choice.
    const patchRequest = page.waitForRequest(
      req => req.method() === 'PATCH' && req.url().includes('/api/v1/telegram/chats/')
    )
    await select.selectOption('ignored')
    expect((await patchRequest).postDataJSON()).toMatchObject({ status: 'ignored' })

    // After the mutation + refetch the list reflects the persisted choice.
    await expect(select).toHaveValue('ignored', { timeout: SHORT_TIMEOUT_MS })
  })

  // spec: TGM-041.changing-tracking-choice-persists
  test('group chat management: toggle auto to tracked', async ({ page }) => {
    let currentStatus = 'auto'

    await mockStatus(page, { status: 'connected', connected: true, username: 'testuser' })

    await page.route('**/api/v1/telegram/chats**', route => {
      if (route.request().method() === 'GET') {
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            success: true,
            data: [
              {
                telegram_chat_id: -100333,
                chat_title: 'Large Work Group',
                chat_type: 'group',
                member_count: 50,
                status: currentStatus,
                effective_tracked: currentStatus === 'tracked',
              },
            ],
          }),
        })
      }
      const body = route.request().postDataJSON()
      currentStatus = body.status
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: {
            telegram_chat_id: -100333,
            chat_title: 'Large Work Group',
            chat_type: 'group',
            member_count: 50,
            status: currentStatus,
            effective_tracked: currentStatus === 'tracked',
          },
        }),
      })
    })

    await page.goto('/settings?tab=telegram')
    await page.waitForLoadState('domcontentloaded')

    await expect(page.getByText('Large Work Group')).toBeVisible()

    const select = page.getByRole('combobox', { name: 'Tracking for Large Work Group' })
    await expect(select).toHaveValue('auto')

    // Toggle to "Tracked", asserting the persistence request carries the choice.
    const patchRequest = page.waitForRequest(
      req => req.method() === 'PATCH' && req.url().includes('/api/v1/telegram/chats/')
    )
    await select.selectOption('tracked')
    expect((await patchRequest).postDataJSON()).toMatchObject({ status: 'tracked' })

    // After mutation + refetch, the list reflects the persisted choice.
    await expect(select).toHaveValue('tracked', { timeout: SHORT_TIMEOUT_MS })
  })
})
