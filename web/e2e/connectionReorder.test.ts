/**
 * Priority reorder across hidden rows (#2905).
 *
 * The connections card renders one status tab at a time, but the provider pool
 * keeps every row. A row hidden on the Error tab between two Active rows used
 * to make the down chevron walk the pool by one position instead of swapping
 * with the row the operator actually sees, and the last visible row kept an
 * enabled down arrow because `isLast` read the unfiltered length.
 *
 * Seed A(active), B(error), C(active), D(error) on one provider. C cannot move
 * down on the Active tab even though D follows it in the pool. Clicking A's
 * down chevron swaps it with C, leaving both hidden rows in place (C,B,A,D).
 */

import { afterAll, beforeAll, describe, expect, test } from 'bun:test'
import type { Page } from '@playwright/test'

import { startDashboard, type Dashboard } from './harness'

const PORT = 20465
/** bun:test's default per-test timeout is 5s; the click + poll needs more. */
const SLOW = 30_000

/** A key-auth provider: rows seed through the plain API without an OAuth dance. */
const PROVIDER_ID = 'deepseek'
const NAME_A = 'reorder-a'
const NAME_B = 'reorder-b'
const NAME_C = 'reorder-c'
const NAME_D = 'reorder-d'

let app: Dashboard
let page: Page
const ids: Record<string, string> = {}

async function seedConnection(name: string, testStatus: 'active' | 'error'): Promise<string> {
  const res = await page.request.post(`${app.baseURL}/api/connections`, {
    data: { provider: PROVIDER_ID, authType: 'apikey', name, apiKey: 'sk-e2e-reorder-key', testStatus },
  })
  expect(res.ok()).toBe(true)
  const body = (await res.json()) as { id?: string; connection?: { id?: string } }
  const id = body.id ?? body.connection?.id ?? ''
  expect(id).not.toBe('')
  return id
}

/** The pool order (ids by priority) as the server holds it. */
async function poolOrder(): Promise<string[]> {
  const res = await page.request.get(`${app.baseURL}/api/connections`)
  expect(res.ok()).toBe(true)
  const rows = (await res.json()) as { id: string; provider: string; priority: number | null }[]
  return rows
    .filter((r) => r.provider === PROVIDER_ID)
    .sort((x, y) => (x.priority ?? 999) - (y.priority ?? 999))
    .map((r) => r.id)
}

/**
 * One row's chevron, addressed by the name the row renders. Rows live in
 * `div.items-stretch` blocks; the title attribute is the chevron's only label.
 */
function rowChevron(name: string, title: 'Move up' | 'Move down') {
  return page
    .locator('div.items-stretch')
    .filter({ has: page.locator('p.font-medium', { hasText: name }) })
    .getByTitle(title)
}

beforeAll(async () => {
  app = await startDashboard(PORT)
  page = app.page
  ids.a = await seedConnection(NAME_A, 'active')
  ids.b = await seedConnection(NAME_B, 'error')
  ids.c = await seedConnection(NAME_C, 'active')
  ids.d = await seedConnection(NAME_D, 'error')
}, 90_000)

afterAll(async () => {
  await app?.stop()
})

describe('priority reorder across hidden rows', () => {
  test('chevrons respect the visible tab boundary and swap across hidden rows', async () => {
    await page.goto(`${app.baseURL}/dashboard/providers/${PROVIDER_ID}`)
    expect(await poolOrder()).toEqual([ids.a, ids.b, ids.c, ids.d])

    // D is after C in the pool, but C is the last row on the Active tab.
    const chevron = rowChevron(NAME_C, 'Already last')
    await chevron.waitFor({ state: 'visible', timeout: 15_000 })
    expect(await chevron.getAttribute('disabled')).not.toBeNull()
    await rowChevron(NAME_A, 'Move down').click()

    const expected = [ids.c, ids.b, ids.a, ids.d]
    const deadline = Date.now() + 10_000
    let order = await poolOrder()
    while (JSON.stringify(order) !== JSON.stringify(expected) && Date.now() < deadline) {
      await page.waitForTimeout(250)
      order = await poolOrder()
    }
    // A swapped with C (the visible neighbour); both hidden rows stayed put.
    expect(order).toEqual(expected)
    const newLast = rowChevron(NAME_A, 'Already last')
    await newLast.waitFor({ state: 'visible', timeout: 5_000 })
    expect(await newLast.getAttribute('disabled')).not.toBeNull()
  }, SLOW)
})
