import { Link, useSearchParams } from 'react-router-dom'
import { detailPath, useData, withQuery } from '../api/client'
import type { WebBreaker, WebEvent, WebPage, WebScaleSetSample, WebStats } from '../api/types'
import { type Series } from '../components/Chart'
import { clock, date, duration, number, percent, words } from '../components/format'
import { Badge, Empty, Load, Panel, Select } from '../components/ui'
import styles from './dashboard.module.css'

export const sampleRanges = [
  { value: '1h', label: 'Last hour' }, { value: '6h', label: 'Last 6 hours' },
  { value: '24h', label: 'Last 24 hours' }, { value: '7d', label: 'Last 7 days' },
  { value: '30d', label: 'Last 30 days' },
]

export function useRange(key: string, fallback: string) {
  const [params, setParams] = useSearchParams()
  const requested = params.get(key)
  return {
    value: sampleRanges.some(range => range.value === requested) ? requested! : fallback,
    onChange(value: string) {
      setParams(existing => {
        const next = new URLSearchParams(existing)
        if (value === fallback) next.delete(key)
        else next.set(key, value)
        return next
      })
    },
  }
}

export const runnerSeries: Series<WebScaleSetSample>[] = [
  { label: 'Busy', value: point => point.busy },
  { label: 'Idle', value: point => point.idle },
  { label: 'Pending', value: point => point.pending },
  { label: 'Starting', value: point => point.starting },
]

export function ObjectLink({ object }: { object: string }) {
  const slash = object.indexOf('/')
  const type = slash < 0 ? '' : object.slice(0, slash)
  const collection = type === 'server' ? 'servers' : type === 'scaleset' ? 'scalesets' : type === 'runner' ? 'runners' : ''
  const name = object.slice(slash + 1)
  return collection && name ? <Link to={detailPath(collection, name)}>{name}</Link> : <>{object || '—'}</>
}

export function NamedLink({ collection, name }: { collection: string, name?: string | null }) {
  return name ? <Link to={detailPath(collection, name)}>{name}</Link> : <>—</>
}

export function EventsPreview({ events, limit = 6 }: { events?: WebEvent[] | null, limit?: number }) {
  if (!events?.length) return <Empty title="No recent events" description="New activity will be listed here." />
  return <ul className={styles.list}>{events.slice(0, limit).map(event => <li key={event.id}>
    <Badge value={event.severity} /> <ObjectLink object={event.object} />
    <small><time dateTime={new Date(event.at).toISOString()} title={date(event.at)}>{clock(event.at)}</time></small>
    <p>{event.message || words(event.reason || event.kind)}</p>
  </li>)}</ul>
}

export function ObjectEvents({ object }: { object: string }) {
  const path = withQuery('/events', { object, limit: '8' })
  const query = useData<WebPage<WebEvent>>(path)
  return <Panel title="Recent events" action={<Link to={withQuery('/events', { object })}>All for this item</Link>}>
    <Load query={query}>{data => <EventsPreview events={data.items} limit={8} />}</Load>
  </Panel>
}

export function Breakers({ items, linkTo }: { items?: WebBreaker[] | null, linkTo: 'servers' | 'scalesets' }) {
  if (!items?.length) return <Empty title="No open breakers" />
  return <div className={styles.rows}>{items.map(item => <div key={`${item.server}/${item.scaleSet}`}>
    <span><NamedLink collection={linkTo} name={linkTo === 'servers' ? item.server : item.scaleSet} />
      <small className={styles.secondary}>{item.lastFailure || 'Circuit breaker open'} · {duration(item.waitSeconds)} retry delay</small>
      {item.since > 0 && <small className={styles.secondary}>Since {date(item.since)}{item.trial ? ` · Trial: ${item.trial}` : ''}</small>}
    </span><Badge value="open" />
  </div>)}</div>
}

export function Stats({ scaleSet }: { scaleSet?: string }) {
  const range = useRange('statsRange', '7d')
  const query = useData<WebStats>(withQuery('/stats', { scaleSet, range: range.value }), 60000)
  return <Panel title={scaleSet ? 'Scale set statistics' : 'Fleet statistics'} subtitle="Percentiles, outcomes, and utilization"
    action={<Select label="Statistics range" options={sampleRanges} {...range} />}>
    <Load query={query}>{stats => {
      const timeMetrics = [
        { label: 'Job wait time', value: stats.waiting }, { label: 'Job run time', value: stats.run }, { label: 'Runner boot time', value: stats.boot },
      ]
      return <div className={styles.stats}>
        {timeMetrics.map(metric => <div className={styles.metric} key={metric.label}><h3>{metric.label}</h3>
          <p>p50 <strong>{duration(metric.value.p50)}</strong></p><p>p95 <strong>{duration(metric.value.p95)}</strong></p>
        </div>)}
        {([['Job results', stats.results], ['Runner end reasons', stats.ends]] as const).map(([title, values]) => <div className={styles.metric} key={title}>
          <h3>{title}</h3>{Object.keys(values ?? {}).length ? Object.entries(values ?? {}).sort().map(([key, value]) => <p key={key}>{words(key)} <strong>{number(value)}</strong></p>) : <p>No records</p>}
        </div>)}
        <div className={styles.metric}><h3>Utilization</h3>
          <p>Runners busy <strong>{percent(stats.busyShare)}</strong></p>
          <p>Fleet vCPUs <strong>{percent(stats.vcpuUse)}</strong></p>
          <p>Fleet memory <strong>{percent(stats.memoryUse)}</strong></p>
        </div>
      </div>
    }}</Load>
  </Panel>
}
