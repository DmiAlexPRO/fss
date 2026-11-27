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

export function validateBatch(files: Pick<File, 'name' | 'size'>[], policy: FilePolicy) {
  if (files.length > policy.maxUploadFiles) {
    return `В одной партии до ${policy.maxUploadFiles} файлов.`
  }
  let total = 0
  for (const { name, size } of files) {
    if (!isValidName(name, policy.maxFilenameBytes)) return `Недопустимое имя файла «${name}».`
    if (size > policy.maxFileBytes) {
      return `Файл «${name}» превышает ${formatBytes(policy.maxFileBytes)}.`
    }
    total += size
  }
  if (total > policy.maxBatchBytes) {
    return `Размер партии превышает ${formatBytes(policy.maxBatchBytes)}.`
  }
}

export function existingSelection<T>(ids: T[], available: ReadonlySet<T>) {
  return ids.filter((id) => available.has(id))
}
