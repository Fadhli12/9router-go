import { afterAll, beforeAll, test } from 'bun:test'
import { expect, type Page } from '@playwright/test'

import type { ProviderConnection } from '../src/api/types'
import { startDashboard, type Dashboard } from './harness'

const tabs = ['Active', 'Error', 'Banned'] as const
const accounts: ProviderConnection[] = tabs.flatMap((tab) =>
  [1, 2].map((index) => ({
    id: `${tab.toLowerCase()}-${index}`,
    provider: 'deepseek',
    authType: 'apikey',
    name: `${tab} account ${index}`,
    email: null,
    priority: index,
    isActive: 1,
    data: '{}',
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
    testStatus: tab === 'Active' ? 'active' : 'error',
    lastError: tab === 'Banned'
      ? 'This service has been disabled in this account for violation'
      : tab === 'Error' ? 'Synthetic authentication failure' : null,
  })),
)

let app: Dashboard
let page: Page

// Account rows have no accessible checkbox name. Scope to the smallest row
// containing both the exact account label and its selection checkbox.
function accountCheckbox(name: string) {
  return page.getByText(name, { exact: true })
    .locator('xpath=ancestor::div[contains(@class,"items-stretch")][1]')
    .getByRole('checkbox')
}

beforeAll(async () => {
  app = await startDashboard(20617)
  page = app.page
  page.setDefaultTimeout(10_000)
  // Only the list is synthetic. Chromium renders the real embedded dashboard;
  // no credentials are stored and no provider probe is needed.
  await page.route('**/api/connections', (route) => route.fulfill({ json: accounts }))
}, 60_000)

afterAll(async () => {
  await app?.stop()
})

for (const tab of tabs) {
  test(`bulk selection and clearing stay in ${tab} tab with a partial selection`, async () => {
    await page.goto(`${app.baseURL}/dashboard/providers/deepseek`)
    const otherTab = tab === 'Active' ? 'Error' : 'Active'
    const bulk = page.getByRole('checkbox', {
      name: /^(Select All|Select all connections in this tab)$/,
    })

    // Preserve one hidden selection while completing a partial current tab.
    await page.getByRole('button', { name: new RegExp(`^${otherTab} 2$`) }).click()
    await accountCheckbox(`${otherTab} account 1`).check()
    await page.getByRole('button', { name: new RegExp(`${tab} 2$`) }).click()
    await expect(accountCheckbox(`${tab} account 1`)).not.toBeChecked()
    await expect(accountCheckbox(`${tab} account 2`)).not.toBeChecked()
    await expect(bulk).not.toBeChecked()
    await accountCheckbox(`${tab} account 1`).check()
    await expect(bulk).toBeChecked({ indeterminate: true })
    await bulk.click()
    await expect(accountCheckbox(`${tab} account 1`)).toBeChecked()
    await expect(accountCheckbox(`${tab} account 2`)).toBeChecked()
    await expect(bulk).toBeChecked()

    // A different tab must remain partial, not become selected by the bulk click.
    await page.getByRole('button', { name: new RegExp(`^${otherTab} 2$`) }).click()
    await expect(accountCheckbox(`${otherTab} account 1`)).toBeChecked()
    await expect(accountCheckbox(`${otherTab} account 2`)).not.toBeChecked()
    await expect(bulk).not.toBeChecked()

    // Clearing the complete current tab must keep the hidden selection intact.
    await page.getByRole('button', { name: new RegExp(`${tab} 2$`) }).click()
    await expect(bulk).toBeChecked()
    await bulk.click()
    await expect(accountCheckbox(`${tab} account 1`)).not.toBeChecked()
    await expect(accountCheckbox(`${tab} account 2`)).not.toBeChecked()
    await expect(bulk).not.toBeChecked()
    await page.getByRole('button', { name: new RegExp(`^${otherTab} 2$`) }).click()
    await expect(accountCheckbox(`${otherTab} account 1`)).toBeChecked()
    await expect(accountCheckbox(`${otherTab} account 2`)).not.toBeChecked()
  }, 30_000)
}
