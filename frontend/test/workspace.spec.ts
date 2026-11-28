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
  expect(deadlines).toEqual([52_000, 52_000, 52_000, 20_000, 20_000, 20_000])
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
    releasingBytes: 0,
    releasingFiles: 0,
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
    await expect(meter).toHaveAttribute('aria-valuetext', '50 %, 1 ГБ из 2 ГБ')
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
    await expect(meter).toHaveAttribute('aria-valuetext', '50 %, 1 ГБ из 2 ГБ')

    fixture.custom = undefined
    fixture.storage = { ...fixture.storage, quotaBytes: 512 * 1024 ** 2, quotaFiles: 7 }
    await refresh.click()
    await expect(meter).toHaveAttribute('aria-valuetext', '200 %, 1 ГБ из 512 МБ')
    await expect(meter).toHaveAttribute('value', String(512 * 1024 ** 2))
    await expect(page.getByText('8 из 7 файлов')).toBeVisible()
    await expect(page.getByText('Показаны последние данные.', { exact: false })).toHaveCount(0)
    await page.setViewportSize({ width: 375, height: 780 })
    await expect(meter).toBeVisible()
    await expect(page.getByText('8 из 7 файлов')).toBeVisible()
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
      ),
    ).toBeLessThanOrEqual(0)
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
  await page.getByRole('button', { name: 'Убрать EMPTY из загрузки' }).click()
  await expect(batch.getByRole('listitem')).toHaveText(['opaque.custom'])
})

test('a long selection renders only visible rows in the upload picker', async ({
  page,
  context,
}) => {
  await mockApi(context)
  await page.goto('/')
  await page.locator('input[type=file]').setInputFiles(
    Array.from({ length: 30 }, (_, index) => ({
      name: `pick-${index + 1}.txt`,
      mimeType: 'text/plain',
      buffer: Buffer.from('x'),
    })),
  )
  const batch = page.getByRole('list', { name: 'Файлы для загрузки' })
  await expect(batch.getByRole('listitem').first()).toHaveText('pick-1.txt')
  expect(await batch.getByRole('listitem').count()).toBeLessThan(30)
  await expect(page.getByText('Выбрано файлов: 30')).toBeVisible()
  await page.setViewportSize({ width: 1280, height: 800 })
  await expect
    .poll(() => page.evaluate(() => document.documentElement.scrollHeight - innerHeight))
    .toBeLessThanOrEqual(0)
})

test('chunked upload publishes the file and replaces an initially delayed list under strict CSP', async ({
  page,
  context,
}, info) => {
  const browserErrors = await watchBrowser(page)
  const fixture = await mockApi(context)
  const delayedList = deferred()
  const releaseList = deferred()
  let listCalls = 0
  const chunks: {
    offset: string | null
    type: string | null
    csrf: string | null
    size: number
  }[] = []
  fixture.custom = async (route) => {
    const request = route.request()
    if (request.method() === 'PATCH') {
      chunks.push({
        offset: await request.headerValue('Upload-Offset'),
        type: await request.headerValue('Content-Type'),
        csrf: await request.headerValue('X-FSS-CSRF'),
        size: request.postDataBuffer()?.length ?? 0,
      })
      return false
    }
    if (!new URL(request.url()).pathname.endsWith('/api/files') || request.method() !== 'GET')
      return false
    if (++listCalls !== 1) return false
    delayedList.resolve()
    await releaseList.promise
    await route.fulfill({ json: { items: [file(3, 'stale.txt')] } }).catch(() => undefined)
    return true
  }
  try {
    await page.goto('/')
    await delayedList.promise
    await expect(page.getByRole('main')).toBeFocused()
    await expect(page.getByText('Антивирусная проверка отключена', { exact: true })).toBeVisible()
    await page.locator('input[type=file]').setInputFiles({
      name: 'notes.txt',
      mimeType: 'text/plain',
      buffer: Buffer.alloc(2_500_000, 1),
    })
    await uploadButton(page).click()
    const queue = page.getByRole('list', { name: 'Загрузки' })
    await expect(queue.getByText(/^Загружен/)).toBeVisible()
    expect(chunks).toEqual([
      { offset: '0', type: 'application/offset+octet-stream', csrf: '1', size: 1_048_576 },
      { offset: '1048576', type: 'application/offset+octet-stream', csrf: '1', size: 1_048_576 },
      { offset: '2097152', type: 'application/offset+octet-stream', csrf: '1', size: 402_848 },
    ])
    const created = fixture.calls.filter(
      (call) => call.method === 'POST' && call.path === '/api/uploads',
    )
    expect(created).toHaveLength(1)
    expect(created[0]).toMatchObject({ sessionId: oldId, csrf: '1' })
    await expect(page.getByText('Не проверен антивирусом')).toBeVisible()
    expect(listCalls).toBeGreaterThanOrEqual(2)
    releaseList.resolve()
    await expect(page.getByText('stale.txt')).toHaveCount(0)
    await page.setViewportSize({ width: 1280, height: 420 })
    const table = page.getByRole('table', { name: 'Ваши файлы' })
    const tableWidth = async () => (await table.boundingBox())?.width
    expect(await page.evaluate(() => document.documentElement.scrollHeight > innerHeight)).toBe(
      true,
    )
    const widthBefore = await tableWidth()
    await page.getByRole('button', { name: 'Сведения о файле notes.txt' }).click()
    const details = page.getByRole('dialog', { name: 'Сведения о файле' })
    await expect(details).toBeVisible()
    expect(await tableWidth()).toBe(widthBefore)
    await expect(details).toContainText('application/octet-stream')
    await expect(details).toContainText('2 500 000 байт')
    await expect(details).toContainText('.txt')
    await expect(details).toContainText('Не проверен антивирусом')
    await details.getByRole('button', { name: 'Закрыть' }).click()
    await expect(details).toBeHidden()
    await page.getByRole('button', { name: 'Убрать завершённые' }).click()
    await expect(queue).toHaveCount(0)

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
    await expect(page.getByText('2,4 МБ', { exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: 'Скачать notes.txt' })).toBeVisible()
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
      ),
    ).toBeLessThanOrEqual(0)
    await page.screenshot({ path: info.outputPath('workspace-mobile.png') })
  } finally {
    releaseList.resolve()
  }
})

test('a new file reported as scanned does not confirm an upload', async ({ page, context }) => {
  const fixture = await mockApi(context)
  fixture.custom = async (route) => {
    if (route.request().method() !== 'PATCH') return false
    await route.fulfill({
      json: {
        id: 100,
        fileName: 'notes.txt',
        fileSize: 7,
        receivedBytes: 7,
        fingerprint: '0'.repeat(64),
        file: file(100, 'notes.txt', 'clean'),
      },
    })
    return true
  }
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await chooseFile(page)
  await uploadButton(page).click()
  await expect(page.getByText('Получен неожиданный ответ сервера.', { exact: false })).toBeVisible()
  await expect(page.getByRole('table').getByText('notes.txt')).toHaveCount(0)
})

test('an interrupted chunk resumes from the confirmed offset without a second upload', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  let interrupted = false
  fixture.custom = async (route) => {
    const request = route.request()
    if (request.method() !== 'PATCH' || interrupted) return false
    interrupted = true
    const upload = fixture.uploads[0]
    upload.receivedBytes = 1000
    await route.abort('connectionreset')
    return true
  }
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await page.locator('input[type=file]').setInputFiles({
    name: 'video.bin',
    mimeType: 'application/octet-stream',
    buffer: Buffer.alloc(5000, 7),
  })
  await uploadButton(page).click()
  await expect(page.getByRole('list', { name: 'Загрузки' }).getByText(/^Загружен/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Скачать video.bin' })).toBeVisible()
  const offsets = fixture.calls.filter((call) => call.method === 'PATCH')
  expect(offsets).toHaveLength(2)
  expect(
    fixture.calls.filter((call) => call.method === 'POST' && call.path === '/api/uploads'),
  ).toHaveLength(1)
  expect(
    fixture.calls.some((call) => call.method === 'GET' && call.path === '/api/uploads/100'),
  ).toBe(true)
  expect(fixture.files[0].fileSize).toBe(5000)
})

test('a reselected file continues an unfinished upload and an abandoned one can be cancelled', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  const content = Buffer.alloc(3000, 5)
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  const lastModified = Date.UTC(2026, 10, 1)
  await page.evaluate(
    async ({ bytes, lastModified }) => {
      const data = new Uint8Array(bytes)
      const tail = new TextEncoder().encode(`\n${data.length}\n${lastModified}`)
      const joined = new Uint8Array(data.length + tail.length)
      joined.set(data)
      joined.set(tail, data.length)
      const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', joined))
      Reflect.set(
        window,
        'fssFingerprint',
        Array.from(digest, (b) => b.toString(16).padStart(2, '0')).join(''),
      )
    },
    { bytes: Array.from(content), lastModified },
  )
  const fingerprint = String(await page.evaluate(() => Reflect.get(window, 'fssFingerprint')))
  fixture.uploads = [
    {
      id: 7,
      fileName: 'movie.mkv',
      fileSize: 3000,
      receivedBytes: 1200,
      fingerprint,
      expiresAt: '2026-12-04T12:00:00Z',
    },
    {
      id: 8,
      fileName: 'old.iso',
      fileSize: 9000,
      receivedBytes: 10,
      fingerprint: 'a'.repeat(64),
      expiresAt: '2026-12-04T12:00:00Z',
    },
  ]
  await page.reload()
  const pending = page.getByRole('list', { name: 'Незавершённые загрузки' })
  await expect(pending.getByText('movie.mkv')).toBeVisible()
  await expect(pending.getByText('old.iso')).toBeVisible()

  await page.evaluate((lastModified) => {
    const input = document.querySelector<HTMLInputElement>('input[type=file]')!
    const transfer = new DataTransfer()
    transfer.items.add(new File([new Uint8Array(3000).fill(5)], 'movie.mkv', { lastModified }))
    input.files = transfer.files
    input.dispatchEvent(new Event('change', { bubbles: true }))
  }, lastModified)
  await uploadButton(page).click()
  const queue = page.getByRole('list', { name: 'Загрузки' })
  await expect(queue.getByText(/^Загружен/)).toBeVisible()
  expect(
    fixture.calls.filter((call) => call.method === 'POST' && call.path === '/api/uploads'),
  ).toHaveLength(0)
  const patches = fixture.calls.filter((call) => call.method === 'PATCH')
  expect(patches).toHaveLength(1)
  expect(fixture.files[0]).toMatchObject({ id: 7, fileSize: 3000 })

  await pending.getByRole('button', { name: 'Отменить загрузку old.iso' }).click()
  await page.getByRole('button', { name: 'Отменить загрузку', exact: true }).click()
  await expect(pending).toHaveCount(0)
  expect(
    fixture.calls.some((call) => call.method === 'DELETE' && call.path === '/api/uploads/8'),
  ).toBe(true)
})

test('an unknown deletion and refresh attempts never replay it; confirmed partial deletion survives a failed refresh', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  fixture.files = [file(1, 'a.txt'), file(2, 'b.txt'), file(3, 'c.txt')]
  fixture.storage.usedFiles = 3
  let failList = false
  let unknown = true
  fixture.custom = async (route) => {
    const request = route.request()
    if (!new URL(request.url()).pathname.endsWith('/api/files')) return false
    if (request.method() === 'DELETE' && unknown) {
      unknown = false
      expect(request.postDataJSON()).toEqual([3])
      failList = true
      fixture.files = fixture.files.filter(({ id }) => id !== 3)
      fixture.storage.usedFiles = fixture.files.length
      await route.abort('connectionreset')
      return true
    }
    if (request.method() === 'DELETE') {
      expect(request.postDataJSON()).toEqual([1, 2])
      failList = true
      fixture.files = []
      fixture.storage = {
        ...fixture.storage,
        releasingBytes: 204_800,
        releasingFiles: 1,
        usedFiles: 1,
      }
      setTimeout(() => {
        fixture.storage = { ...fixture.storage, releasingBytes: 0, releasingFiles: 0, usedFiles: 0 }
      }, 1500)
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
  await expect(page.getByText('3 из 1 000 файлов')).toBeVisible()
  await page.getByRole('checkbox', { name: 'Выбрать c.txt' }).check()
  await page.getByRole('button', { name: 'Удалить выбранные (1)' }).click()
  await page.getByRole('button', { name: 'Удалить', exact: true }).click()
  await expect(
    page.getByText('Неизвестно, выполнилась ли операция.', { exact: false }),
  ).toBeVisible()
  await expect(page.getByText('Не удалось обновить список.', { exact: false })).toBeVisible()
  await expect(page.getByText('2 из 1 000 файлов')).toBeVisible()
  await page.getByRole('button', { name: 'Обновить список' }).click()
  await expect(page.getByText('c.txt', { exact: true })).toHaveCount(0)
  await page.getByRole('checkbox', { name: 'Выбрать a.txt' }).check()
  await page.getByRole('checkbox', { name: 'Выбрать b.txt' }).check()
  await page.getByRole('button', { name: 'Удалить выбранные (2)' }).click()
  await page.getByRole('button', { name: 'Удалить', exact: true }).click()
  await expect(page.getByText('Удалено файлов: 1. Недоступно: 1.')).toBeVisible()
  await expect(page.getByText('Освобождаем', { exact: false })).toBeVisible()
  await expect(page.getByText('Освобождаем', { exact: false })).toHaveCount(0, { timeout: 5_000 })
  await expect(page.getByText('0 из 1 000 файлов')).toBeVisible()
  expect(fixture.calls.filter((entry) => entry.method === 'DELETE')).toHaveLength(2)
})

for (const source of ['focus', 'manual']) {
  test(`a foreground refresh waits for the post-deletion read while replacing a ${source} read`, async ({
    page,
    context,
  }) => {
    const fixture = await mockApi(context)
    fixture.files = [file(1, 'cached.txt')]
    const started = [deferred(), deferred()]
    const release = [deferred(), deferred()]
    let reads = 0
    fixture.custom = async (route) => {
      if (!new URL(route.request().url()).pathname.endsWith('/api/files')) return false
      if (route.request().method() === 'DELETE') {
        await route.abort('connectionreset')
        return true
      }
      const read = reads++
      if (read !== 1 && read !== 2) return false
      started[read - 1].resolve()
      await release[read - 1].promise
      if (read === 1)
        await route.fulfill({ json: { items: [file(2, 'stale.txt')] } }).catch(() => undefined)
      else await route.fulfill(fixtureError(503, 'service_unavailable'))
      return true
    }

    const cached = page.getByText('cached.txt', { exact: true })
    const deleteButton = page.getByRole('button', { name: /^Удалить выбранные/ })
    try {
      await page.goto('/')
      await expect(cached).toBeVisible()
      await page.getByRole('checkbox', { name: 'Выбрать cached.txt' }).check()
      if (source === 'focus') await page.evaluate(() => window.dispatchEvent(new Event('focus')))
      else await page.getByRole('button', { name: 'Обновить список' }).click()
      await started[0].promise
      await deleteButton.click()
      await page.getByRole('button', { name: 'Удалить', exact: true }).click()
      await started[1].promise
      const foreground = page.waitForResponse('**/api/session')
      await page.evaluate(() => window.dispatchEvent(new Event('focus')))
      await foreground
      await expect(cached).toBeVisible()
      await expect(deleteButton).toBeDisabled()
      release[0].resolve()
      release[1].resolve()
      await expect(page.getByText('Не удалось обновить список.', { exact: false })).toBeVisible()
      await expect(deleteButton).toBeDisabled()
      await expect(page.getByText('stale.txt')).toHaveCount(0)
      expect(reads).toBe(3)
      await page.getByRole('button', { name: 'Обновить список' }).click()
      await expect(deleteButton).toBeEnabled()
    } finally {
      release.forEach((entry) => entry.resolve())
    }
  })
}

test('browser filenames reach the server unchanged', async ({ page, context }) => {
  const fixture = await mockApi(context)
  const names = ['a"b', 'a%22b', `${'я'.repeat(127)}x`]
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await page
    .locator('input[type=file]')
    .setInputFiles(
      names.map((name) => ({ name, mimeType: 'text/plain', buffer: Buffer.from('example') })),
    )
  await uploadButton(page).click()
  for (const name of names) {
    await expect(page.getByRole('button', { name: `Скачать ${name}` })).toBeVisible()
  }
  expect(fixture.files.map((entry) => entry.fileName).sort()).toEqual([...names].sort())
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
    if (request.method() === 'PATCH') {
      delayed.resolve()
      await release.promise
      await route.fulfill(fixtureError(503, 'service_unavailable')).catch(() => undefined)
      return true
    }
    if (request.url().endsWith('/api/session') && request.method() === 'POST') {
      expect(request.postDataJSON().login).toBe('boris')
      fixture.current = user(newId, 'boris')
      fixture.files = [file(2, 'new-account-only.txt')]
      fixture.uploads = []
      fixture.storage.usedBytes = 13 * 1024 ** 2
      await route.fulfill({ json: fixture.current })
      return true
    }
    return false
  }
  try {
    await page.goto('/')
    await expect(page.getByText('old-account-only.txt')).toBeVisible()
    await expect(page.getByText('7 МБ из 2 ГБ')).toBeVisible()
    await chooseFile(page, 'old-upload.txt')
    const aborted = page.waitForEvent('requestfailed', {
      predicate: (request) =>
        request.url().includes('/api/uploads/') && request.method() === 'PATCH',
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
    await expect(page.getByText('13 МБ из 2 ГБ')).toBeVisible()
    release.resolve()
    await expect(page.getByText('old-account-only.txt')).toHaveCount(0)
    await expect(page.getByText('7 МБ из 2 ГБ')).toHaveCount(0)
    await expect(page.getByText('old-upload.txt')).toHaveCount(0)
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
      .filter(({ path }) => path !== '/api/storage' && path !== '/api/uploads')
      .map(({ path, sessionId }) => [path, sessionId]),
  ).toEqual([
    ['/api/files', oldId],
    ['/api/session', null],
    ['/api/files', newId],
  ])
})

test('Retry-After delays an upload step and then continues automatically', async ({
  page,
  context,
}) => {
  const fixture = await mockApi(context)
  let limited = false
  fixture.custom = async (route) => {
    if (route.request().method() !== 'POST' || limited) return false
    limited = true
    await route.fulfill({ ...fixtureError(429, 'rate_limited'), headers: { 'Retry-After': '2' } })
    return true
  }
  await page.goto('/')
  await expect(page.getByText('Пока нет файлов')).toBeVisible()
  await chooseFile(page)
  await uploadButton(page).click()
  await expect(page.getByText('Повторим автоматически', { exact: false })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Скачать notes.txt' })).toBeVisible()
  expect(
    fixture.calls.filter((call) => call.method === 'POST' && call.path === '/api/uploads'),
  ).toHaveLength(2)
})

test('a long file list renders only visible rows and keeps the last file reachable', async ({
  page,
  context,
}) => {
  const browserErrors = await watchBrowser(page)
  const fixture = await mockApi(context)
  fixture.files = Array.from({ length: 500 }, (_, index) =>
    file(index + 1, `file-${index + 1}.txt`),
  )
  fixture.storage.usedFiles = 500
  await page.goto('/')
  await expect(page.getByRole('button', { name: 'Сведения о файле file-1.txt' })).toBeVisible()
  expect(await page.locator('.ant-table-row').count()).toBeLessThan(50)
  await expect(page.getByRole('button', { name: 'Сведения о файле file-500.txt' })).toHaveCount(0)
  await page.locator('.ant-table-tbody-virtual-holder').hover()
  const last = page.getByRole('button', { name: 'Сведения о файле file-500.txt' })
  await expect(async () => {
    await page.mouse.wheel(0, 10_000)
    await expect(last).toBeVisible({ timeout: 500 })
  }).toPass()
  expect(await page.locator('.ant-table-row').count()).toBeLessThan(50)
  expect(browserErrors).toEqual([])
})

test('scrolling to the end of the file list loads the remaining pages', async ({
  page,
  context,
}) => {
  const browserErrors = await watchBrowser(page)
  const fixture = await mockApi(context)
  const total = 130
  fixture.files = Array.from({ length: total }, (_, index) =>
    file(index + 1, `paged-${index + 1}.txt`),
  )
  fixture.storage.usedFiles = total
  const listReads = () =>
    fixture.calls.filter((call) => call.method === 'GET' && call.path === '/api/files').length
  await page.goto('/')
  await expect(page.getByRole('button', { name: 'Сведения о файле paged-1.txt' })).toBeVisible()
  expect(listReads()).toBe(1)
  await page.locator('.ant-table-tbody-virtual-holder').hover()
  const last = page.getByRole('button', { name: `Сведения о файле paged-${total}.txt` })
  await expect(async () => {
    await page.mouse.wheel(0, 10_000)
    await expect(last).toBeVisible({ timeout: 500 })
  }).toPass()
  expect(listReads()).toBe(3)
  expect(browserErrors).toEqual([])
})
