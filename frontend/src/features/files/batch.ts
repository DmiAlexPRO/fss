import type { FilePolicy } from '../../api/client'
import { formatBytes } from '../../shared/lib/format.ts'

export function fileExtension(name: string) {
  const dot = name.lastIndexOf('.')
  return dot >= 0 ? name.slice(dot).toLowerCase() : ''
}

function isValidName(name: string, maxBytes: number) {
  return (
    name !== '' &&
    name !== '.' &&
    name !== '..' &&
    !/[\\/\p{Cc}]/u.test(name) &&
    new TextEncoder().encode(name).length <= maxBytes
  )
}

export function validateFile(
  { name, size }: Pick<File, 'name' | 'size'>,
  policy: Pick<FilePolicy, 'maxFileBytes' | 'maxFilenameBytes'>,
) {
  if (!isValidName(name, policy.maxFilenameBytes)) return 'Недопустимое имя файла.'
  if (size > policy.maxFileBytes) {
    return `Размер ${formatBytes(size)} превышает допустимые ${formatBytes(policy.maxFileBytes)}.`
  }
}

export function existingSelection<T>(ids: T[], available: ReadonlySet<T>) {
  return ids.filter((id) => available.has(id))
}
