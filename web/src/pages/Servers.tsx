import { useParams } from 'react-router-dom'
import { detailPath, useData, useListFilters, withQuery } from '../api/client'
import type { WebPage, WebServer, WebServerDetail, WebServerSample } from '../api/types'
import { Chart } from '../components/Chart'
import { decimal, duration, gibibytes, mebibytes, number } from '../components/format'
import {
  Badge, Capacity, DataTable, Facts, Load, PageTitle, Pagination, Panel, Select, Tags, TextLink, Time,
} from '../components/ui'
import { Breakers, NamedLink, ObjectEvents, sampleRanges, useRange } from './common'
import { RunnerTable } from './Runners'
import styles from './dashboard.module.css'

export const labelTags = (labels?: Record<string, string> | null) =>
  Object.entries(labels ?? {}).sort(([a], [b]) => a.localeCompare(b)).map(([name, value]) => `${name}=${value}`)

export function Servers() {
  const filters = useListFilters()
  const query = useData<WebPage<WebServer>>(withQuery('/servers', { before: filters.get('before') }))
  return <>
    <PageTitle title="Servers" subtitle="Host readiness, resources, and the agents that run your microVMs." />
    <Panel title="Fleet inventory" subtitle="Allocated vCPUs and memory are reservations, not instantaneous use." flush>
      <Load query={query}>{data => <>
        <DataTable label="Servers" rows={data.items} rowKey={row => row.name} empty="No servers reported" columns={[
          { title: 'Server', render: row => <NamedLink collection="servers" name={row.name} /> },
          { title: 'Status', render: row => <Badge value={row.status} /> },
          { title: 'Labels', render: row => <Tags values={labelTags(row.labels)} /> },
          { title: 'MicroVMs', render: row => number(row.usage.microVMs) },
          { title: 'vCPUs', render: row => <Capacity label="vCPUs reserved" used={row.allocated.vcpus} total={row.capacity.vcpus} format={number} compact /> },
          { title: 'Memory', render: row => <Capacity label="Memory reserved" used={row.allocated.memoryMiB} total={row.capacity.memoryMiB} format={mebibytes} compact tone="good" /> },
          { title: 'Free disk', render: row => row.usage.at ? gibibytes(row.usage.diskFreeGiB) : '—' },
          { title: 'Load (1m)', render: row => row.usage.at ? decimal(row.usage.load1) : '—' },
          { title: 'Versions', render: row => <><span>Agent {row.agentVersion || '—'}</span><small>Firecracker {row.firecracker || '—'}</small></> },
          { title: 'Last report', render: row => <Time value={row.lastReport} /> },
        ]} />
        <Pagination before={data.before} />
      </>}</Load>
    </Panel>
  </>
}

function ServerSamples({ path }: { path: string }) {
  const range = useRange('range', '24h')
  const query = useData<WebPage<WebServerSample>>(withQuery(`${path}/samples`, { range: range.value }))
  return <Panel title="Host activity" subtitle="Utilization measured by the agent"
    action={<Select label="Chart range" options={sampleRanges} {...range} />}>
    <Load query={query}>{data => !data.items?.length ? <Chart title="Host activity" values={data.items} series={[]} /> : <div className={styles.two}>
      <Chart showTitle title="CPU usage" values={data.items} series={[{ label: 'CPU used', value: row => row.cpuPercent }]} format={value => `${decimal(value)}%`} minimumMax={100} />
      <Chart showTitle color={1} title="Memory usage" values={data.items} series={[{ label: 'Memory used', value: row => row.memoryUsedMiB }]} format={mebibytes} />
      <Chart showTitle color={4} title="Free disk" values={data.items} series={[{ label: 'Disk free', value: row => row.diskFreeGiB }]} format={gibibytes} />
      <Chart showTitle color={2} title="Running microVMs" values={data.items} series={[{ label: 'MicroVMs', value: row => row.microVMs }]} />
      <Chart showTitle color={5} title="Load average" values={data.items} series={[{ label: 'Load (1m)', value: row => row.load1 }]} />
    </div>}</Load>
  </Panel>
}

export function Server() {
  const name = useParams().name ?? ''
  const path = detailPath('servers', name)
  const query = useData<WebServerDetail>(path)
  return <>
    <PageTitle title={name} subtitle="Host checks, resources, images, and runner activity."
      crumb={{ to: '/servers', text: 'Servers' }} aside={query.data && <Badge value={query.data.status} />} />
    <Load query={query}>{server => <div className={styles.stack}>
      <div className={styles.two}>
        <Panel title="Host facts"><Facts values={[
          ['Operating system', server.os || undefined], ['Kernel', server.kernel || undefined],
          ['Agent version', server.agentVersion || undefined], ['Firecracker version', server.firecracker || undefined],
          ['Logical CPUs', number(server.cpus)], ['Installed memory', mebibytes(server.memoryMiB)],
          ['Last report', <Time value={server.lastReport} />],
          ['Clock skew', server.clockSkew == null ? undefined : `${server.clockSkew < 0 ? '−' : ''}${duration(Math.abs(server.clockSkew))}`],
          ['Identity clash', server.identityClash ? <Badge value="detected" tone="bad" /> : 'None reported'],
          ['Dedicated to', <Tags values={server.dedicated} />], ['Labels', <Tags values={labelTags(server.labels)} />],
        ]} /></Panel>
        <div className={styles.stack}>
          <Panel title="Guest network"><Facts values={[
            ['DNS servers', <Tags values={server.dns} />], ['Explicitly allowed addresses', <Tags values={server.allow} />],
          ]} /></Panel>
          <Panel title="Capacity" subtitle="Resources available for runner placement">
            <div className={styles.stack}>
              <Capacity label="vCPUs" format={number} used={server.allocated.vcpus} total={server.capacity.vcpus} />
              <Capacity label="Memory" format={mebibytes} used={server.allocated.memoryMiB} total={server.capacity.memoryMiB} tone="good" />
              <Facts values={[['MicroVM limit', number(server.capacity.microVMs)], ['Parallel launches', number(server.capacity.parallelLaunches)]]} />
            </div>
          </Panel>
        </div>
      </div>
      <div className={styles.two}>
        <Panel title="Host checks" flush><DataTable label="Host checks" rows={server.checks} rowKey={check => check.name}
          empty="No checks reported" columns={[
            { title: 'Check', render: check => check.name }, { title: 'Status', render: check => <Badge value={check.ok ? 'passed' : 'failed'} /> },
            { title: 'Details', render: check => check.message || '—' },
          ]} /></Panel>
        <Panel title="Open breakers"><Breakers items={server.breakers} linkTo="scalesets" /></Panel>
      </div>
      <ServerSamples path={path} />
      <Panel title="Cached images" flush><DataTable label="Cached images" rows={server.images} rowKey={image => image.digest}
        empty="No images reported" columns={[
          { title: 'Digest', render: image => <code>{image.digest}</code> },
          { title: 'State', render: image => <Badge value={image.state} /> },
          { title: 'Disk', render: image => gibibytes(image.diskGiB) },
          { title: 'Last error', render: image => image.error || '—' },
        ]} /></Panel>
      <Panel title="Runners on this server" flush action={<TextLink to={withQuery('/runners', { server: name })}>All on this server</TextLink>}>
        <RunnerTable rows={server.runners.items} />
      </Panel>
      <ObjectEvents object={`server/${name}`} />
    </div>}</Load>
  </>
}
