import { randomUUID } from 'node:crypto'
import { readFile } from 'node:fs/promises'
import { request } from 'node:https'
import { expect, test, type Locator, type Response, type Route } from '@playwright/test'
import type { FileMeta, StorageUsage } from '../src/api/client'
import { watchBrowser } from './browser-fixture'

function required(name: string) {
  const value = process.env[name]
  if (!value) throw new Error(`Missing ${name}`)
  return value
}

async function proxyHttps(route: Route, origin: URL, ca: Buffer) {
  const browserRequest = route.request()
  const url = new URL(browserRequest.url())
  if (url.origin !== origin.origin) {
    await route.abort('blockedbyclient')
    return
  }
  const headers = await browserRequest.allHeaders()
  const payload = browserRequest.postDataBuffer()
  for (const name of [
    'accept-encoding',
    'connection',
    'content-length',
    'host',
    'transfer-encoding',
  ]) {
    delete headers[name]
  }
  if (payload) headers['content-length'] = String(payload.length)
  const reply = await new Promise<{
    status: number
    headers: Record<string, string>
    body: Buffer
  }>((resolve, reject) => {
    const upstream = request(
      url,
      {
        method: browserRequest.method(),
        port: process.env.FSS_E2E_CONNECT_PORT || url.port,
        rejectUnauthorized: true,
        ca,
        headers: { ...headers, host: url.host },
        timeout: 15_000,
      },
      (response) => {
        const parts: Buffer[] = []
        response.on('data', (part: Buffer) => parts.push(part))
        response.on('error', reject)
        response.on('end', () => {
          const forwarded: Record<string, string> = {}
          for (const [name, value] of Object.entries(response.headers)) {
            if (name === 'transfer-encoding' || name === 'connection' || value === undefined)
              continue
            forwarded[name] = Array.isArray(value)
              ? value.join(name === 'set-cookie' ? '\n' : ', ')
              : value
          }
          resolve({
            status: response.statusCode ?? 502,
            headers: forwarded,
            body: Buffer.concat(parts),
          })
        })
      },
    )
    upstream.on('timeout', () => upstream.destroy(new Error('HTTPS request timed out')))
    upstream.on('error', reject)
    upstream.end(payload ?? undefined)
  })
  await route.fulfill(reply)
  return reply.headers
}

async function submitPassword(field: Locator, submit: Locator, password: string) {
  try {
    await field.fill(password, { timeout: 3000 })
    await submit.click({ timeout: 3000 })
  } catch {
    await field.clear({ timeout: 500 }).catch(() => undefined)
    throw new Error('Не удалось отправить форму пароля в тестовом интерфейсе.')
  }
}

test('real HTTPS Nginx and API serve the UI, files and own sessions', async ({ page, context }) => {
  test.setTimeout(75_000)
  const origin = new URL(required('FSS_E2E_ORIGIN'))
  if (origin.protocol !== 'https:') throw new Error('FSS_E2E_ORIGIN must use HTTPS')
  const ca = await readFile(required('FSS_E2E_CA_FILE'))
  const login = required('FSS_E2E_LOGIN')
  const password = required('FSS_E2E_PASSWORD')
  const errors = await watchBrowser(page)
  let downloadHeaders: Record<string, string> | undefined
  const storageReads: Response[] = []
  page.on('response', (response) => {
    if (
      response.url() === `${origin.origin}/api/storage` &&
      response.request().method() === 'GET'
    ) {
      storageReads.push(response)
    }
  })
  await page.route('**/*', async (route) => {
    const headers = await proxyHttps(route, origin, ca)
    if (route.request().url().endsWith('/download')) downloadHeaders = headers
  })

  const home = await page.goto(origin.href)
  expect(home?.status()).toBe(200)
  const nonce = await page.locator('meta[name=csp-nonce]').getAttribute('content')
  expect(nonce).toMatch(/^[0-9a-f]{32}$/)
  await expect(page.locator('meta[name=fss-request-timeout]')).toHaveAttribute(
    'content',
    /^[1-9]\d*$/,
  )
  expect(await home?.headerValue('Content-Security-Policy')).toContain(`'nonce-${nonce}'`)
  const loginHeading = page.getByRole('heading', { name: 'Вход в хранилище' })
  async function signIn() {
    await expect(loginHeading).toBeVisible()
    await page.getByLabel('Логин').fill(login)
    await submitPassword(
      page.getByLabel('Пароль', { exact: true }),
      page.getByRole('button', { name: 'Войти' }),
      password,
    )
    await expect(page.getByRole('heading', { name: 'Ваши файлы' })).toBeVisible()
    await expect(page.getByText('Антивирусная проверка отключена', { exact: true })).toBeVisible()
    expect(
      (await context.cookies()).some(
        (cookie) =>
          cookie.name === '__Host-fss_session' &&
          cookie.httpOnly &&
          cookie.secure &&
          cookie.sameSite === 'Lax' &&
          cookie.path === '/',
      ),
    ).toBe(true)
  }
  await signIn()

  const meter = page.getByRole('progressbar', { name: 'Заполнение хранилища' })
  async function latestUsage(): Promise<StorageUsage | undefined> {
    const response = storageReads.at(-1)
    if (!response?.ok()) return
    expect(await response.headerValue('cache-control')).toBe('no-store')
    expect(await response.request().headerValue('X-FSS-Session')).toBeTruthy()
    return response.json() as Promise<StorageUsage>
  }

  await expect(meter).toBeVisible()
  const baseline = await latestUsage()
  if (!baseline) throw new Error('The initial authenticated storage response was unavailable')
  await expect(meter).toHaveAttribute('value', String(baseline.usedBytes))

  const prefix = `fss-ui-${randomUUID()}`
  const boundary = `${prefix}${'я'.repeat(106)}`
  expect(Buffer.byteLength(boundary)).toBe(255)
  const names = [`${prefix}-a"b`, `${prefix}-a%22b`, boundary]
  const [removedName, fileName] = names
  const fixture = Buffer.from([0x00, 0xff, 0x80, 0xc0, 0x01])
  await page
    .locator('input[type=file]')
    .setInputFiles(
      names.map((name) => ({ name, mimeType: 'application/octet-stream', buffer: fixture })),
    )
  const published: FileMeta[] = []
  let sessionId = ''
  page.on('response', async (res) => {
    if (
      res.request().method() !== 'PATCH' ||
      !res.url().startsWith(`${origin.origin}/api/uploads/`)
    ) {
      return
    }
    sessionId = (await res.request().headerValue('X-FSS-Session')) ?? ''
    const body: { file?: FileMeta } = await res.json()
    if (res.ok() && body.file) published.push(body.file)
  })
  await page.getByRole('button', { name: 'Загрузить', exact: true }).click()
  await expect(page.getByRole('list', { name: 'Загрузки' }).getByText(/^Загружен/)).toHaveCount(3)
  await expect.poll(() => published.length).toBe(3)
  const uploadedFiles = names.map((name) => published.find((file) => file.fileName === name)!)
  expect(uploadedFiles.map((file) => file?.fileName)).toEqual(names)
  expect(uploadedFiles.map((file) => file.antivirusStatus)).toEqual(names.map(() => 'not_scanned'))
  const uploadedUsage = {
    ...baseline,
    usedBytes: baseline.usedBytes + fixture.length * names.length,
    usedFiles: baseline.usedFiles + names.length,
  }
  await expect.poll(latestUsage).toEqual(uploadedUsage)
  await expect(meter).toHaveAttribute('value', String(uploadedUsage.usedBytes))
  const download = page.getByRole('button', { name: `Скачать ${fileName}` })
  await expect(download).toBeVisible()
  const downloadEvent = page.waitForEvent('download')
  await download.click()
  const item = await downloadEvent
  expect(item.suggestedFilename()).toBe(fileName)
  const content = await item.createReadStream()
  const parts: Buffer[] = []
  for await (const part of content) parts.push(part)
  expect(Buffer.concat(parts)).toEqual(fixture)
  await expect.poll(() => downloadHeaders?.['content-type']).toBe('application/octet-stream')
  expect(downloadHeaders?.['content-disposition']).toMatch(/^attachment;/)
  expect(downloadHeaders?.['x-content-type-options']?.split(/,\s*/)).toContain('nosniff')
  expect(downloadHeaders?.['cache-control']).toBe('no-store')

  const removedCheck = page.getByRole('checkbox', { name: `Выбрать ${removedName}` })
  await removedCheck.check()
  const removeStatus = await page.evaluate(
    async ({ fileId, sessionId }) =>
      (
        await fetch('/api/files', {
          method: 'DELETE',
          headers: {
            'Content-Type': 'application/json',
            'X-FSS-CSRF': '1',
            'X-FSS-Session': sessionId,
          },
          body: JSON.stringify([fileId]),
        })
      ).status,
    { fileId: uploadedFiles[0].id, sessionId },
  )
  expect(removeStatus).toBe(200)
  const refused = page.waitForResponse(
    (res) => res.url().endsWith('/download') && res.status() === 404,
  )
  await page.getByRole('button', { name: `Скачать ${removedName}` }).click()
  const rejected = await refused
  expect(await rejected.headerValue('X-Frame-Options')).toBe('SAMEORIGIN')
  expect(await rejected.headerValue('Content-Security-Policy')).toContain("frame-ancestors 'self'")
  await expect(page.getByText('Файл недоступен.', { exact: false })).toBeVisible()
  await expect(page).toHaveURL(origin.href)
  await expect(removedCheck).toBeChecked()
  await removedCheck.uncheck()

  await page.getByRole('checkbox', { name: `Выбрать ${fileName}` }).check()
  await page.getByRole('checkbox', { name: `Выбрать ${names[2]}` }).check()
  await page.getByRole('button', { name: 'Удалить выбранные (2)' }).click()
  await page
    .getByRole('dialog', { name: 'Удалить выбранные файлы?' })
    .getByRole('button', { name: 'Удалить', exact: true })
    .click()
  await expect(page.getByText('Удалено файлов: 2. Недоступно: 0.')).toBeVisible()
  await expect(download).toHaveCount(0)
  await expect.poll(latestUsage, { timeout: 40_000 }).toEqual(baseline)
  await expect(meter).toHaveAttribute('value', String(baseline.usedBytes))

  await page.getByRole('button', { name: 'Сессии' }).click()
  const sessions = page.getByRole('dialog', { name: 'Активные сессии' })
  const verification = sessions.getByLabel('Текущий пароль')
  await submitPassword(
    verification,
    sessions.getByRole('button', { name: 'Показать сессии' }),
    password,
  )
  await sessions.locator('li').filter({ hasText: 'Текущая' }).getByRole('checkbox').check()
  await sessions.getByRole('button', { name: 'Завершить выбранные' }).click()
  await submitPassword(
    verification,
    sessions.getByRole('button', { name: 'Подтвердить завершение' }),
    password,
  )
  await expect(loginHeading).toBeVisible()
  expect((await context.cookies()).some((cookie) => cookie.name === '__Host-fss_session')).toBe(
    false,
  )

  await signIn()
  const logout = page.waitForResponse(
    (res) => res.url() === `${origin.origin}/api/session` && res.request().method() === 'DELETE',
  )
  await page.getByRole('button', { name: 'Выйти' }).click()
  expect((await logout).status()).toBe(204)
  await expect(loginHeading).toBeVisible()
  expect((await context.cookies()).some((cookie) => cookie.name === '__Host-fss_session')).toBe(
    false,
  )
  expect(errors).toEqual([])
})
