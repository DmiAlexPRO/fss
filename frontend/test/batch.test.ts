import assert from 'node:assert/strict'
import { test } from 'node:test'
import { ApiError, type FilePolicy, type Upload } from '../src/api/client.ts'
import { existingSelection, fileExtension, validateFile } from '../src/features/files/batch.ts'
import { UploadQueue, type UploadTransport } from '../src/features/files/uploadQueue.ts'
import { formatBytes, formatDuration } from '../src/shared/lib/format.ts'

const policy: Pick<FilePolicy, 'maxFileBytes' | 'maxFilenameBytes'> = {
  maxFileBytes: 10,
  maxFilenameBytes: 10,
}

test('file validation allows any suffix and checks UTF-8 names and size', () => {
  assert.equal(validateFile({ name: 'ТЕА.TXT', size: 10 }, policy), undefined)
  assert.equal(validateFile({ name: 'README', size: 0 }, policy), undefined)
  assert.equal(fileExtension('scan.backup.PNG'), '.png')
  assert.equal(formatBytes(1024), '1 КБ')
  assert.equal(formatDuration(3725), '1 ч 2 мин')
  assert.equal(formatDuration(42), '42 с')
  assert.match(validateFile({ name: 'ЧЕТЫ.ТXT', size: 10 }, policy) ?? '', /Недопустимое имя/)
  assert.match(validateFile({ name: 'x/y.txt', size: 10 }, policy) ?? '', /Недопустимое имя/)
  assert.match(validateFile({ name: 'x\\y.txt', size: 10 }, policy) ?? '', /Недопустимое имя/)
  assert.match(validateFile({ name: 'a.png', size: 11 }, policy) ?? '', /превышает/)
})

test('only IDs present in the latest list remain selected', () => {
  assert.deepEqual(existingSelection([1, 2, 3], new Set([2, 3, 4])), [2, 3])
})

type Server = { uploads: Map<number, Upload & { data: number[] }>; calls: string[] }

function fakeTransport(server: Server, faults: { send?: number[] } = {}): UploadTransport {
  let next = 1
  const view = (upload: Upload & { data: number[] }): Upload => {
    return {
      id: upload.id,
      fileName: upload.fileName,
      fileSize: upload.fileSize,
      receivedBytes: upload.receivedBytes,
      fingerprint: upload.fingerprint,
      file: upload.file,
    }
  }
  return {
    async list() {
      server.calls.push('list')
      return [...server.uploads.values()].filter((entry) => !entry.file).map(view)
    },
    async create(body) {
      server.calls.push('create')
      const upload = { id: next++, ...body, receivedBytes: 0, data: [] as number[] }
      server.uploads.set(upload.id, upload)
      return view(upload)
    },
    async status(id) {
      server.calls.push(`status ${id}`)
      const upload = server.uploads.get(id)
      if (!upload) throw new ApiError(404, 'not_found', 'missing')
      return view(upload)
    },
    async send(id, offset, body) {
      server.calls.push(`send ${id}@${offset}`)
      const upload = server.uploads.get(id)!
      if (offset !== upload.receivedBytes) throw new ApiError(409, 'offset_mismatch', 'offset')
      const bytes = [...new Uint8Array(await body.arrayBuffer())]
      if (faults.send?.length && faults.send[0] === offset) {
        faults.send.shift()
        upload.data.push(...bytes.slice(0, 2))
        upload.receivedBytes += 2
        throw new ApiError(0, 'connection_failed', 'reset')
      }
      upload.data.push(...bytes)
      upload.receivedBytes += bytes.length
      if (upload.receivedBytes === upload.fileSize) {
        upload.file = {
          id,
          fileName: upload.fileName,
          fileSize: upload.fileSize,
          mimeType: 'application/octet-stream',
          uploadDate: '2026-11-27T00:00:00Z',
          antivirusStatus: 'not_scanned',
        }
      }
      return view(upload)
    },
    async cancel(id) {
      server.calls.push(`cancel ${id}`)
      server.uploads.delete(id)
    },
  }
}

function queueFor(transport: UploadTransport, published: number[] = []) {
  return new UploadQueue(transport, {
    chunkBytes: 4,
    validate: (file) => validateFile(file, { maxFileBytes: 100, maxFilenameBytes: 50 }),
    fingerprint: async (file) => `${file.name}-${file.size}`.padEnd(64, '0'),
    onPublished: (file) => published.push(file.id),
    onChanged: () => undefined,
    onSessionLost: () => assert.fail('session lost'),
    wait: async () => undefined,
  })
}

async function settled(queue: UploadQueue) {
  for (let i = 0; i < 200; i++) {
    if (!queue.snapshot().some((item) => item.state === 'waiting' || item.state === 'active')) {
      return queue.snapshot()
    }
    await new Promise((resolve) => setTimeout(resolve, 1))
  }
  assert.fail('queue did not settle')
}

test('the queue sends a file in chunks and publishes it', async () => {
  const server: Server = { uploads: new Map(), calls: [] }
  const published: number[] = []
  const queue = queueFor(fakeTransport(server), published)
  queue.add([new File(['abcdefghij'], 'a.bin')])
  queue.start()
  const [item] = await settled(queue)
  assert.equal(item.state, 'done')
  assert.deepEqual(published, [1])
  assert.deepEqual(server.calls, ['list', 'create', 'send 1@0', 'send 1@4', 'send 1@8'])
  assert.equal(String.fromCharCode(...server.uploads.get(1)!.data), 'abcdefghij')
})

test('an interrupted chunk resumes from the server offset', async () => {
  const server: Server = { uploads: new Map(), calls: [] }
  const queue = queueFor(fakeTransport(server, { send: [4] }))
  queue.add([new File(['abcdefghij'], 'a.bin')])
  queue.start()
  const [item] = await settled(queue)
  assert.equal(item.state, 'done')
  assert.deepEqual(server.calls, ['list', 'create', 'send 1@0', 'send 1@4', 'status 1', 'send 1@6'])
  assert.equal(String.fromCharCode(...server.uploads.get(1)!.data), 'abcdefghij')
})

test('a reselected file continues a pending upload with the same fingerprint', async () => {
  const server: Server = { uploads: new Map(), calls: [] }
  const fingerprint = 'a.bin-10'.padEnd(64, '0')
  server.uploads.set(9, {
    id: 9,
    fileName: 'a.bin',
    fileSize: 10,
    receivedBytes: 6,
    fingerprint,
    data: [...new TextEncoder().encode('abcdef')],
  })
  const queue = queueFor(fakeTransport(server))
  queue.add([new File(['abcdefghij'], 'a.bin')])
  queue.start()
  const [item] = await settled(queue)
  assert.equal(item.state, 'done')
  assert.equal(item.resumed, true)
  assert.deepEqual(server.calls, ['list', 'send 9@6'])
  assert.equal(String.fromCharCode(...server.uploads.get(9)!.data), 'abcdefghij')
})

test('invalid files fail immediately and permanent errors stop the item', async () => {
  const server: Server = { uploads: new Map(), calls: [] }
  const transport = fakeTransport(server)
  transport.create = async () => {
    throw new ApiError(409, 'quota_exceeded', 'Загрузка невозможна.')
  }
  const queue = queueFor(transport)
  queue.add([new File(['x'], 'bad/name'), new File(['x'], 'ok.bin')])
  assert.equal(queue.snapshot()[0].state, 'failed')
  queue.start()
  const items = await settled(queue)
  assert.equal(items[1].state, 'failed')
  assert.match(items[1].error ?? '', /Загрузка невозможна/)
})
