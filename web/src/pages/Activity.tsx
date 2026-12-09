import { useData, useListFilters, withQuery } from '../api/client'
import type { WebEvent, WebJob, WebPage } from '../api/types'
import { duration, words } from '../components/format'
import { Badge, DataTable, ExternalLink, Load, PageTitle, Pagination, Panel, SearchFilter, Select, Time } from '../components/ui'
import { NamedLink, ObjectLink } from './common'
import styles from './dashboard.module.css'

function filterOptions(allLabel: string, values: string[], selected: string) {
  const items = selected && !values.includes(selected) ? [...values, selected] : values
  return [{ value: '', label: allLabel }, ...items.map(value => ({ value, label: value[0].toUpperCase() + words(value.slice(1)) }))]
}

export function Jobs() {
  const filters = useListFilters()
  const result = filters.get('result')
  const query = useData<WebPage<WebJob>>(withQuery('/jobs', {
    scaleSet: filters.get('scaleSet'), repository: filters.get('repository'), result, before: filters.get('before'),
  }))
  return <>
    <PageTitle title="Jobs" subtitle="GitHub Actions assignments, queue times, and results." />
    <div className={styles.stack}>
      <Panel title="Filter jobs"><div className={styles.filters}>
        <SearchFilter label="Scale set" value={filters.get('scaleSet')} placeholder="Scale set name" onChange={value => filters.update('scaleSet', value)} />
        <SearchFilter label="Repository" value={filters.get('repository')} placeholder="owner/repository" onChange={value => filters.update('repository', value)} />
        <Select label="Result" value={result} onChange={value => filters.update('result', value)}
          options={filterOptions('All results', ['succeeded', 'failed', 'canceled'], result)} />
      </div></Panel>
      <Panel title="Job history" subtitle="Job names link to GitHub workflow runs when a run URL is available." flush>
        <Load query={query}>{data => <>
          <DataTable label="Jobs" rows={data.items} rowKey={row => `${row.scaleSet}/${row.jobID}`} empty="No matching jobs" columns={[
            { title: 'Repository', render: row => <>{row.repository || '—'}<small><NamedLink collection="scalesets" name={row.scaleSet} /></small></> },
            { title: 'Workflow / job', render: row => <div className={styles.tableImage}>
              <ExternalLink href={row.runURL}>{row.jobDisplayName || 'Workflow run'}</ExternalLink><small>{row.workflowRef || row.eventName}</small>
            </div> },
            { title: 'Result', render: row => <Badge value={row.result || (row.finishedAt ? 'finished' : row.runnerAssignedAt ? 'running' : 'queued')} /> },
            { title: 'Waited', render: row => duration(row.waitSeconds) },
            { title: 'Ran', render: row => duration(row.runSeconds) },
            { title: 'Runner', render: row => <NamedLink collection="runners" name={row.runner} /> },
            { title: 'Server', render: row => <NamedLink collection="servers" name={row.server} /> },
          ]} />
          <Pagination before={data.before} />
        </>}</Load>
      </Panel>
    </div>
  </>
}

export function Events() {
  const filters = useListFilters()
  const severity = filters.get('severity')
  const query = useData<WebPage<WebEvent>>(withQuery('/events', {
    severity, kind: filters.get('kind'), object: filters.get('object'), before: filters.get('before'),
  }))
  return <>
    <PageTitle title="Events" subtitle="A live record of controller, server, scale set, and runner activity." />
    <div className={styles.stack}>
      <Panel title="Filter events"><div className={styles.filters}>
        <Select label="Severity" value={severity} onChange={value => filters.update('severity', value)}
          options={filterOptions('All severities', ['info', 'warning', 'error'], severity)} />
        <SearchFilter label="Kind" value={filters.get('kind')} placeholder="Event kind" onChange={value => filters.update('kind', value)} />
        <SearchFilter label="Object" value={filters.get('object')} placeholder="server/name" onChange={value => filters.update('object', value)} />
      </div></Panel>
      <Panel title="Event log" subtitle="Newest first" flush>
        <Load query={query}>{data => <>
          <DataTable label="Events" rows={data.items} rowKey={row => row.id} empty="No matching events" columns={[
            { title: 'Time', render: row => <Time value={row.at} /> },
            { title: 'Severity', render: row => <Badge value={row.severity} /> },
            { title: 'Kind', render: row => words(row.kind) || '—' },
            { title: 'Object', render: row => <ObjectLink object={row.object} /> },
            { title: 'Message', render: row => <div className={styles.tableImage}>
              {row.message || words(row.reason) || '—'}{row.message && row.reason && <small>{words(row.reason)}</small>}
            </div> },
          ]} />
          <Pagination before={data.before} />
        </>}</Load>
      </Panel>
    </div>
  </>
}
