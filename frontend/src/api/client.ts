import type { components, operations } from './openapi'

export type FileMeta = components['schemas']['FileMeta']
export type FilePolicy = components['schemas']['FilePolicy']
export type StorageUsage = components['schemas']['StorageUsage']
export type Session = components['schemas']['Session']
export type SessionSummary = components['schemas']['SessionSummary']
export type Revocation = operations['revokeSessions']['requestBody']['content']['application/json']
export type DeleteResult = components['schemas']['DeleteResult']
export type RevocationResult = components['schemas']['SessionRevocationResult']

const sessionPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/
const maxOperationSeconds = 86_400
const policyLimits = [
  'maxFileBytes',
  'maxBatchBytes',
  'maxUploadFiles',
  'maxDeleteIds',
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

function isFileList(value: unknown): value is FileMeta[] {
  return (
    Array.isArray(value) &&
    value.every(
      (file: unknown) =>
        record(file) &&
        safeInteger(file.id) &&
        safeInteger(file.fileSize, 0) &&
        typeof file.fileName === 'string' &&
        typeof file.mimeType === 'string' &&
        isDate(file.uploadDate) &&
        (file.antivirusStatus === 'clean' || file.antivirusStatus === 'not_scanned'),
    )
  )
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
  limit_exceeded: 'Превышен допустимый размер или количество элементов.',
  unsupported_media_type: 'Сервер отклонил формат запроса.',
  quota_exceeded: 'Достигнут лимит личного хранилища.',
  invalid_filename: 'В партии есть файл с недопустимым именем.',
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
  expected: number,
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
  if (response.status !== expected) {
    throw apiError(response.status, data, (name) => response.headers.get(name))
  }
  if (!validate(data))
    throw invalidResponse(response.status, response.headers.get('X-Request-ID') ?? undefined)
  return data
}

export const api = {
  session: (signal?: AbortSignal) =>
    request('/session', 'GET', 200, undefined, undefined, isSession, signal),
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
  files: (id: string, signal: AbortSignal, timeoutSeconds: number) =>
    request('/files', 'GET', 200, id, undefined, isFileList, signal, timeoutSeconds),
  storage: (id: string, signal: AbortSignal, timeoutSeconds: number) =>
    request('/storage', 'GET', 200, id, undefined, isStorageUsage, signal, timeoutSeconds),
  deleteFiles: (id: string, ids: number[], signal: AbortSignal, timeoutSeconds: number) =>
    request('/files', 'DELETE', 200, id, ids, isDeleteResult, signal, timeoutSeconds),
}

export type UploadProgress = { kind: 'sending'; percent?: number } | { kind: 'waiting' }

export function uploadFiles(
  id: string,
  files: File[],
  signal: AbortSignal,
  timeoutSeconds: number,
  onProgress: (progress: UploadProgress) => void,
): Promise<FileMeta[]> {
  return new Promise((resolve, reject) => {
    signal.throwIfAborted()
    const body = new FormData()
    for (const file of files) body.append('files', file, encodeURIComponent(file.name))
    const xhr = new XMLHttpRequest()
    const abort = () => xhr.abort()
    const failure = () => reject(networkError())
    xhr.open('POST', '/api/files')
    xhr.timeout = clientTimeout(timeoutSeconds)
    xhr.setRequestHeader('Accept', 'application/json')
    xhr.setRequestHeader('X-FSS-CSRF', '1')
    xhr.setRequestHeader('X-FSS-Session', id)
    xhr.setRequestHeader('X-FSS-Filename-Encoding', 'percent-utf8')
    xhr.upload.onprogress = ({ loaded, total, lengthComputable }) => {
      if (!signal.aborted && loaded < total) {
        onProgress({
          kind: 'sending',
          percent: lengthComputable ? Math.floor((100 * loaded) / total) : undefined,
        })
      }
    }
    xhr.upload.onload = () => {
      if (!signal.aborted) onProgress({ kind: 'waiting' })
    }
    xhr.onerror = failure
    xhr.ontimeout = failure
    xhr.onabort = () => reject(signal.reason ?? networkError())
    xhr.onloadend = () => signal.removeEventListener('abort', abort)
    xhr.onload = () => {
      const data = parse(xhr.responseText)
      if (xhr.status !== 201) {
        reject(apiError(xhr.status, data, (name) => xhr.getResponseHeader(name)))
      } else if (
        !isFileList(data) ||
        data.length !== files.length ||
        data.some((file) => file.antivirusStatus !== 'not_scanned')
      ) {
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
