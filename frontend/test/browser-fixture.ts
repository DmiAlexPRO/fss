import { readFile } from 'node:fs/promises'
import type { BrowserContext, Page, Route } from '@playwright/test'
import type { FileMeta, FilePolicy, Session, StorageUsage, Upload } from '../src/api/client'

export const oldId = 'f5fbabda-d7c7-45ed-a549-d12eb48277db'
export const newId = 'c6f67106-7337-4dba-87a4-9221ee4af591'
export const nonce = 'BbbZ3QuLQ0N8o8Y7hLA4KA'
const policy: FilePolicy = {
  antivirusMode: 'disabled',
  maxFileBytes: 26_214_400,
  uploadChunkBytes: 1_048_576,
  uploadExpirySeconds: 604_800,
  maxDeleteIds: 100,
  filePageSize: 50,
  quotaBytes: 2_147_483_648,
  quotaFiles: 1000,
  maxFilenameBytes: 255,
  uploadTimeoutSeconds: 300,
  requestTimeoutSeconds: 15,
}
const csp = [
  "default-src 'none'",
  "base-uri 'none'",
  "frame-ancestors 'none'",
  "frame-src 'self'",
  "form-action 'self'",
  "script-src 'self'",
  `style-src 'self' 'nonce-${nonce}'`,
  "style-src-attr 'none'",
  "connect-src 'self'",
  "img-src 'self' data:",
  "font-src 'self'",
].join('; ')

export function user(sessionId = oldId, login = 'anna'): Session {
  return { sessionId, login, filePolicy: { ...policy } }
}

export function file(
  id: number,
  fileName: string,
  antivirusStatus: FileMeta['antivirusStatus'] = 'not_scanned',
): FileMeta {
  return {
    id,
    fileName,
    antivirusStatus,
    fileSize: 204_800,
    mimeType: 'text/plain',
    uploadDate: '2026-11-27T11:30:00Z',
  }
}

type UploadRecord = Upload

function publicUpload(upload: UploadRecord): Upload {
  return { ...upload }
}

function publishIfComplete(
  fixture: { files: FileMeta[]; uploads: UploadRecord[] },
  upload: UploadRecord,
) {
  if (upload.receivedBytes !== upload.fileSize || upload.file) return
  upload.file = {
    id: upload.id,
    fileName: upload.fileName,
    fileSize: upload.fileSize,
    mimeType: 'application/octet-stream',
    uploadDate: '2026-11-27T12:00:00Z',
    antivirusStatus: 'not_scanned',
  }
  fixture.files.unshift(upload.file)
  fixture.uploads = fixture.uploads.filter((entry) => entry !== upload)
}

function filePage(files: FileMeta[], query: URLSearchParams) {
  const limit = Number(query.get('limit') ?? policy.filePageSize)
  const cursor = query.get('cursor')
  const start = cursor === null ? 0 : Number(cursor.replace(/^after-/, ''))
  if (!Number.isSafeInteger(limit) || limit < 1 || limit > policy.filePageSize || !(start >= 0)) {
    return fixtureError(400, 'invalid_request')
  }
  const end = start + limit
  const items = files.slice(start, end)
  return { json: end < files.length ? { items, nextCursor: `after-${end}` } : { items } }
}

export function fixtureError(status: number, code: string, retryAfterSeconds?: number) {
  return { status, json: { code, message: code, requestId: 'fixture-request', retryAfterSeconds } }
}

export function deferred() {
  let resolve!: () => void
  const promise = new Promise<void>((done) => {
    resolve = done
  })
  return { promise, resolve }
}

export async function watchBrowser(page: Page) {
  const errors: string[] = []
  page.on('pageerror', (error) => errors.push(error.message))
  page.on('console', (message) => {
    if (message.text().startsWith('CSP violation:')) errors.push(message.text())
  })
  await page.addInitScript(() => {
    document.addEventListener('securitypolicyviolation', (event) => {
      console.error('CSP violation:', event.violatedDirective, event.blockedURI)
    })
  })
  return errors
}

export async function mockApi(
  context: BrowserContext,
  initial: Session | null = user(),
  bootstrapTimeoutSeconds = 15,
) {
  const fixture = {
    current: initial,
    files: [] as FileMeta[],
    uploads: [] as UploadRecord[],
    nextId: 100,
    storage: {
      usedBytes: 0,
      usedFiles: 0,
      releasingBytes: 0,
      releasingFiles: 0,
      quotaBytes: policy.quotaBytes,
      quotaFiles: policy.quotaFiles,
    } satisfies StorageUsage,
    calls: [] as { path: string; method: string; sessionId: string | null; csrf: string | null }[],
    custom: undefined as ((route: Route) => boolean | Promise<boolean>) | undefined,
  }
  await context.route('https://fss.test/**', async (route) => {
    const request = route.request()
    const method = request.method()
    const path = new URL(request.url()).pathname
    if (path === '/') {
      const html = await readFile(new URL('../dist/index.html', import.meta.url), 'utf8')
      await route.fulfill({
        contentType: 'text/html',
        headers: { 'Content-Security-Policy': csp },
        body: html
          .replaceAll('__CSP_NONCE__', nonce)
          .replaceAll('__FSS_REQUEST_TIMEOUT_SECONDS__', String(bootstrapTimeoutSeconds)),
      })
      return
    }
    if (/^\/assets\/[\w-]+\.(js|css)$/.test(path)) {
      const contentType = path.endsWith('.css') ? 'text/css' : 'text/javascript'
      const body = await readFile(new URL(`../dist${path}`, import.meta.url))
      await route.fulfill({ contentType, body })
      return
    }
    if (!path.startsWith('/api/')) {
      await route.fulfill({ status: 404 })
      return
    }
    const sessionId = await request.headerValue('X-FSS-Session')
    const csrf = await request.headerValue('X-FSS-CSRF')
    fixture.calls.push({ path, method, sessionId, csrf })
    if (await fixture.custom?.(route)) return
    if (path === '/api/session' && method === 'GET') {
      await route.fulfill(fixture.current ? { json: fixture.current } : { status: 204 })
      return
    }
    if (path === '/api/session' && method === 'POST') {
      fixture.current = user()
      await route.fulfill({ json: fixture.current })
      return
    }
    if (path === '/api/session' && method === 'DELETE') {
      fixture.current = null
      await route.fulfill({ status: 204 })
      return
    }
    if (!fixture.current) {
      await route.fulfill(fixtureError(401, 'authentication_required'))
      return
    }
    if (sessionId !== fixture.current.sessionId) {
      await route.fulfill(fixtureError(409, 'session_changed'))
      return
    }
    if (path === '/api/files' && method === 'GET') {
      await route.fulfill(filePage(fixture.files, new URL(request.url()).searchParams))
      return
    }
    if (path === '/api/storage' && method === 'GET') {
      await route.fulfill({ json: fixture.storage })
      return
    }
    if (path === '/api/uploads' && method === 'GET') {
      await route.fulfill({ json: fixture.uploads.map(publicUpload) })
      return
    }
    if (path === '/api/uploads' && method === 'POST') {
      const body = request.postDataJSON() as {
        fileName: string
        fileSize: number
        fingerprint: string
      }
      const upload = { id: fixture.nextId++, ...body, receivedBytes: 0 }
      fixture.uploads.push(upload)
      publishIfComplete(fixture, upload)
      await route.fulfill({ status: 201, json: publicUpload(upload) })
      return
    }
    const match = /^\/api\/uploads\/(\d+)$/.exec(path)
    const upload = match && fixture.uploads.find((entry) => entry.id === Number(match[1]))
    if (upload && method === 'GET') {
      await route.fulfill({ json: publicUpload(upload) })
      return
    }
    if (upload && method === 'DELETE') {
      fixture.uploads = fixture.uploads.filter((entry) => entry !== upload)
      await route.fulfill({ status: 204 })
      return
    }
    if (upload && method === 'PATCH') {
      if (Number(await request.headerValue('Upload-Offset')) !== upload.receivedBytes) {
        await route.fulfill(fixtureError(409, 'offset_mismatch'))
        return
      }
      const bytes = request.postDataBuffer() ?? Buffer.alloc(0)
      upload.receivedBytes += bytes.length
      publishIfComplete(fixture, upload)
      await route.fulfill({ json: publicUpload(upload) })
      return
    }
    await route.fulfill(fixtureError(404, 'not_found'))
  })
  return fixture
}
