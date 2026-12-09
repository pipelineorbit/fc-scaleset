const numberFormatter = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 })
const integerFormatter = new Intl.NumberFormat()
const dateFormatter = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' })
const preciseFormatter = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'medium' })
const clockFormatter = new Intl.DateTimeFormat(undefined, { hour: 'numeric', minute: '2-digit' })

export const number = (value?: number | null) => value == null ? '—' : integerFormatter.format(value)
export const decimal = (value: number) => numberFormatter.format(value)
export const percent = (ratio?: number | null) => ratio == null ? '—' : `${decimal(ratio * 100)}%`
export const date = (timestamp?: number | null, precise = false) => timestamp == null ? '—' : (precise ? preciseFormatter : dateFormatter).format(timestamp)
export const clock = (timestamp: number) => clockFormatter.format(timestamp)
export const words = (value: string) => value.replace(/[_-]+/g, ' ')

export function bytes(value?: number | null) {
  if (value == null) return '—'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let unit = 0
  while (Math.abs(value) >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }

  return `${decimal(value)} ${units[unit]}`
}

export const mebibytes = (value: number) => bytes(value * 1024 ** 2)
export const gibibytes = (value: number) => bytes(value * 1024 ** 3)

export function duration(seconds?: number | null) {
  if (seconds == null) return '—'
  if (seconds < 1 && seconds > 0) return `${Math.round(seconds * 1000)} ms`
  if (seconds < 60) return `${decimal(seconds)} s`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${Math.floor(seconds % 60)}s`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ${Math.floor(seconds % 3600 / 60)}m`
  return `${Math.floor(seconds / 86400)}d ${Math.floor(seconds % 86400 / 3600)}h`
}

export function safeWebURL(input?: string | null) {
  if (!input) return undefined
  try {
    const url = new URL(input)
    if ((url.protocol === 'https:' || url.protocol === 'http:') && !url.username && !url.password) {
      return url.href
    }
  } catch {
    // Invalid links remain plain text.
  }
}
