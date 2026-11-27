import { readFile } from 'node:fs/promises'
import type { BrowserContext, Page, Route } from '@playwright/test'
import type { FileMeta, FilePolicy, Session, StorageUsage } from '../src/api/client'

export const oldId = 'f5fbabda-d7c7-45ed-a549-d12eb48277db'
export const newId = 'c6f67106-7337-4dba-87a4-9221ee4af591'
export const nonce = 'BbbZ3QuLQ0N8o8Y7hLA4KA'
const policy: FilePolicy = {
  antivirusMode: 'disabled',
  maxFileBytes: 26_214_400,
  maxBatchBytes: 104_857_600,
  maxUploadFiles: 10,
  maxDeleteIds: 100,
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
    storage: {
      usedBytes: 0,
      usedFiles: 0,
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
      await route.fulfill(
        fixture.current ? { json: fixture.current } : fixtureError(401, 'authentication_required'),
      )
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
      await route.fulfill({ json: fixture.files })
      return
    }
    if (path === '/api/storage' && method === 'GET') {
      await route.fulfill({ json: fixture.storage })
      return
    }
    await route.fulfill(fixtureError(404, 'not_found'))
  })
  return fixture
}
