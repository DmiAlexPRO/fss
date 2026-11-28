import { expect, test } from '@playwright/test'
import {
  deferred,
  file,
  fixtureError,
  mockApi,
  newId,
  oldId,
  watchBrowser,
} from './browser-fixture'

test('session management asks for a fresh password and reauth failure preserves the files', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  const browserErrors = await watchBrowser(page)
  fixture.files = [file(3, 'report.txt')]
  const password = ' valid fixture pass '
  const item = {
    createdAt: '2026-11-27T08:20:03Z',
    lastSeenAt: '2026-11-27T11:10:03Z',
    expiresAt: '2026-11-27T16:20:03Z',
  }
  fixture.custom = async (route) => {
    const request = route.request()
    if (!request.url().includes('/api/sessions')) return false
    expect(await request.headerValue('X-FSS-Session')).toBe(oldId)
    expect(await request.headerValue('X-FSS-CSRF')).toBe('1')
    const body = request.postDataJSON()
    if (body.password !== password) {
      await route.fulfill(fixtureError(401, 'reauthentication_failed'))
    } else if (request.method() === 'POST') {
      await route.fulfill({
        json: [
          { ...item, id: oldId, current: true },
          { ...item, id: newId, current: false },
        ],
      })
    } else if (body.scope === 'selected') {
      expect(body.sessionIds).toEqual([newId])
      await route.fulfill({
        json: { revokedIds: [newId], errors: [], currentSessionRevoked: false },
      })
    } else {
      expect(body.scope).toBe('all')
      fixture.current = null
      await route.fulfill({
        json: { revokedIds: [oldId], errors: [], currentSessionRevoked: true },
      })
    }
    return true
  }

  await page.goto('/')
  await expect(page.getByText('report.txt')).toBeVisible()
  const sessions = page.getByRole('button', { name: 'Сессии' })
  await sessions.focus()
  await page.keyboard.press('Enter')
  const dialog = page.getByRole('dialog', { name: 'Активные сессии' })
  const input = dialog.getByLabel('Текущий пароль')
  await expect(input).toBeFocused()
  await input.fill('wrong')
  await page.keyboard.press('Tab')
  await expect(dialog.getByRole('button', { name: 'Показать пароль' })).toBeFocused()
  await page.keyboard.press('Space')
  await expect(input).toHaveAttribute('type', 'text')
  await expect(dialog.getByRole('button', { name: 'Скрыть пароль' })).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(input).toHaveAttribute('type', 'password')
  await expect(input).toHaveValue('wrong')
  await dialog.getByRole('button', { name: 'Показать сессии' }).click()
  await expect(dialog.getByText('Неверный текущий пароль.', { exact: false })).toBeVisible()
  await expect(input).toBeEmpty()
  await expect(page.getByText('report.txt')).toBeVisible()
  await input.fill(password)
  await dialog.getByRole('button', { name: 'Показать сессии' }).click()
  await expect(dialog.getByText('Текущая')).toBeVisible()
  await dialog.getByRole('checkbox').last().check()
  await dialog.getByRole('button', { name: 'Завершить выбранные' }).click()
  await expect(input).toBeEmpty()
  await input.fill(password)
  await dialog.getByRole('button', { name: 'Подтвердить завершение' }).click()
  await expect(dialog.getByText('Завершено сессий: 1. Уже недоступны: 0.')).toBeVisible()
  await expect(dialog.getByRole('checkbox')).toHaveCount(1)

  await page.keyboard.press('Escape')
  await expect(sessions).toBeFocused()
  await expect(page.locator('#session-password')).toHaveCount(0)
  await sessions.click()
  await expect(input).toBeEmpty()
  await input.fill(password)
  await dialog.getByRole('button', { name: 'Показать сессии' }).click()
  await dialog.getByRole('button', { name: 'Завершить все' }).click()
  await expect(input).toBeEmpty()
  await input.fill(password)
  await dialog.getByRole('button', { name: 'Подтвердить завершение' }).click()
  await expect(page.getByRole('heading', { name: 'Вход в хранилище' })).toBeVisible()
  await expect(page.getByText('report.txt')).toHaveCount(0)
  expect(browserErrors).toEqual([])
  expect(await page.evaluate(() => [localStorage.length, sessionStorage.length])).toEqual([0, 0])
})

test('missing Web Locks fails closed before requesting a session', async ({ page, context }) => {
  const fixture = await mockApi(context, null)
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'locks', { value: undefined })
  })
  await page.goto('/')
  await expect(
    page.getByRole('heading', { name: 'Требуется поддерживаемый браузер' }),
  ).toBeVisible()
  expect(fixture.calls.filter((call) => call.path.startsWith('/api/'))).toEqual([])
})

test('session management displays more than five sessions when allowed by the server', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  fixture.custom = async (route) => {
    if (!route.request().url().endsWith('/api/sessions/query')) return false
    const item = {
      createdAt: '2026-11-27T08:20:03Z',
      lastSeenAt: '2026-11-27T11:10:03Z',
      expiresAt: '2026-11-27T16:20:03Z',
    }
    await route.fulfill({
      json: [
        { ...item, id: oldId, current: true },
        ...Array.from({ length: 5 }, (_, index) => ({
          ...item,
          id: `${newId.slice(0, -1)}${index}`,
          current: false,
        })),
      ],
    })
    return true
  }
  await page.goto('/')
  await page.getByRole('button', { name: 'Сессии' }).click()
  const dialog = page.getByRole('dialog', { name: 'Активные сессии' })
  await dialog.getByLabel('Текущий пароль').fill('test-fixture-password')
  await dialog.getByRole('button', { name: 'Показать сессии' }).click()
  await expect(dialog.getByRole('checkbox')).toHaveCount(6)
})

test('returning to the login form checks the session and preserves the fields', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context, null)
  await page.goto('/')
  const login = page.getByLabel('Логин')
  const password = page.getByLabel('Пароль', { exact: true })
  const submit = page.getByRole('button', { name: 'Войти' })
  const attempts = () =>
    fixture.calls.filter((call) => call.path === '/api/session' && call.method === 'POST')
  await login.fill('anna')
  await password.fill('test-fixture-password')

  const releaseCheck = deferred()
  fixture.custom = async (route) => {
    const request = route.request()
    if (request.method() === 'GET' && new URL(request.url()).pathname === '/api/session') {
      await releaseCheck.promise
    }
    return false
  }
  try {
    const recheck = page.waitForRequest(
      (request) => request.method() === 'GET' && new URL(request.url()).pathname === '/api/session',
    )
    await page.evaluate(() => window.dispatchEvent(new Event('focus')))
    await recheck
    await expect(login).toHaveValue('anna')
    await expect(password).toHaveValue('test-fixture-password')
    await expect(password).toBeFocused()
    await expect(submit).toBeDisabled()
    await page.keyboard.press('Enter')
  } finally {
    releaseCheck.resolve()
  }

  await expect(submit).toBeEnabled()
  await expect(login).toHaveValue('anna')
  await expect(password).toHaveValue('test-fixture-password')
  await expect(password).toBeFocused()
  expect(attempts()).toHaveLength(0)
  await page.keyboard.press('Enter')
  await expect(page.getByRole('button', { name: 'Сессии' })).toBeVisible()
  expect(attempts()).toHaveLength(1)
})

test('login fields survive a failed focus recheck and a successful retry', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context, null)
  await page.goto('/')
  const login = page.getByLabel('Логин')
  const password = page.getByLabel('Пароль', { exact: true })
  await login.fill('anna')
  await password.fill('test-fixture-password')

  fixture.custom = async (route) => {
    const request = route.request()
    if (request.method() !== 'GET' || new URL(request.url()).pathname !== '/api/session') {
      return false
    }
    await route.fulfill(fixtureError(503, 'service_unavailable'))
    return true
  }
  await page.evaluate(() => window.dispatchEvent(new Event('focus')))
  await expect(page.getByRole('heading', { name: 'Не удалось проверить сессию' })).toBeVisible()
  await expect(login).toBeHidden()
  fixture.custom = undefined
  await page.getByRole('button', { name: 'Проверить снова' }).click()
  await expect(page.getByRole('button', { name: 'Войти' })).toBeEnabled()
  await expect(login).toHaveValue('anna')
  await expect(password).toHaveValue('test-fixture-password')
  expect(fixture.calls.filter((call) => call.method === 'POST')).toHaveLength(0)
})

test('login Retry-After survives a focus recheck and does not replay the request', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context, null)
  fixture.custom = async (route) => {
    if (route.request().method() !== 'POST') return false
    await route.fulfill({ ...fixtureError(429, 'rate_limited'), headers: { 'Retry-After': '2' } })
    return true
  }
  await page.goto('/')
  await page.getByLabel('Логин').fill('anna')
  const password = page.getByLabel('Пароль', { exact: true })
  await password.fill('test-fixture-password')
  await page.keyboard.press('Tab')
  await expect(page.getByRole('button', { name: 'Показать пароль' })).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(password).toHaveAttribute('type', 'text')
  await expect(page.getByRole('button', { name: 'Скрыть пароль' })).toBeFocused()
  await page.keyboard.press('Space')
  await expect(password).toHaveAttribute('type', 'password')
  await expect(password).toHaveValue('test-fixture-password')
  await page.getByRole('button', { name: 'Войти' }).click()
  await expect(page.getByText('Слишком много запросов.', { exact: false })).toBeVisible()
  const recheck = page.waitForResponse('**/api/session')
  await page.evaluate(() => window.dispatchEvent(new Event('focus')))
  expect((await recheck).status()).toBe(204)
  await expect(page.getByText('Слишком много запросов.', { exact: false })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Войти' })).toBeDisabled()
  await expect(page.getByRole('button', { name: 'Войти' })).toBeEnabled()
  expect(fixture.calls.filter((call) => call.method === 'POST')).toHaveLength(1)
})

test('a missing sessions chunk leaves the file list visible and offers reload', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  fixture.files = [file(1, 'report.txt')]
  const chunk = /\/assets\/SessionDialog-[\w-]+\.js$/
  await context.route(chunk, (route) => route.fulfill({ status: 404 }))
  const errors = await watchBrowser(page)
  await page.goto('/')
  await page.getByRole('button', { name: 'Сессии' }).click()
  await expect(page.getByRole('alert')).toContainText('Не удалось загрузить раздел.')
  await expect(page.getByText('report.txt')).toBeVisible()
  expect(errors).toEqual([])
  await context.unroute(chunk)
  await page.getByRole('button', { name: 'Обновить страницу' }).click()
  await page.getByRole('button', { name: 'Сессии' }).click()
  await expect(page.getByRole('dialog', { name: 'Активные сессии' })).toBeVisible()
})
