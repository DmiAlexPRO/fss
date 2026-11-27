import { expect, test, type Page } from '@playwright/test'
import {
  deferred,
  file,
  fixtureError,
  mockApi,
  newId,
  nonce,
  oldId,
  user,
  watchBrowser,
} from './browser-fixture'

function uploadButton(page: Page) {
  return page.getByRole('button', { name: 'Загрузить', exact: true })
}

async function chooseFile(page: Page, name = 'notes.txt') {
  await page.locator('input[type=file]').setInputFiles({
    name,
    mimeType: 'text/plain',
    buffer: Buffer.from('example'),
  })
}

async function signIn(page: Page, login: string) {
  await page.getByLabel('Логин').fill(login)
  await page.getByLabel('Пароль', { exact: true }).fill('test-fixture-password')
  await page.getByRole('button', { name: 'Войти' }).click()
}

test('bootstrap and authenticated requests use their runtime timeouts', async ({
  page,
  context,
}) => {
  await mockApi(context, null, 47)
  await page.addInitScript(() => {
    const timeouts: number[] = []
    Reflect.set(window, 'fssTestTimeouts', timeouts)
    const original = AbortSignal.timeout
    AbortSignal.timeout = (milliseconds) => {
      timeouts.push(milliseconds)
      return original(milliseconds)
    }
  })
  await page.goto('/')
  await expect(page.getByRole('heading', { name: 'Вход в хранилище' })).toBeVisible()
  expect(await page.evaluate(() => Reflect.get(window, 'fssTestTimeouts'))).toEqual([52_000])
  await signIn(page, 'anna')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await expect(page.getByRole('progressbar', { name: 'Заполнение хранилища' })).toBeVisible()
  const deadlines: unknown = await page.evaluate(() => Reflect.get(window, 'fssTestTimeouts'))
  expect(deadlines).toEqual([52_000, 52_000, 52_000, 20_000, 20_000])
})

test('usage comes from storage reservations and reports stale values or exceeded quotas', async ({
  page,
  context,
}, info) => {
  const browserErrors = await watchBrowser(page)
  const fixture = await mockApi(context)
  const storageRequest = deferred()
  const release = deferred()
  fixture.storage = {
    usedBytes: 1024 ** 3,
    usedFiles: 8,
    quotaBytes: 2 * 1024 ** 3,
    quotaFiles: 25,
  }
  fixture.custom = async (route) => {
    if (!route.request().url().endsWith('/api/storage')) return false
    expect(await route.request().headerValue('X-FSS-Session')).toBe(oldId)
    expect(await route.request().headerValue('X-FSS-CSRF')).toBeNull()
    storageRequest.resolve()
    await release.promise
    return false
  }

  try {
    await page.goto('/')
    await storageRequest.promise
    await expect(page.getByText('Загружаем данные хранилища…')).toBeVisible()
    const meter = page.getByRole('progressbar', { name: 'Заполнение хранилища' })
    await expect(meter).toHaveCount(0)
    release.resolve()
    await expect(page.getByText('Пока нет файлов')).toBeVisible()
    await expect(meter).toHaveAttribute('aria-valuetext', '50 %, 1 ГиБ из 2 ГиБ')
    await expect(page.getByText('8 из 25 файлов')).toBeVisible()
    await page.screenshot({ path: info.outputPath('storage-desktop.png') })

    fixture.custom = async (route) => {
      if (!route.request().url().endsWith('/api/storage')) return false
      await route.fulfill(fixtureError(503, 'service_unavailable'))
      return true
    }
    const refresh = page.getByRole('button', { name: 'Обновить список' })
    await refresh.click()
    await expect(page.getByText('Не удалось обновить. Показаны последние данные.')).toBeVisible()
    await expect(meter).toHaveAttribute('aria-valuetext', '50 %, 1 ГиБ из 2 ГиБ')

    fixture.custom = undefined
    fixture.storage = { ...fixture.storage, quotaBytes: 512 * 1024 ** 2, quotaFiles: 7 }
    await refresh.click()
    await expect(meter).toHaveAttribute('aria-valuetext', '200 %, 1 ГиБ из 512 МиБ')
    await expect(meter).toHaveAttribute('value', String(512 * 1024 ** 2))
    await expect(page.getByText('8 из 7 файлов')).toBeVisible()
    await expect(page.getByText('Показаны последние данные.', { exact: false })).toHaveCount(0)
    await page.setViewportSize({ width: 375, height: 780 })
    await expect(meter).toBeVisible()
    await expect(page.getByText('8 из 7 файлов')).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(375)
    expect(browserErrors).toEqual([])
    await page.screenshot({ path: info.outputPath('storage-mobile.png') })
  } finally {
    release.resolve()
  }
})

test('file picker accepts any extension and an empty file without extension', async ({
  page,
  context,
}) => {
  await mockApi(context)
  await page.goto('/')
  await expect(page.getByText('Любые типы файлов', { exact: false })).toBeVisible()

  const picker = page.locator('input[type=file]')
  await expect(picker).not.toHaveAttribute('accept', /.+/)
  await picker.setInputFiles([
    { name: 'opaque.custom', mimeType: 'application/octet-stream', buffer: Buffer.from([0, 255]) },
    { name: 'EMPTY', mimeType: '', buffer: Buffer.alloc(0) },
  ])
  const batch = page.getByRole('list', { name: 'Файлы для загрузки' })
  await expect(batch.getByRole('listitem')).toHaveText(['opaque.custom', 'EMPTY'])
  await expect(uploadButton(page)).toBeEnabled()
})

test('upload accepts only 201 and replaces an initially delayed list under strict CSP', async ({
  page,
  context,
}, info) => {
  const browserErrors = await watchBrowser(page)
  const fixture = await mockApi(context)
  const delayedList = deferred()
  const releaseList = deferred()
  const delayedUpload = deferred()
  const releaseUpload = deferred()
  let listCalls = 0
  fixture.custom = async (route) => {
    const request = route.request()
    const method = request.method()
    if (!request.url().endsWith('/api/files')) return false
    if (method === 'GET' && ++listCalls === 1) {
      delayedList.resolve()
      await releaseList.promise
      await route.fulfill({ json: [file(3, 'stale.txt')] }).catch(() => undefined)
      return true
    }
    if (method !== 'POST') return false
    expect(await request.headerValue('X-FSS-Session')).toBe(oldId)
    expect(await request.headerValue('X-FSS-CSRF')).toBe('1')
    expect(await request.headerValue('Content-Type')).toMatch(/^multipart\/form-data; boundary=/)
    expect(request.postData()).toContain('name="files"; filename="notes.txt"')
    fixture.storage.usedFiles = 1
    delayedUpload.resolve()
    await releaseUpload.promise
    fixture.files = [file(1, 'notes.txt', 'not_scanned')]
    await route.fulfill({ status: 201, json: fixture.files })
    return true
  }
  try {
    await page.goto('/')
    await delayedList.promise
    await expect(page.getByRole('main')).toBeFocused()
    await expect(page.getByText('Антивирусная проверка отключена', { exact: true })).toBeVisible()
    await chooseFile(page)
    await uploadButton(page).click()
    await delayedUpload.promise
    await expect(page.getByText('1 из 1 000 файлов')).toBeVisible({ timeout: 10_000 })
    await expect(page.getByText(/Передаём файлы…|Ждём ответа сервера…/)).toBeVisible()
    await expect(page.getByText('Файлы загружены.', { exact: false })).toHaveCount(0)
    await expect(page.getByRole('table').getByText('notes.txt')).toHaveCount(0)
    releaseUpload.resolve()
    await expect(page.getByText('Файлы загружены. Антивирусная проверка отключена.')).toBeVisible()
    await expect(page.getByText('Не проверен антивирусом')).toBeVisible()
    expect(listCalls).toBe(2)
    releaseList.resolve()
    await expect(page.getByText('stale.txt')).toHaveCount(0)

    const checkbox = page.getByRole('checkbox', { name: 'Выбрать notes.txt' })
    await checkbox.focus()
    await page.keyboard.press('Space')
    await expect(checkbox).toBeChecked()
    const remove = page.getByRole('button', { name: 'Удалить выбранные (1)' })
    await remove.focus()
    await page.keyboard.press('Enter')
    const dialog = page.getByRole('dialog', { name: 'Удалить выбранные файлы?' })
    await expect(dialog).toBeVisible()
    await expect(dialog.getByRole('button', { name: 'Отмена' })).toBeFocused()
    await page.keyboard.press('Escape')
    await expect(dialog).toBeHidden()
    await expect(remove).toBeFocused()
    await expect(page.getByRole('button', { name: 'Скачать notes.txt' })).toBeEnabled()

    const style = await page.evaluate(() => ({
      count: document.querySelectorAll('style[data-css-hash]').length,
      missingNonce: Array.from(document.querySelectorAll('style[data-css-hash]')).filter(
        (tag) =>
          (tag as HTMLStyleElement).nonce !==
          document.querySelector<HTMLMetaElement>('meta[name=csp-nonce]')?.content,
      ).length,
    }))
    expect(style.count).toBeGreaterThan(0)
    expect(style.missingNonce).toBe(0)
    expect(await page.locator('meta[name=csp-nonce]').getAttribute('content')).toBe(nonce)
    expect(browserErrors).toEqual([])
    await page.screenshot({ path: info.outputPath('workspace-desktop.png') })
    await page.setViewportSize({ width: 375, height: 780 })
    await expect(page.getByText('notes.txt', { exact: true })).toBeVisible()
    await expect(page.getByText('200 КиБ', { exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: 'Скачать notes.txt' })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(375)
    await page.screenshot({ path: info.outputPath('workspace-mobile.png') })
  } finally {
    releaseUpload.resolve()
    releaseList.resolve()
  }
})

test('a new file reported as scanned does not confirm an upload', async ({ page, context }) => {
  const fixture = await mockApi(context)
  fixture.custom = async (route) => {
    if (route.request().method() !== 'POST') return false
    await route.fulfill({ status: 201, json: [file(1, 'notes.txt', 'clean')] })
    return true
  }
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await chooseFile(page)
  await uploadButton(page).click()
  await expect(page.getByText('Получен неожиданный ответ сервера.', { exact: false })).toBeVisible()
  await expect(page.getByText('Файлы загружены.', { exact: false })).toHaveCount(0)
})

test('unknown upload and refresh attempts never replay a mutation; confirmed partial deletion survives a failed refresh', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  fixture.files = [file(1, 'a.txt'), file(2, 'b.txt')]
  fixture.storage.usedFiles = 2
  let failList = false
  fixture.custom = async (route) => {
    const request = route.request()
    if (!request.url().endsWith('/api/files')) return false
    if (request.method() === 'POST') {
      failList = true
      fixture.files.push(file(3, 'notes.txt'))
      fixture.storage.usedFiles = fixture.files.length
      await route.abort('connectionreset')
      return true
    }
    if (request.method() === 'DELETE') {
      expect(request.postDataJSON()).toEqual([1, 2])
      failList = true
      fixture.files = fixture.files.filter(({ id }) => id === 3)
      fixture.storage.usedFiles = fixture.files.length
      await route.fulfill({ json: { deletedIds: [1], errors: [{ id: 2, code: 'not_found' }] } })
      return true
    }
    if (!failList) return false
    failList = false
    await route.fulfill(fixtureError(503, 'service_unavailable'))
    return true
  }

  await page.goto('/')
  await expect(page.getByText('a.txt', { exact: true })).toBeVisible()
  await expect(page.getByText('2 из 1 000 файлов')).toBeVisible()
  await chooseFile(page)
  await uploadButton(page).click()
  await expect(
    page.getByText('Неизвестно, выполнилась ли операция.', { exact: false }),
  ).toBeVisible()
  await expect(page.getByText('Не удалось обновить список.', { exact: false })).toBeVisible()
  await expect(page.getByText('3 из 1 000 файлов')).toBeVisible()
  await expect(uploadButton(page)).toBeDisabled()
  await page.getByRole('button', { name: 'Обновить список' }).click()
  await expect(uploadButton(page)).toBeEnabled()
  await expect(page.getByRole('button', { name: 'Скачать notes.txt' })).toBeVisible()
  expect(
    fixture.calls.filter((entry) => entry.method === 'POST' && entry.path === '/api/files'),
  ).toHaveLength(1)
  await page.getByRole('checkbox', { name: 'Выбрать a.txt' }).check()
  await page.getByRole('checkbox', { name: 'Выбрать b.txt' }).check()
  await page.getByRole('button', { name: 'Удалить выбранные (2)' }).click()
  await page.getByRole('button', { name: 'Удалить', exact: true }).click()
  await expect(page.getByText('Удалено файлов: 1. Недоступно: 1.')).toBeVisible()
  await expect(page.getByText('1 из 1 000 файлов')).toBeVisible()
  await expect(page.getByText('Не удалось обновить список.', { exact: false })).toBeVisible()
  expect(fixture.calls.filter((entry) => entry.method === 'DELETE')).toHaveLength(1)
})

for (const source of ['focus', 'manual']) {
  test(`a foreground refresh waits for the post-upload read while replacing a ${source} read`, async ({
    page,
    context,
  }) => {
    const fixture = await mockApi(context)
    fixture.files = [file(1, 'cached.txt')]
    const started = [deferred(), deferred()]
    const release = [deferred(), deferred()]
    let reads = 0
    fixture.custom = async (route) => {
      if (!route.request().url().endsWith('/api/files')) return false
      if (route.request().method() === 'POST') {
        await route.abort('connectionreset')
        return true
      }
      const read = reads++
      if (read !== 1 && read !== 2) return false
      started[read - 1].resolve()
      await release[read - 1].promise
      if (read === 1) await route.fulfill({ json: [file(2, 'stale.txt')] }).catch(() => undefined)
      else await route.fulfill(fixtureError(503, 'service_unavailable'))
      return true
    }

    const cached = page.getByText('cached.txt', { exact: true })
    try {
      await page.goto('/')
      await expect(cached).toBeVisible()
      await chooseFile(page)
      if (source === 'focus') await page.evaluate(() => window.dispatchEvent(new Event('focus')))
      else await page.getByRole('button', { name: 'Обновить список' }).click()
      await started[0].promise
      await uploadButton(page).click()
      await started[1].promise
      const foreground = page.waitForResponse('**/api/session')
      await page.evaluate(() => window.dispatchEvent(new Event('focus')))
      await foreground
      await expect(cached).toBeVisible()
      await expect(uploadButton(page)).toBeDisabled()
      release[0].resolve()
      release[1].resolve()
      await expect(page.getByText('Не удалось обновить список.', { exact: false })).toBeVisible()
      await expect(uploadButton(page)).toBeDisabled()
      await expect(page.getByText('stale.txt')).toHaveCount(0)
      expect(reads).toBe(3)
      await page.getByRole('button', { name: 'Обновить список' }).click()
      await expect(uploadButton(page)).toBeEnabled()
    } finally {
      release.forEach((entry) => entry.resolve())
    }
  })
}

test('browser filenames round-trip through distinct multipart values', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  const names = ['a"b', 'a%22b', `${'я'.repeat(127)}x`]
  fixture.custom = async (route) => {
    if (route.request().method() !== 'POST') return false
    expect(await route.request().headerValue('X-FSS-Filename-Encoding')).toBe('percent-utf8')
    const wireNames = Array.from(
      (route.request().postData() ?? '').matchAll(/name="files"; filename="([^"]+)"/g),
      (match) => match[1],
    )
    expect(wireNames).toEqual(['a%22b', 'a%2522b', `${'%D1%8F'.repeat(127)}x`])
    fixture.files = wireNames.map((name, i) => file(i + 1, decodeURIComponent(name)))
    await route.fulfill({ status: 201, json: fixture.files })
    return true
  }
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await page
    .locator('input[type=file]')
    .setInputFiles(
      names.map((name) => ({ name, mimeType: 'text/plain', buffer: Buffer.from('example') })),
    )
  await uploadButton(page).click()
  for (const name of names) await expect(page.getByText(name, { exact: true })).toBeVisible()
})

test('native downloads preserve selection on 404 and respect the rate-limit deadline', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  const name = 'файл с пробелом.txt'
  fixture.files = [file(1, name, 'clean')]
  let error: ReturnType<typeof fixtureError> | undefined
  const downloadRequests = () => fixture.calls.filter((call) => call.path.endsWith('/download'))
  fixture.custom = async (route) => {
    if (!route.request().url().endsWith('/download')) return false
    const headers = {
      'Content-Security-Policy': "default-src 'none'; frame-ancestors 'self'",
      'X-Frame-Options': 'SAMEORIGIN',
    }
    await route.fulfill(
      error
        ? {
            ...error,
            headers: error.json.retryAfterSeconds
              ? { ...headers, 'Retry-After': String(error.json.retryAfterSeconds) }
              : headers,
          }
        : {
            body: 'file bytes',
            contentType: 'application/octet-stream',
            headers: {
              ...headers,
              'Content-Disposition': `attachment; filename="download"; filename*=UTF-8''${encodeURIComponent(name)}`,
            },
          },
    )
    return true
  }
  await page.goto('/')
  await expect(page.getByText('Угроз не обнаружено при проверке')).toBeVisible()
  const checked = page.getByRole('checkbox', { name: `Выбрать ${name}` })
  await checked.check()
  const download = page.getByRole('button', { name: `Скачать ${name}` })
  const event = page.waitForEvent('download')
  await download.click()
  const completed = await event
  expect(completed.suggestedFilename()).toBe(name)
  expect(await completed.failure()).toBeNull()

  error = fixtureError(404, 'not_found')
  await download.click()
  await expect(page.getByRole('alert')).toContainText('Файл недоступен.')
  await expect(checked).toBeChecked()
  await expect(download).toBeEnabled()
  expect(downloadRequests()).toHaveLength(2)

  error = fixtureError(429, 'rate_limited', 4)
  await download.click()
  await expect(page.getByRole('alert')).toContainText('Слишком много запросов.')
  await expect(page.getByRole('alert')).toContainText(/Повтор доступен через [34] с\./)
  await expect(download).toBeDisabled()
  await expect(checked).toBeChecked()
  await expect(download).toBeEnabled({ timeout: 7_000 })
  expect(downloadRequests()).toHaveLength(3)
  await expect(page).toHaveURL('https://fss.test/')
})

test('a download 401 rechecks the session and removes the expired workspace', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  fixture.files = [file(1, 'private.txt')]
  fixture.custom = async (route) => {
    if (!route.request().url().endsWith('/download')) return false
    fixture.current = null
    await route.fulfill({
      ...fixtureError(401, 'authentication_required'),
      headers: {
        'Content-Security-Policy': "default-src 'none'; frame-ancestors 'self'",
        'X-Frame-Options': 'SAMEORIGIN',
      },
    })
    return true
  }
  await page.goto('/')
  await page.getByRole('checkbox', { name: 'Выбрать private.txt' }).check()
  await expect(page.getByRole('progressbar', { name: 'Заполнение хранилища' })).toBeVisible()
  const before = fixture.calls.length
  await page.getByRole('button', { name: 'Скачать private.txt' }).click()
  await expect(page.getByRole('heading', { name: 'Вход в хранилище' })).toBeVisible()
  await expect(page.getByText('private.txt', { exact: true })).toHaveCount(0)
  expect(fixture.calls.slice(before).map(({ path }) => path)).toEqual([
    '/api/files/1/download',
    '/api/session',
  ])
  await expect(page).toHaveURL('https://fss.test/')
})

test('an unavailable workspace chunk can be recovered by reloading an old login tab', async ({
  context,
  page,
}) => {
  const fixture = await mockApi(context, null)
  await context.route(/\/assets\/FileWorkspace-[\w-]+\.js$/, (route) =>
    route.fulfill({ status: 404 }),
  )
  const errors = await watchBrowser(page)
  await page.goto('/')
  await signIn(page, 'anna')
  await expect(page.getByRole('alert')).toContainText('Не удалось загрузить раздел.')
  const reload = page.getByRole('button', { name: 'Обновить страницу' })
  await expect(reload).toBeVisible()
  await expect(page.getByRole('button', { name: 'Выйти' })).toBeEnabled()
  expect(errors).toEqual([])
  await context.unroute(/\/assets\/FileWorkspace-[\w-]+\.js$/)
  await reload.click()
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  expect(fixture.calls.filter(({ method }) => method === 'POST')).toHaveLength(1)
})

test('logout and in-place account changes clear previous files and abort their pending upload', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  fixture.files = [file(1, 'old-account-only.txt')]
  fixture.storage.usedBytes = 7 * 1024 ** 2
  const delayed = deferred()
  const release = deferred()
  fixture.custom = async (route) => {
    const request = route.request()
    if (request.url().endsWith('/api/files') && request.method() === 'POST') {
      delayed.resolve()
      await release.promise
      await route
        .fulfill({ status: 201, json: [file(1, 'old-account-only.txt')] })
        .catch(() => undefined)
      return true
    }
    if (request.url().endsWith('/api/session') && request.method() === 'POST') {
      expect(request.postDataJSON().login).toBe('boris')
      fixture.current = user(newId, 'boris')
      fixture.files = [file(2, 'new-account-only.txt')]
      fixture.storage.usedBytes = 13 * 1024 ** 2
      await route.fulfill({ json: fixture.current })
      return true
    }
    return false
  }
  try {
    await page.goto('/')
    await expect(page.getByText('old-account-only.txt')).toBeVisible()
    await expect(page.getByText('7 МиБ из 2 ГиБ')).toBeVisible()
    await chooseFile(page, 'old-upload.txt')
    const aborted = page.waitForEvent('requestfailed', {
      predicate: (request) => request.url().endsWith('/api/files') && request.method() === 'POST',
    })
    await uploadButton(page).click()
    await delayed.promise
    const second = await context.newPage()
    await second.goto('/')
    await expect(second.getByText('old-account-only.txt')).toBeVisible()
    await second.getByRole('button', { name: 'Выйти' }).click()
    await expect(second.getByRole('heading', { name: 'Вход в хранилище' })).toBeVisible()
    await aborted
    await signIn(second, 'boris')
    await expect(second.getByText('new-account-only.txt')).toBeVisible()
    await page.bringToFront()
    await expect(page.getByText('new-account-only.txt')).toBeVisible()
    await expect(page.getByText('13 МиБ из 2 ГиБ')).toBeVisible()
    release.resolve()
    await expect(page.getByText('old-account-only.txt')).toHaveCount(0)
    await expect(page.getByText('7 МиБ из 2 ГиБ')).toHaveCount(0)
    await expect(page.getByText('old-upload.txt')).toHaveCount(0)
    await expect(page.getByText('Файлы загружены.', { exact: false })).toHaveCount(0)
    const newReads = fixture.calls.filter(
      (call) => call.path === '/api/files' && call.sessionId === newId,
    )
    expect(newReads.length).toBeGreaterThanOrEqual(2)
  } finally {
    release.resolve()
  }
})

test('Web Locks serializes competing sign-ins and rechecks the cookie before sending credentials', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context, null)
  const firstRequest = deferred()
  const release = deferred()
  fixture.custom = async (route) => {
    const request = route.request()
    if (!request.url().endsWith('/api/session') || request.method() !== 'POST') return false
    expect(request.postDataJSON().login).toBe('anna')
    firstRequest.resolve()
    await release.promise
    fixture.current = user()
    await route.fulfill({
      json: fixture.current,
      headers: {
        'Set-Cookie': '__Host-fss_session=fixture-token; Secure; HttpOnly; SameSite=Lax; Path=/',
      },
    })
    return true
  }
  try {
    await page.goto('/')
    const second = await context.newPage()
    await second.goto('/')
    await signIn(page, 'anna')
    await firstRequest.promise
    await signIn(second, 'boris')
    await expect(second.getByRole('button', { name: 'Войти' })).toHaveClass(/ant-btn-loading/)
    release.resolve()
    await expect(page.getByRole('heading', { name: 'Ваши файлы' })).toBeVisible()
    await expect(second.getByRole('heading', { name: 'Ваши файлы' })).toBeVisible()
    expect(fixture.calls.filter((entry) => entry.method === 'POST')).toHaveLength(1)
    expect(
      (await context.cookies()).find((cookie) => cookie.name === '__Host-fss_session')?.httpOnly,
    ).toBe(true)
  } finally {
    release.resolve()
  }
})

test('online stays silent until the next action, which rechecks the session before the file list', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await expect(page.getByRole('progressbar', { name: 'Заполнение хранилища' })).toBeVisible()
  const before = fixture.calls.length
  await page.evaluate(() => {
    window.dispatchEvent(new Event('online'))
    window.dispatchEvent(new Event('online'))
  })
  expect(fixture.calls).toHaveLength(before)
  await page.getByRole('button', { name: 'Обновить список' }).click()
  await expect
    .poll(() =>
      fixture.calls
        .slice(before)
        .map((call) => call.path)
        .sort(),
    )
    .toEqual(['/api/files', '/api/session', '/api/storage'])
  expect(fixture.calls[before].path).toBe('/api/session')
})

test('a mismatched session header triggers a new session and never receives the other account’s files', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  fixture.files = [file(1, 'anna.txt')]
  await page.goto('/')
  await expect(page.getByText('anna.txt')).toBeVisible()
  await expect(page.getByRole('progressbar', { name: 'Заполнение хранилища' })).toBeVisible()
  await page.getByRole('checkbox', { name: 'Выбрать anna.txt' }).check()
  fixture.current = user(newId, 'boris')
  fixture.files = [file(1, 'boris.txt')]
  const before = fixture.calls.length
  await page.getByRole('button', { name: 'Обновить список' }).click()
  await expect(page.getByText('boris.txt')).toBeVisible()
  await expect(page.getByText('anna.txt')).toHaveCount(0)
  await expect(page.getByRole('checkbox', { name: 'Выбрать boris.txt' })).not.toBeChecked()
  expect(
    fixture.calls
      .slice(before)
      .filter(({ path }) => path !== '/api/storage')
      .map(({ path, sessionId }) => [path, sessionId]),
  ).toEqual([
    ['/api/files', oldId],
    ['/api/session', null],
    ['/api/files', newId],
  ])
})

test('Retry-After blocks uploads and releases the button without automatic replay', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  fixture.custom = async (route) => {
    if (route.request().method() !== 'POST') return false
    await route.fulfill({ ...fixtureError(429, 'rate_limited'), headers: { 'Retry-After': '2' } })
    return true
  }
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await chooseFile(page)
  await uploadButton(page).click()
  await expect(page.getByText('Повтор доступен через', { exact: false })).toBeVisible()
  await expect(uploadButton(page)).toBeDisabled()
  await expect(uploadButton(page)).toBeEnabled()
  expect(fixture.calls.filter((call) => call.method === 'POST')).toHaveLength(1)
})
