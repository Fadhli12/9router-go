import { afterAll, beforeAll, expect, test } from 'bun:test'

import { createKey, keyRow, openRowMenu, startDashboard, type Dashboard } from './harness'

const SLOW = 60_000
const NAME = 'E2E Provider Roundtrip'
let app: Dashboard

beforeAll(async () => {
  app = await startDashboard(25431)
}, SLOW)

afterAll(async () => {
  await app?.stop()
})

async function readKey() {
  return app.page.evaluate(async (name) => {
    const response = await fetch('/api/keys')
    if (!response.ok) throw new Error(`GET /api/keys = ${response.status}`)
    const keys = (await response.json()) as Array<{
      id: string
      name: string
      allowedProviders?: string
      rateLimitRpm?: number
    }>
    const key = keys.find((item) => item.name === name)
    if (!key) throw new Error(`GET /api/keys omitted ${name}`)
    return key
  }, NAME)
}

async function openPolicy() {
  await openRowMenu(app.page, NAME)
  await app.page.getByRole('menuitem', { name: 'Edit key & policy' }).click()
  await app.page.getByRole('heading', { name: `Policy — ${NAME}` }).waitFor()
}

test('provider restriction survives reload, modal reopen, and unrelated RPM save', async () => {
  const { page, baseURL } = app
  await page.goto(`${baseURL}/dashboard/endpoint`)
  await createKey(page, NAME)
  const id = (await readKey()).id

  await openPolicy()
  await page.getByLabel('Allowed providers').fill('deepseek')
  await page.getByRole('button', { name: 'Save Policy' }).click()
  await page.getByRole('heading', { name: `Policy — ${NAME}` }).waitFor({ state: 'detached' })

  await page.reload()
  await keyRow(page, NAME).waitFor()
  expect(await readKey()).toMatchObject({ id, allowedProviders: 'deepseek' })
  await openPolicy()
  expect(await page.getByLabel('Allowed providers').inputValue()).toBe('deepseek')

  await page.getByLabel('Requests / minute').fill('17')
  await page.getByRole('button', { name: 'Save Policy' }).click()
  await page.getByRole('heading', { name: `Policy — ${NAME}` }).waitFor({ state: 'detached' })
  await page.reload()
  await keyRow(page, NAME).waitFor()
  expect(await readKey()).toMatchObject({ id, allowedProviders: 'deepseek', rateLimitRpm: 17 })
  await openPolicy()
  expect(await page.getByLabel('Allowed providers').inputValue()).toBe('deepseek')
  expect(await page.getByLabel('Requests / minute').inputValue()).toBe('17')
}, SLOW)
