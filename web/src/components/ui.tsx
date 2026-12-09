import { useEffect, useId, type ReactNode } from 'react'
import type { UseQueryResult } from '@tanstack/react-query'
import { ArrowDownRight, ArrowLeft, ArrowRight, ArrowUpRight, CircleAlert, Inbox } from 'lucide-react'
import { Link, useSearchParams } from 'react-router-dom'
import { APIError } from '../api/client'
import { date, safeWebURL, words } from './format'
import styles from './ui.module.css'

export function PageTitle({ crumb, title, subtitle, aside }: { crumb?: { to: string, text: string }, title: string, subtitle: string, aside?: ReactNode }) {
  useEffect(() => { document.title = `${title} · fc-scaleset` }, [title])
  return <header className={styles.pageHead}>
    <div>
      {crumb && <Link to={crumb.to} className={styles.crumb}><ArrowLeft size={13} />{crumb.text}</Link>}
      <h1 id="page-title" tabIndex={-1}>{title}</h1>
      <p>{subtitle}</p>
    </div>
    {aside}
  </header>
}

export function Panel({ title, subtitle, action, children, flush }: { title: string, subtitle?: string, action?: ReactNode, children: ReactNode, flush?: boolean }) {
  const id = useId()
  return <section className={styles.panel} aria-labelledby={id}>
    <header className={styles.panelHead}><div>
      <h2 id={id}>{title}</h2>
      {subtitle && <p>{subtitle}</p>}
    </div>{action}</header>
    <div className={flush ? undefined : styles.panelBody}>{children}</div>
  </section>
}

export function TextLink({ to, children }: { to: string, children: ReactNode }) {
  return <Link className={styles.textLink} to={to}>{children}<ArrowRight size={15} aria-hidden="true" /></Link>
}

export function ExternalLink({ href, children }: { href?: string | null, children: ReactNode }) {
  const url = safeWebURL(href)
  return url ? <a className={styles.externalLink} href={url} rel="noreferrer">{children}<ArrowUpRight size={14} aria-hidden="true" /></a> : children
}

export type Tone = 'good' | 'warn' | 'bad' | 'info' | 'neutral'

export function toneFor(value: string): Tone {
  if (/^(not[-_ ]ready|lost|failed|failure|error|fatal|critical|rejected|held|open|boot[-_ ]failed)$/i.test(value)) return 'bad'
  if (/^(warning|warn|pending|backing[-_ ]off|draining|cordoned|paused|pulling)$/i.test(value)) return 'warn'
  if (/^(ready|healthy|listening|completed|succeeded|passed|ok|closed|busy)$/i.test(value)) return 'good'
  if (/^(idle|info|starting|running)$/i.test(value)) return 'info'
  return 'neutral'
}

export function Badge({ value, tone = toneFor(value) }: { value: string, tone?: Tone }) {
  return <span className={`${styles.badge} ${styles[tone]}`}><span aria-hidden="true" />{words(value) || 'Unknown'}</span>
}

export function Tags({ values }: { values?: string[] | null }) {
  return values?.length ? <span className={styles.tags}>{values.map(value => <span key={value}>{value}</span>)}</span> : <span className={styles.muted}>—</span>
}

export function Capacity({ label, used, total, format, tone = 'info', compact }: {
  label: string, used: number, total: number, format: (value: number) => string, tone?: Tone, compact?: boolean,
}) {
  return <div className={`${styles.capacity} ${styles[tone]} ${compact ? styles.compact : ''}`}>
    <div>{!compact && <strong>{label}</strong>}<span>{format(used)} / {format(total)}</span></div>
    {total > 0 ? <meter aria-label={label} min={0} max={total} value={Math.max(0, Math.min(used, total))} /> : <span className={styles.emptyMeter} />}
    {!compact && <small>{format(Math.max(0, total - used))} free</small>}
  </div>
}

export function Empty({ title = 'Nothing to show', description }: { title?: string, description?: string }) {
  return <div className={styles.empty}><Inbox size={25} aria-hidden="true" /><strong>{title}</strong>{description && <p>{description}</p>}</div>
}

export function QueryError({ error, retry, stale = false }: { error: Error, retry: () => unknown, stale?: boolean }) {
  const missing = error instanceof APIError && error.status === 404
  return <div role="alert" className={styles.error}>
    <CircleAlert size={19} aria-hidden="true" /><div>
      <strong>{missing ? 'Not found' : stale ? 'Updates interrupted' : 'Unable to load data'}</strong>
      <p>{missing ? 'This item may have been removed or not exist.' : stale ? 'Showing the last successful update.' : 'Check the connection to the controller and try again.'}</p>
    </div>{!missing && <button type="button" onClick={retry}>Retry</button>}
  </div>
}

export function Load<T>({ query, children }: { query: UseQueryResult<T>, children: (data: T) => ReactNode }) {
  if (query.data === undefined) {
    if (query.error) return <QueryError error={query.error} retry={query.refetch} />
    return <div className={styles.loading} role="status">Loading from the controller…</div>
  }
  return <>{query.error && <QueryError error={query.error} retry={query.refetch} stale />}{children(query.data)}</>
}

export function DataTable<T>({ columns, rows, rowKey, empty, label }: {
  columns: { title: string, render: (row: T) => ReactNode }[], rows?: T[] | null, rowKey: (row: T) => string | number, empty?: string, label: string,
}) {
  if (!rows?.length) return <Empty title={empty ?? 'No results'} description="New data appears here automatically." />
  return <div className={styles.tableScroll} tabIndex={0} role="region" aria-label={`${label} table`}>
    <table className={styles.table}>
      <thead><tr>{columns.map(col => <th key={col.title} scope="col">{col.title}</th>)}</tr></thead>
      <tbody>{rows.map(row => <tr key={rowKey(row)}>{columns.map(col => <td key={col.title}>{col.render(row)}</td>)}</tr>)}</tbody>
    </table>
  </div>
}

export function Pagination({ before }: { before?: string | null }) {
  const [params, setParams] = useSearchParams()
  const current = params.has('before')
  if (!before && !current) return null
  const go = (cursor?: string) => {
    const next = new URLSearchParams(params)
    if (cursor) next.set('before', cursor)
    else next.delete('before')
    setParams(next)
  }
  return <nav className={styles.pagination} aria-label="Pagination">
    {current && <button type="button" onClick={() => go()}><ArrowLeft size={15} /> First page</button>}
    {before && <button type="button" onClick={() => go(before)}>Next page <ArrowRight size={15} /></button>}
  </nav>
}

export function Select({ label, value, options, onChange }: {
  label: string, value: string, options: { value: string, label: string }[], onChange: (value: string) => void,
}) {
  return <label className={styles.field}>{label}
    <select value={value} onChange={event => onChange(event.target.value)}>
      {options.map(option => <option key={option.value} value={option.value}>{option.label}</option>)}
    </select>
  </label>
}

export function SearchFilter({ label, value, placeholder, onChange }: {
  label: string, value: string, placeholder: string, onChange: (value: string) => void,
}) {
  return <form className={styles.searchFilter} onSubmit={event => {
    event.preventDefault()
    const input = new FormData(event.currentTarget).get('value')
    if (typeof input === 'string') onChange(input.trim())
  }}>
    <label className={styles.field}>{label}
      <input name="value" key={value} type="search" defaultValue={value} placeholder={placeholder} />
    </label>
    <button type="submit">Apply</button>
  </form>
}

export function Facts({ values }: { values: [string, ReactNode][] }) {
  return <dl className={styles.facts}>{values.map(([label, value]) => <div key={label}><dt>{label}</dt><dd>{value ?? '—'}</dd></div>)}</dl>
}

export function Time({ value }: { value?: number | null }) {
  return value == null || value <= 0 ? <>—</> : <time dateTime={new Date(value).toISOString()}>{date(value, true)}</time>
}

export function Tile({ icon, label, value, note, to, color }: {
  icon: ReactNode, label: string, value: ReactNode, note: ReactNode, to: string, color?: 'teal' | 'violet' | 'sky',
}) {
  return <Link to={to} className={`${styles.tile} ${color ? styles[color] : ''}`}>
    <span className={styles.tileHead}><span className={styles.tileIcon} aria-hidden="true">{icon}</span><ArrowDownRight size={16} className={styles.tileArrow} aria-hidden="true" /></span>
    <span className={styles.tileLabel}>{label}</span><strong>{value}</strong><small>{note}</small>
  </Link>
}
