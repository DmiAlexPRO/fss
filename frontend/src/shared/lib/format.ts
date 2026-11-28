const date = new Intl.DateTimeFormat('ru-RU', { dateStyle: 'medium', timeStyle: 'short' })
const number = new Intl.NumberFormat('ru-RU', { maximumFractionDigits: 1 })
const units = ['Б', 'КБ', 'МБ', 'ГБ', 'ТБ', 'ПБ']

export function formatDate(iso: string) {
  return date.format(new Date(iso))
}

export function formatBytes(size: number) {
  let index = 0
  while (size >= 1024 && index < units.length - 1) {
    size /= 1024
    index++
  }
  return `${number.format(size)} ${units[index]}`
}

export function formatDuration(seconds: number) {
  const total = Math.max(1, Math.round(seconds))
  const hours = Math.floor(total / 3600)
  const minutes = Math.floor((total % 3600) / 60)
  if (hours > 0) return minutes > 0 ? `${hours} ч ${minutes} мин` : `${hours} ч`
  if (minutes > 0) return `${minutes} мин`
  return `${total} с`
}
