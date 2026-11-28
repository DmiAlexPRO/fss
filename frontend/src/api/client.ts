import type { components, operations } from './openapi'

export type FileMeta = components['schemas']['FileMeta']
export type FilePage = components['schemas']['FilePage']
export type FilePolicy = components['schemas']['FilePolicy']
export type StorageUsage = components['schemas']['StorageUsage']
export type Session = components['schemas']['Session']
export type SessionSummary = components['schemas']['SessionSummary']
export type Revocation = operations['revokeSessions']['requestBody']['content']['application/json']
export type DeleteResult = components['schemas']['DeleteResult']
export type Upload = components['schemas']['Upload']
export type NewUpload = operations['createUpload']['requestBody']['content']['application/json']
export type RevocationResult = components['schemas']['SessionRevocationResult']

const sessionPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/
const maxOperationSeconds = 86_400
const cursorPattern = /^[A-Za-z0-9_-]{1,64}$/
const policyLimits = [
  'maxFileBytes',
  'uploadChunkBytes',
  'uploadExpirySeconds',
  'maxDeleteIds',
  'filePageSize',
  'quotaBytes',
  'quotaFiles',
  'maxFilenameBytes',
] as const

function clientTimeout(seconds: number) {
  return (seconds + 5) * 1000
}

function bootstrapTimeout() {
  const seconds = Number(
    document.querySelector<HTMLMetaElement>('meta[name="fss-request-timeout"]')?.content,
  )
  return isOperationSeconds(seconds) ? clientTimeout(seconds) : 30_000
}

function record(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null
}

function safeInteger(value: unknown, min = 1): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= min
}

function isOperationSeconds(value: unknown): value is number {
  return safeInteger(value) && value <= maxOperationSeconds
}

function isSessionId(value: unknown): value is string {
  return typeof value === 'string' && sessionPattern.test(value)
}

function isDate(value: unknown): value is string {
  return typeof value === 'string' && Number.isFinite(Date.parse(value))
}

function isSession(value: unknown): value is Session {
  if (
    !record(value) ||
    !isSessionId(value.sessionId) ||
    typeof value.login !== 'string' ||
    !record(value.filePolicy)
  )
    return false
  const policy = value.filePolicy
  return (
    policy.antivirusMode === 'disabled' &&
    policyLimits.every((key) => safeInteger(policy[key])) &&
    isOperationSeconds(policy.uploadTimeoutSeconds) &&
    isOperationSeconds(policy.requestTimeoutSeconds)
  )
}

function isFile(file: unknown): file is FileMeta {
  return (
    record(file) &&
    safeInteger(file.id) &&
    safeInteger(file.fileSize, 0) &&
    typeof file.fileName === 'string' &&
    typeof file.mimeType === 'string' &&
    isDate(file.uploadDate) &&
    (file.antivirusStatus === 'clean' || file.antivirusStatus === 'not_scanned')
  )
}

function isFilePage(value: unknown): value is FilePage {
  return (
    record(value) &&
    Object.keys(value).every((key) => key === 'items' || key === 'nextCursor') &&
    Array.isArray(value.items) &&
    value.items.every(isFile) &&
    (value.nextCursor === undefined ||
      (typeof value.nextCursor === 'string' && cursorPattern.test(value.nextCursor)))
  )
}

function isUpload(value: unknown): value is Upload {
  return (
    record(value) &&
    safeInteger(value.id) &&
    typeof value.fileName === 'string' &&
    safeInteger(value.fileSize, 0) &&
    safeInteger(value.receivedBytes, 0) &&
    value.receivedBytes <= value.fileSize &&
    typeof value.fingerprint === 'string' &&
    (value.expiresAt === undefined || isDate(value.expiresAt)) &&
    (value.file === undefined ||
      (isFile(value.file) &&
        value.file.id === value.id &&
        value.file.antivirusStatus === 'not_scanned' &&
        value.receivedBytes === value.fileSize))
  )
}

function isUploadList(value: unknown): value is Upload[] {
  return Array.isArray(value) && value.every(isUpload)
}

function isSessionList(value: unknown): value is SessionSummary[] {
  return (
    Array.isArray(value) &&
    value.every(
      (item: unknown) =>
        record(item) &&
        isSessionId(item.id) &&
        typeof item.current === 'boolean' &&
        isDate(item.createdAt) &&
        isDate(item.lastSeenAt) &&
        isDate(item.expiresAt),
    )
  )
}

function isStorageUsage(value: unknown): value is StorageUsage {
  return (
    record(value) &&
    safeInteger(value.usedBytes, 0) &&
    safeInteger(value.usedFiles, 0) &&
    safeInteger(value.releasingBytes, 0) &&
    safeInteger(value.releasingFiles, 0) &&
    safeInteger(value.quotaBytes) &&
    safeInteger(value.quotaFiles)
  )
}

function isDeleteResult(value: unknown): value is DeleteResult {
  return (
    record(value) &&
    Array.isArray(value.deletedIds) &&
    value.deletedIds.every((id: unknown) => safeInteger(id)) &&
    Array.isArray(value.errors) &&
    value.errors.every(
      (item: unknown) => record(item) && safeInteger(item.id) && item.code === 'not_found',
    )
  )
}

function isRevocationResult(value: unknown): value is RevocationResult {
  return (
    record(value) &&
    typeof value.currentSessionRevoked === 'boolean' &&
    Array.isArray(value.revokedIds) &&
    value.revokedIds.every(isSessionId) &&
    Array.isArray(value.errors) &&
    value.errors.every(
      (item: unknown) => record(item) && isSessionId(item.id) && item.code === 'not_found',
    )
  )
}

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    readonly requestId?: string,
    readonly retryAt = 0,
  ) {
    super(message)
    this.name = 'ApiError'
  }
}

const messages: Record<string, string> = {
  authentication_required: 'Сессия завершилась. Войдите снова.',
  invalid_credentials: 'Неверный логин или пароль.',
  reauthentication_failed: 'Неверный текущий пароль.',
  session_changed: 'Сессия изменилась. Проверьте текущий аккаунт.',
  invalid_request: 'Проверьте введённые данные.',
  csrf_rejected: 'Сервер отклонил проверку источника запроса.',
  limit_exceeded: 'Загрузка невозможна: превышен допустимый размер файла.',
  unsupported_media_type: 'Сервер отклонил формат запроса.',
  quota_exceeded: 'Загрузка невозможна: для файлов не хватит места в хранилище.',
  invalid_filename: 'Недопустимое имя файла.',
  offset_mismatch: 'Сервер принял другой объём файла.',
  upload_busy: 'Эта загрузка уже выполняется в другой вкладке.',
  not_found: 'Файл недоступен.',
  storage_unavailable: 'Хранилище временно недоступно.',
  service_unavailable: 'Сервис временно недоступен.',
  rate_limited: 'Слишком много запросов. Дождитесь окончания ограничения.',
}

function apiError(status: number, body: unknown, headers: (name: string) => string | null) {
  const code = record(body) && typeof body.code === 'string' ? body.code : 'unexpected_response'
  const id =
    headers('X-Request-ID') ??
    (record(body) && typeof body.requestId === 'string' ? body.requestId : undefined)
  const bodyRetry = record(body) && safeInteger(body.retryAfterSeconds) ? body.retryAfterSeconds : 1
  const seconds = Number(headers('Retry-After') ?? bodyRetry)
  const delay = Number.isFinite(seconds) ? Math.max(1, seconds) : 1
  const retryAt = status === 429 ? Date.now() + delay * 1000 : 0
  const message = Object.hasOwn(messages, code) ? messages[code] : 'Не удалось выполнить запрос.'
  return new ApiError(status, code, message, id, retryAt)
}

export function describe(error: unknown): string {
  const message = error instanceof ApiError ? error.message : 'Не удалось завершить запрос.'
  return error instanceof ApiError && error.requestId
    ? `${message} ID запроса ${error.requestId}.`
    : message
}

export function outcomeUnknown(error: unknown): boolean {
  return (
    error instanceof ApiError &&
    (error.status === 0 ||
      error.status === 502 ||
      error.status === 504 ||
      error.code === 'operation_outcome_unknown' ||
      error.code === 'invalid_response' ||
      (error.status >= 200 && error.status < 300))
  )
}

export function sessionInvalid(error: unknown): boolean {
  return (
    error instanceof ApiError &&
    ((error.status === 401 && error.code === 'authentication_required') ||
      (error.status === 409 && error.code === 'session_changed'))
  )
}

function networkError() {
  return new ApiError(0, 'connection_failed', 'Не удалось связаться с сервером.')
}

function invalidResponse(status: number, requestId?: string) {
  return new ApiError(status, 'invalid_response', 'Получен неожиданный ответ сервера.', requestId)
}

function parse(text: string): unknown {
  try {
    return JSON.parse(text)
  } catch {
    return undefined
  }
}

export function downloadFailure(text: string) {
  const body = parse(text)
  const code = record(body) ? body.code : undefined
  const status = code === 'authentication_required' ? 401 : code === 'rate_limited' ? 429 : 0
  const error = apiError(status, body, () => null)
  return error.code === 'unexpected_response'
    ? new ApiError(0, error.code, 'Не удалось скачать файл.')
    : error
}

async function request<T>(
  path: string,
  method: 'GET' | 'POST' | 'DELETE',
  expected: number | readonly number[],
  sessionId: string | undefined,
  body: unknown,
  validate: (value: unknown) => value is T,
  signal?: AbortSignal,
  timeoutSeconds?: number,
): Promise<T> {
  const headers = new Headers({ Accept: 'application/json' })
  if (method !== 'GET') headers.set('X-FSS-CSRF', '1')
  if (sessionId) headers.set('X-FSS-Session', sessionId)
  if (body !== undefined) headers.set('Content-Type', 'application/json')
  const deadline = AbortSignal.timeout(
    timeoutSeconds === undefined ? bootstrapTimeout() : clientTimeout(timeoutSeconds),
  )
  let response: Response
  let data: unknown
  try {
    response = await fetch(`/api${path}`, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: 'same-origin',
      cache: 'no-store',
      redirect: 'error',
      signal: signal ? AbortSignal.any([signal, deadline]) : deadline,
    })
    data = parse(await response.text())
  } catch {
    signal?.throwIfAborted()
    throw networkError()
  }
  if (
    typeof expected === 'number'
      ? response.status !== expected
      : !expected.includes(response.status)
  ) {
    throw apiError(response.status, data, (name) => response.headers.get(name))
  }
  if (!validate(data))
    throw invalidResponse(response.status, response.headers.get('X-Request-ID') ?? undefined)
  return data
}

export const api = {
  session: (signal?: AbortSignal) =>
    request(
      '/session',
      'GET',
      [200, 204],
      undefined,
      undefined,
      (value): value is Session | undefined => value === undefined || isSession(value),
      signal,
    ),
  signIn: (login: string, password: string) =>
    request('/session', 'POST', 200, undefined, { login, password }, isSession),
  signOut: (id: string, timeoutSeconds: number) =>
    request(
      '/session',
      'DELETE',
      204,
      id,
      undefined,
      (value): value is undefined => value === undefined,
      undefined,
      timeoutSeconds,
    ),
  sessions: (id: string, password: string, signal: AbortSignal, timeoutSeconds: number) =>
    request(
      '/sessions/query',
      'POST',
      200,
      id,
      { password },
      isSessionList,
      signal,
      timeoutSeconds,
    ),
  revoke: (id: string, body: Revocation, timeoutSeconds: number) =>
    request('/sessions', 'DELETE', 200, id, body, isRevocationResult, undefined, timeoutSeconds),
  files: (
    id: string,
    page: { limit: number; cursor?: string },
    signal: AbortSignal,
    timeoutSeconds: number,
  ) => {
    const query = new URLSearchParams({ limit: String(page.limit) })
    if (page.cursor !== undefined) query.set('cursor', page.cursor)
    return request(`/files?${query}`, 'GET', 200, id, undefined, isFilePage, signal, timeoutSeconds)
  },
  storage: (id: string, signal: AbortSignal, timeoutSeconds: number) =>
    request('/storage', 'GET', 200, id, undefined, isStorageUsage, signal, timeoutSeconds),
  deleteFiles: (id: string, ids: number[], signal: AbortSignal, timeoutSeconds: number) =>
    request('/files', 'DELETE', 200, id, ids, isDeleteResult, signal, timeoutSeconds),
  uploads: (id: string, signal: AbortSignal, timeoutSeconds: number) =>
    request('/uploads', 'GET', 200, id, undefined, isUploadList, signal, timeoutSeconds),
  createUpload: (id: string, body: NewUpload, signal: AbortSignal, timeoutSeconds: number) =>
    request('/uploads', 'POST', 201, id, body, isUpload, signal, timeoutSeconds),
  upload: (id: string, uploadId: number, signal: AbortSignal, timeoutSeconds: number) =>
    request(`/uploads/${uploadId}`, 'GET', 200, id, undefined, isUpload, signal, timeoutSeconds),
  cancelUpload: (id: string, uploadId: number, timeoutSeconds: number) =>
    request(
      `/uploads/${uploadId}`,
      'DELETE',
      204,
      id,
      undefined,
      (value): value is undefined => value === undefined,
      undefined,
      timeoutSeconds,
    ),
}

export function sendChunk(
  id: string,
  uploadId: number,
  offset: number,
  body: Blob,
  signal: AbortSignal,
  timeoutSeconds: number,
  onProgress: (loaded: number) => void,
): Promise<Upload> {
  return new Promise((resolve, reject) => {
    signal.throwIfAborted()
    const xhr = new XMLHttpRequest()
    const abort = () => xhr.abort()
    const failure = () => reject(networkError())
    xhr.open('PATCH', `/api/uploads/${uploadId}`)
    xhr.timeout = clientTimeout(timeoutSeconds)
    xhr.setRequestHeader('Accept', 'application/json')
    xhr.setRequestHeader('Content-Type', 'application/offset+octet-stream')
    xhr.setRequestHeader('Upload-Offset', String(offset))
    xhr.setRequestHeader('X-FSS-CSRF', '1')
    xhr.setRequestHeader('X-FSS-Session', id)
    xhr.upload.onprogress = ({ loaded }) => {
      if (!signal.aborted) onProgress(Math.min(loaded, body.size))
    }
    xhr.onerror = failure
    xhr.ontimeout = failure
    xhr.onabort = () => reject(signal.reason ?? networkError())
    xhr.onloadend = () => signal.removeEventListener('abort', abort)
    xhr.onload = () => {
      const data = parse(xhr.responseText)
      if (xhr.status !== 200) {
        reject(apiError(xhr.status, data, (name) => xhr.getResponseHeader(name)))
      } else if (!isUpload(data) || data.id !== uploadId || data.receivedBytes < offset) {
        reject(invalidResponse(xhr.status, xhr.getResponseHeader('X-Request-ID') ?? undefined))
      } else {
        resolve(data)
      }
    }
    signal.addEventListener('abort', abort, { once: true })
    try {
      xhr.send(body)
    } catch {
      signal.removeEventListener('abort', abort)
      failure()
    }
  })
}
