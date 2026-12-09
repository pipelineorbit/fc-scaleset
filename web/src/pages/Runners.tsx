import { useParams } from 'react-router-dom'
import { detailPath, useData, useListFilters, withQuery } from '../api/client'
import type { WebPage, WebRunner, WebRunnerDetail } from '../api/types'
import { duration, words } from '../components/format'
import { Badge, DataTable, Empty, ExternalLink, Facts, Load, PageTitle, Pagination, Panel, SearchFilter, Select, Time } from '../components/ui'
import { NamedLink, ObjectEvents } from './common'
import styles from './dashboard.module.css'

const phases = ['pending', 'registering', 'starting', 'idle', 'busy', 'stopping', 'terminated']

export function RunnerTable({ rows }: { rows?: WebRunner[] | null }) {
  return <DataTable label="Runners" rows={rows} rowKey={row => row.name} empty="No matching runners" columns={[
    { title: 'Runner', render: row => <NamedLink collection="runners" name={row.name} /> },
    { title: 'Phase', render: row => <Badge value={row.phase} /> },
    { title: 'Scale set', render: row => <NamedLink collection="scalesets" name={row.scaleSet} /> },
    { title: 'Server', render: row => <NamedLink collection="servers" name={row.server} /> },
    { title: 'Image', render: row => <code>{row.image || '—'}</code> },
    { title: 'Created', render: row => <Time value={row.createdAt} /> },
    { title: 'End reason', render: row => row.endReason ? words(row.endReason) : '—' },
  ]} />
}

export function Runners() {
  const filters = useListFilters()
  const phase = filters.get('phase')
  const query = useData<WebPage<WebRunner>>(withQuery('/runners', {
    scaleSet: filters.get('scaleSet'), server: filters.get('server'), phase, before: filters.get('before'),
  }))
  const phaseOptions = phase && !phases.includes(phase) ? [...phases, phase] : phases
  return <>
    <PageTitle title="Runners" subtitle="Track active and historical microVM runners across the fleet." />
    <div className={styles.stack}>
      <Panel title="Filter runners">
        <div className={styles.filters}>
          <SearchFilter label="Scale set" value={filters.get('scaleSet')} placeholder="Scale set name" onChange={value => filters.update('scaleSet', value)} />
          <SearchFilter label="Server" value={filters.get('server')} placeholder="Server name" onChange={value => filters.update('server', value)} />
          <Select label="Phase" value={phase} options={[
            { value: '', label: 'All phases' }, ...phaseOptions.map(value => ({ value, label: value[0].toUpperCase() + value.slice(1) })),
          ]} onChange={value => filters.update('phase', value)} />
        </div>
      </Panel>
      <Panel title="Runner inventory" flush>
        <Load query={query}>{data => <><RunnerTable rows={data.items} /><Pagination before={data.before} /></>}</Load>
      </Panel>
    </div>
  </>
}

export function Runner() {
  const name = useParams().name ?? ''
  const query = useData<WebRunnerDetail>(detailPath('runners', name))
  return <>
    <PageTitle title={name} subtitle="Runner lifecycle, job assignment, and troubleshooting."
      crumb={{ to: '/runners', text: 'Runners' }} aside={query.data && <Badge value={query.data.phase} />} />
    <Load query={query}>{runner => <div className={styles.stack}>
      <div className={styles.two}>
        <Panel title="Runner facts">
          <Facts values={[
            ['Phase', <Badge value={runner.phase} />],
            ['Scale set', <NamedLink collection="scalesets" name={runner.scaleSet} />],
            ['Server', <NamedLink collection="servers" name={runner.server} />],
            ['Image', <code>{runner.image || '—'}</code>], ['Created', <Time value={runner.createdAt} />],
            ['End reason', runner.endReason ? words(runner.endReason) : undefined],
          ]} />
          {runner.pendingReason && <p className={styles.message}>Pending: {runner.pendingReason}</p>}
          {runner.error && <p className={styles.message}>{runner.error}</p>}
        </Panel>
        <Panel title="Lifecycle timeline">
          {runner.timeline?.length ? <ol className={styles.timeline}>
            {[...runner.timeline].sort((a, b) => a.at - b.at).map((item, index) => <li key={`${item.phase}/${item.at}/${index}`}>
              <Badge value={item.phase} /><Time value={item.at} />
            </li>)}
          </ol> : <Empty title="No transitions recorded" />}
        </Panel>
      </div>
      <Panel title="GitHub Actions job">
        {runner.job ? <Facts values={[
          ['Repository', runner.job.repository], ['Workflow', runner.job.workflowRef],
          ['Job', <ExternalLink href={runner.job.runURL}>{runner.job.jobDisplayName || 'Open workflow run'}</ExternalLink>],
          ['Result', runner.job.result ? <Badge value={runner.job.result} /> : 'Not finished'],
          ['Queued', <Time value={runner.job.queuedAt} />], ['Assigned', <Time value={runner.job.runnerAssignedAt} />],
          ['Finished', <Time value={runner.job.finishedAt} />], ['Wait time', duration(runner.job.waitSeconds)], ['Run time', duration(runner.job.runSeconds)],
        ]} /> : <Empty title="No job recorded" />}
      </Panel>
      <Panel title="Console tail" subtitle="Recent guest output, displayed as plain text.">
        {runner.consoleTail ? <pre tabIndex={0} aria-label="Guest console tail" className={styles.monoBlock}>{runner.consoleTail}</pre> : <Empty title="No console output available" />}
      </Panel>
      <ObjectEvents object={`runner/${name}`} />
    </div>}</Load>
  </>
}
