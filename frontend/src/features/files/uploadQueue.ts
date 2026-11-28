import {
  ApiError,
  describe,
  sessionInvalid,
  type FileMeta,
  type NewUpload,
  type Upload,
} from '../../api/client.ts'

export type ItemState = 'selected' | 'waiting' | 'active' | 'paused' | 'done' | 'failed'
export type Phase = 'preparing' | 'sending' | 'retrying'

export type QueueItem = {
  readonly key: number
  readonly file: File
  readonly state: ItemState
  readonly phase?: Phase
  readonly uploadId?: number
  readonly confirmed: number
  readonly inFlight: number
  readonly rate: number
  readonly resumed: boolean
  readonly error?: string
  readonly retryAt?: number
}

type MutableItem = { -readonly [K in keyof QueueItem]: QueueItem[K] } & { fingerprint?: string }

export type UploadTransport = {
  list(signal: AbortSignal): Promise<Upload[]>
  create(body: NewUpload, signal: AbortSignal): Promise<Upload>
  status(uploadId: number, signal: AbortSignal): Promise<Upload>
  send(
    uploadId: number,
    offset: number,
    body: Blob,
    signal: AbortSignal,
    onProgress: (loaded: number) => void,
  ): Promise<Upload>
  cancel(uploadId: number): Promise<void>
}

export type QueueOptions = {
  chunkBytes: number
  validate: (file: File) => string | undefined
  fingerprint: (file: File) => Promise<string>
  onPublished: (file: FileMeta) => void
  onChanged: () => void
  onSessionLost: (error: unknown) => void
  wait?: (ms: number, signal: AbortSignal) => Promise<void>
  now?: () => number
}

const maxFailures = 8
const maxDelay = 30_000
const fingerprintBytes = 1 << 20

export async function fileFingerprint(file: File): Promise<string> {
  const head = new Uint8Array(await file.slice(0, fingerprintBytes).arrayBuffer())
  const tail = new TextEncoder().encode(`\n${file.size}\n${file.lastModified}`)
  const data = new Uint8Array(head.length + tail.length)
  data.set(head)
  data.set(tail, head.length)
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', data))
  return Array.from(digest, (byte) => byte.toString(16).padStart(2, '0')).join('')
}

function sleep(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve) => {
    const timer = setTimeout(done, ms)
    function done() {
      clearTimeout(timer)
      signal.removeEventListener('abort', done)
      resolve()
    }
    signal.addEventListener('abort', done, { once: true })
  })
}

function retryable(error: unknown) {
  return (
    error instanceof ApiError &&
    (error.status === 0 ||
      error.status === 429 ||
      error.status >= 500 ||
      ['offset_mismatch', 'upload_busy', 'not_found'].includes(error.code))
  )
}

export class UploadQueue {
  private items: MutableItem[] = []
  private view: readonly QueueItem[] = []
  private readonly listeners = new Set<() => void>()
  private readonly samples = new Map<number, { at: number; bytes: number }>()
  private nextKey = 0
  private running?: { key: number; abort: AbortController }
  private disposed = false
  private readonly wait: (ms: number, signal: AbortSignal) => Promise<void>
  private readonly now: () => number

  constructor(
    private readonly transport: UploadTransport,
    private readonly options: QueueOptions,
  ) {
    this.wait = options.wait ?? sleep
    this.now = options.now ?? Date.now
  }

  readonly subscribe = (listener: () => void) => {
    this.listeners.add(listener)
    return () => {
      this.listeners.delete(listener)
    }
  }

  readonly snapshot = () => this.view

  add(files: Iterable<File>) {
    for (const file of files) {
      const error = this.options.validate(file)
      this.items.push({
        key: this.nextKey++,
        file,
        state: error ? 'failed' : 'selected',
        confirmed: 0,
        inFlight: 0,
        rate: 0,
        resumed: false,
        error,
      })
    }
    this.emit()
  }

  start() {
    for (const item of this.items) if (item.state === 'selected') item.state = 'waiting'
    this.emit()
    this.pump()
  }

  pause(key: number) {
    const item = this.find(key)
    if (!item) return
    if (item.state === 'waiting') {
      item.state = 'paused'
      this.emit()
    } else if (item.state === 'active' && this.running?.key === key) {
      this.running.abort.abort()
    }
  }

  resume(key: number) {
    const item = this.find(key)
    if (!item || (item.state !== 'paused' && item.state !== 'failed')) return
    if (item.state === 'failed' && this.options.validate(item.file)) return
    item.state = 'waiting'
    item.error = undefined
    this.emit()
    this.pump()
  }

  async remove(key: number) {
    const item = this.find(key)
    if (!item) return
    if (this.running?.key === key) this.running.abort.abort()
    this.items = this.items.filter((entry) => entry !== item)
    this.samples.delete(key)
    this.emit()
    if (item.uploadId !== undefined && item.state !== 'done') {
      await this.transport.cancel(item.uploadId).finally(() => this.options.onChanged())
    }
  }

  clearFinished() {
    this.items = this.items.filter((item) => item.state !== 'done')
    this.emit()
  }

  dispose() {
    this.disposed = true
    this.running?.abort.abort()
    this.listeners.clear()
  }

  private find(key: number) {
    return this.items.find((item) => item.key === key)
  }

  private emit() {
    this.view = this.items.map((item) => ({ ...item }))
    for (const listener of this.listeners) listener()
  }

  private pump() {
    if (this.running || this.disposed) return
    const next = this.items.find((item) => item.state === 'waiting')
    if (!next) return
    const abort = new AbortController()
    this.running = { key: next.key, abort }
    void this.process(next, abort.signal).finally(() => {
      if (this.running?.key === next.key) this.running = undefined
      this.pump()
    })
  }

  private async process(item: MutableItem, signal: AbortSignal) {
    item.state = 'active'
    item.error = undefined
    this.emit()
    let failures = 0
    let progress = item.confirmed
    for (;;) {
      try {
        await this.transfer(item, signal)
        return
      } catch (error) {
        item.inFlight = 0
        if (signal.aborted || this.disposed) {
          this.stop(item, 'paused')
          return
        }
        if (sessionInvalid(error)) {
          this.stop(item, 'paused')
          this.options.onSessionLost(error)
          return
        }
        if (error instanceof ApiError && error.code === 'not_found') {
          item.uploadId = undefined
          item.confirmed = 0
        }
        if (item.confirmed > progress) failures = 0
        progress = item.confirmed
        if (!retryable(error) || ++failures > maxFailures) {
          item.error = describe(error)
          this.stop(item, 'failed')
          return
        }
        const delay =
          error instanceof ApiError && error.retryAt
            ? Math.max(0, error.retryAt - this.now())
            : Math.min(maxDelay, 1000 * 2 ** (failures - 1))
        item.phase = 'retrying'
        item.retryAt = this.now() + delay
        this.emit()
        await this.wait(delay, signal)
        item.retryAt = undefined
        if (signal.aborted || this.disposed) {
          this.stop(item, 'paused')
          return
        }
      }
    }
  }

  private stop(item: MutableItem, state: ItemState) {
    item.state = state
    item.phase = undefined
    item.retryAt = undefined
    item.rate = 0
    this.samples.delete(item.key)
    this.emit()
  }

  private async transfer(item: MutableItem, signal: AbortSignal) {
    let upload: Upload
    if (item.uploadId === undefined) {
      item.phase = 'preparing'
      this.emit()
      item.fingerprint ??= await this.options.fingerprint(item.file)
      const claimed = new Set(this.items.map((entry) => entry.uploadId))
      const pending = (await this.transport.list(signal)).find(
        (entry) =>
          entry.fingerprint === item.fingerprint &&
          entry.fileName === item.file.name &&
          entry.fileSize === item.file.size &&
          !claimed.has(entry.id),
      )
      upload =
        pending ??
        (await this.transport.create(
          { fileName: item.file.name, fileSize: item.file.size, fingerprint: item.fingerprint },
          signal,
        ))
      item.uploadId = upload.id
      item.resumed = pending !== undefined && pending.receivedBytes > 0
      this.options.onChanged()
    } else {
      upload = await this.transport.status(item.uploadId, signal)
    }

    for (;;) {
      if (this.finish(item, upload)) return
      item.confirmed = upload.receivedBytes
      item.phase = 'sending'
      this.emit()
      const offset = upload.receivedBytes
      const end = Math.min(item.file.size, offset + this.options.chunkBytes)
      upload = await this.transport.send(
        item.uploadId,
        offset,
        item.file.slice(offset, end),
        signal,
        (loaded) => {
          item.inFlight = loaded
          this.measure(item)
          this.emit()
        },
      )
      item.inFlight = 0
      if (end > offset && upload.receivedBytes <= offset && !upload.file) {
        throw new ApiError(0, 'invalid_response', 'Сервер не принял часть файла.')
      }
    }
  }

  private finish(item: MutableItem, upload: Upload) {
    if (!upload.file) return false
    item.confirmed = item.file.size
    this.stop(item, 'done')
    this.options.onPublished(upload.file)
    return true
  }

  private measure(item: MutableItem) {
    const at = this.now()
    const bytes = item.confirmed + item.inFlight
    const last = this.samples.get(item.key)
    if (!last) {
      this.samples.set(item.key, { at, bytes })
      return
    }
    if (at - last.at < 1000) return
    const rate = ((bytes - last.bytes) * 1000) / (at - last.at)
    item.rate = item.rate ? item.rate * 0.7 + rate * 0.3 : rate
    this.samples.set(item.key, { at, bytes })
  }
}
