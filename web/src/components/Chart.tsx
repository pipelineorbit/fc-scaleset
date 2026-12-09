import { useId, useMemo, useState } from 'react'
import { clock, date, decimal } from './format'
import { closestSample, drawPath } from './samples'
import { Empty } from './ui'
import styles from './chart.module.css'

export interface Series<T> {
  label: string
  value: (point: T) => number | null | undefined
}

const shortDate = new Intl.DateTimeFormat(undefined, { month: 'short', day: 'numeric' })
const { left, right, top, bottom } = { left: 72, right: 665, top: 14, bottom: 164 }

export function Chart<T extends { at: number }>({ title, values, series, format = decimal, minimumMax = 1, showTitle, color = 0 }: {
  title: string, values?: T[] | null, series: Series<T>[], format?: (value: number) => string, minimumMax?: number, showTitle?: boolean,
  // color picks the palette entry of the first series.
  color?: number,
}) {
  const id = useId()
  const gradient = `fill${id.replace(/[^\w-]/g, '')}`
  const [selectedAt, selectAt] = useState<number>()
  const plot = useMemo(() => {
    const points = [...values ?? []].sort((a, b) => a.at - b.at)
    const first = points[0]
    const last = points.at(-1)
    if (!first || !last) return
    const maximum = series.reduce((max, item) => points.reduce((out, point) => Math.max(out, item.value(point) ?? 0), max), minimumMax)
    const magnitude = 10 ** Math.floor(Math.log10(maximum))
    const step = ([1, 2, 2.5, 5, 10].find(candidate => candidate >= maximum / magnitude / 4) ?? 10) * magnitude
    const high = Math.ceil(maximum / step) * step
    const ticks = Array.from({ length: Math.round(high / step) + 1 }, (_, index) => index * step)
    const x = (at: number) => first.at === last.at ? (left + right) / 2 : left + (at - first.at) / (last.at - first.at) * (right - left)
    const y = (value: number) => bottom - Math.max(0, value) / high * (bottom - top)
    const lines = series.map((item, index) => {
      const data = points.map(point => {
        const value = item.value(point)
        return { x: x(point.at), y: value == null ? null : y(value) }
      })
      const path = drawPath(data, right - left)
      const area = index < 2 && first.at !== last.at && data.every(point => point.y != null)
        ? `${path} L${x(last.at)},${bottom} L${x(first.at)},${bottom} Z` : undefined
      return { path, area }
    })
    return { first, last, points, ticks, x, y, lines }
  }, [values, series, minimumMax])
  if (!plot) return <Empty title="No samples in this range" description="Charts fill in as the controller records samples." />
  const { first, last, points, ticks, x, y, lines } = plot
  const selectedIndex = selectedAt == null ? points.length - 1 : closestSample(points, selectedAt)
  const selected = points[selectedIndex]
  const dates = first.at === last.at ? [first.at] : [first.at, (first.at + last.at) / 2, last.at]
  const showDate = last.at - first.at > 2 * 86400000
  const otherDay = first.at !== last.at && shortDate.format(first.at) !== shortDate.format(last.at)
  const sampleDescription = series.map(item => {
    const value = item.value(selected)
    return `${item.label}: ${value == null ? 'unavailable' : format(value)}`
  }).join(', ')

  return <figure className={styles.figure}>
    {showTitle && <h3 className={styles.heading}>{title}</h3>}
    <svg viewBox={`0 0 680 ${otherDay && !showDate ? 208 : 195}`} role="img" aria-labelledby={id} className={styles.svg} onPointerMove={event => {
      const matrix = event.currentTarget.getScreenCTM()
      if (!matrix) return
      const position = new DOMPoint(event.clientX, event.clientY).matrixTransform(matrix.inverse())
      if (position.x < left || position.x > right) return
      const at = first.at + (position.x - left) / (right - left) * (last.at - first.at)
      selectAt(points[closestSample(points, at)].at)
    }} onPointerLeave={() => selectAt(undefined)}>
      <title id={id}>{title}.{points.length > 1 ? ' Use the sample picker below to inspect values over time.' : ''}</title>
      {ticks.map(tick => <g key={tick}>
        <line x1={left} x2={right} y1={y(tick)} y2={y(tick)} className={styles.grid} />
        <text x={left - 8} y={y(tick) + 4} textAnchor="end">{format(tick)}</text>
      </g>)}
      {dates.map((at, index) => {
        const anchor = dates.length === 1 || index === 1 ? 'middle' : index === 0 ? 'start' : 'end'
        return <g key={at}>
          <text x={x(at)} y={188} textAnchor={anchor}>{showDate ? shortDate.format(at) : clock(at)}</text>
          {otherDay && !showDate && index !== 1 && <text x={x(at)} y={202} textAnchor={anchor}>{shortDate.format(at)}</text>}
        </g>
      })}
      <line x1={x(selected.at)} x2={x(selected.at)} y1={top} y2={bottom} className={styles.guide} />
      {series.map((item, index) => {
        const value = item.value(selected)
        const { path, area } = lines[index]
        const fill = `${gradient}-${index}`
        return <g className={styles[`series${(index + color) % 6}`]} key={item.label}>
          {area && <>
            <defs><linearGradient id={fill} x1="0" y1="0" x2="0" y2="1">
              <stop offset="0" stopColor="currentColor" stopOpacity={index === 0 ? 0.32 : 0.16} />
              <stop offset="1" stopColor="currentColor" stopOpacity="0" />
            </linearGradient></defs>
            <path d={area} className={styles.area} fill={`url(#${fill})`} />
          </>}
          <path d={path} fill="none" vectorEffect="non-scaling-stroke" />
          {value != null && <circle cx={x(selected.at)} cy={y(value)} r="3.8" />}
        </g>
      })}
    </svg>
    <figcaption className={styles.caption}>
      <div className={styles.legend}>{series.map((item, index) => {
        const value = item.value(selected)
        return <span key={item.label}><i className={styles[`series${(index + color) % 6}`]} aria-hidden="true" />{item.label}<strong>{value == null ? '—' : format(value)}</strong></span>
      })}</div>
      {points.length > 1 ? <label className={styles.picker}>
        <span>Sample time</span>
        <input type="range" min={0} max={points.length - 1} value={selectedIndex}
          aria-label="Sample time" aria-valuetext={`${date(selected.at)}. ${sampleDescription}`}
          onChange={event => selectAt(points[event.target.valueAsNumber].at)} />
        <time dateTime={new Date(selected.at).toISOString()}>{date(selected.at)}</time>
      </label> : <time className={styles.picker} dateTime={new Date(selected.at).toISOString()}>{date(selected.at)}</time>}
    </figcaption>
  </figure>
}
