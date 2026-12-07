import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { contactsApi } from '../contacts-api'

// A fake network serving `total` contacts in name order, honoring page and limit.
function serveContacts(total: number) {
  const all = Array.from({ length: total }, (_, i) => ({
    id: `contact-${i}`,
    full_name: `Contact ${String(i).padStart(4, '0')}`,
  }))
  vi.mocked(global.fetch).mockImplementation(async input => {
    const url = new URL(String(input), 'http://localhost')
    const page = Number(url.searchParams.get('page'))
    const limit = Number(url.searchParams.get('limit'))
    const data = all.slice((page - 1) * limit, page * limit)
    return {
      ok: true,
      status: 200,
      json: async () => ({
        success: true,
        data,
        meta: { pagination: { total, page, limit, pages: Math.ceil(total / limit) } },
      }),
    } as unknown as Response
  })
  return all
}

describe('contactsApi.getAllContacts', () => {
  beforeEach(() => {
    global.fetch = vi.fn()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  // The import modal's "Link to" search filters this list in the browser, so a
  // contact the list leaves out can never be found there.
  it('returns every contact when there are more than one page holds', async () => {
    const all = serveContacts(2_345)

    const contacts = await contactsApi.getAllContacts()

    expect(contacts.map(c => c.id)).toEqual(all.map(c => c.id))
  })

  it('returns an empty list when there are no contacts', async () => {
    serveContacts(0)

    await expect(contactsApi.getAllContacts()).resolves.toEqual([])
  })
})
