export function closestSample<T extends { at: number }>(points: T[], target: number) {
  let left = 0
  let right = points.length - 1
  while (left < right) {
    const middle = Math.floor((left + right) / 2)
    if (points[middle].at < target) left = middle + 1
    else right = middle
  }
  return left > 0 && target - points[left - 1].at < points[left].at - target ? left - 1 : left
}

export interface PlotPoint {
  x: number
  y: number | null
}

export function drawPath(points: PlotPoint[], columns: number): string {
  if (!points.length) return ''
  const start = points[0].x
  const span = points[points.length - 1].x - start
  const pieces: string[] = []
  let cursor = 0
  let command = 'M'
  const draw = (index: number) => {
    const point = points[index]
    pieces.push(`${command}${point.x.toFixed(2)},${point.y!.toFixed(2)}`)
    command = 'L'
  }

  while (cursor < points.length) {
    const first = cursor
    const value = points[cursor].y
    if (value == null) {
      command = 'M'
      cursor++
      continue
    }
    let lowest = first
    let highest = first
    const bucket = (index: number) => span ? Math.floor((points[index].x - start) / span * columns) : 0
    while (++cursor < points.length && points[cursor].y != null && bucket(cursor) === bucket(first)) {
      if (points[cursor].y! < points[lowest].y!) lowest = cursor
      if (points[cursor].y! > points[highest].y!) highest = cursor
    }
    for (const index of new Set([first, Math.min(highest, lowest), Math.max(highest, lowest), cursor - 1])) draw(index)
  }
  return pieces.join(' ')
}
