import assert from 'node:assert/strict'
import { test } from 'node:test'
import type { FilePolicy } from '../src/api/client'
import { existingSelection, fileExtension, validateBatch } from '../src/features/files/batch.ts'
import { formatBytes } from '../src/shared/lib/format.ts'

const policy: FilePolicy = {
  antivirusMode: 'disabled',
  maxFileBytes: 10,
  maxBatchBytes: 15,
  maxUploadFiles: 2,
  maxDeleteIds: 10,
  quotaBytes: 100,
  quotaFiles: 10,
  maxFilenameBytes: 10,
  uploadTimeoutSeconds: 300,
  requestTimeoutSeconds: 15,
}

test('batch validation allows any suffix and checks UTF-8 names and limits', () => {
  assert.equal(validateBatch([{ name: 'ТЕА.TXT', size: 10 }], policy), undefined)
  assert.equal(
    validateBatch(
      [
        { name: 'a.custom', size: 10 },
        { name: 'README', size: 0 },
      ],
      policy,
    ),
    undefined,
  )
  assert.equal(fileExtension('scan.backup.PNG'), '.png')
  assert.equal(formatBytes(1024), '1 КиБ')
  assert.match(validateBatch([{ name: 'ЧЕТЫ.ТXT', size: 10 }], policy) ?? '', /Недопустимое имя/)
  assert.match(validateBatch([{ name: 'x/y.txt', size: 10 }], policy) ?? '', /Недопустимое имя/)
  assert.match(validateBatch([{ name: 'a.png', size: 11 }], policy) ?? '', /превышает/)
  assert.match(
    validateBatch(
      [
        { name: 'a.txt', size: 9 },
        { name: 'b.txt', size: 7 },
      ],
      policy,
    ) ?? '',
    /Размер партии/,
  )
  assert.match(
    validateBatch(
      Array.from({ length: 3 }, () => ({ name: 'a.txt', size: 2 })),
      policy,
    ) ?? '',
    /до 2 файлов/,
  )
})

test('only IDs present in the latest list remain selected', () => {
  assert.deepEqual(existingSelection([4, 2, 5], new Set([5, 2])), [2, 5])
  assert.deepEqual(existingSelection([4, 2, 5], new Set()), [])
})
