const date = new Intl.DateTimeFormat('ru-RU', { dateStyle: 'medium', timeStyle: 'short' })
const number = new Intl.NumberFormat('ru-RU', { maximumFractionDigits: 1 })
const units = ['Б', 'КиБ', 'МиБ', 'ГиБ', 'ТиБ', 'ПиБ']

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
