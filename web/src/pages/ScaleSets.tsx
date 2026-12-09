import { useParams } from 'react-router-dom'
import { detailPath, useData, useListFilters, withQuery } from '../api/client'
import type { WebPage, WebRunner, WebScaleSet, WebScaleSetSample } from '../api/types'
import { Chart } from '../components/Chart'
import { gibibytes, mebibytes, number, words } from '../components/format'
import { Badge, DataTable, ExternalLink, Facts, Load, PageTitle, Pagination, Panel, Select, Tags, TextLink } from '../components/ui'
import { Breakers, NamedLink, ObjectEvents, runnerSeries, sampleRanges, Stats, useRange } from './common'
import { RunnerTable } from './Runners'
import { labelTags } from './Servers'
import styles from './dashboard.module.css'

function SetLink({ set }: { set: WebScaleSet }) {
  return <ExternalLink href={set.config.url}>{set.config.url || '—'}</ExternalLink>
}

export function ScaleSetTable({ rows, compact = false }: { rows?: WebScaleSet[] | null, compact?: boolean }) {
  return <DataTable label="Scale sets" rows={rows} rowKey={row => row.name} empty="No scale sets configured" columns={[
    { title: 'Scale set', render: row => <NamedLink collection="scalesets" name={row.name} /> },
    { title: 'State', render: row => <><Badge value={row.state} />
      {row.held && row.state !== 'held' && <small>Held on all eligible servers</small>}</> },
    ...(!compact ? [
      { title: 'GitHub / runner group', render: (row: WebScaleSet) => <><SetLink set={row} /><small>{row.config.runnerGroup || 'Default group'}</small></> },
      { title: 'Labels', render: (row: WebScaleSet) => <Tags values={row.config.labels} /> },
      { title: 'Min / max', render: (row: WebScaleSet) => `${number(row.config.minRunners)} / ${number(row.config.maxRunners)}` },
    ] : []),
    { title: 'Busy / idle / pending', render: row => <span className={styles.phaseCell}>
      {['busy', 'idle', 'pending'].map(phase => number(row.phases?.[phase] ?? 0)).join(' / ')}
      <small>{number(row.phases?.starting ?? 0)} starting{!compact ? ` · ${number(row.phases?.registering ?? 0)} registering · ${number(row.phases?.stopping ?? 0)} stopping` : ''}</small>
    </span> },
    { title: 'Assigned jobs', render: row => number(row.assignedJobs) },
    { title: 'Image', render: row => <div className={styles.tableImage}>{row.config.image || '—'}
      {(row.imageVersion || row.imageDigest) && <small><code>{row.imageVersion || row.imageDigest}</code></small>}</div> },
    { title: 'Breakers open', render: row => row.breakers?.length ? <Tags values={row.breakers.map(breaker => breaker.server)} /> : 'None' },
  ]} />
}

export function ScaleSets() {
  const filters = useListFilters()
  const query = useData<WebPage<WebScaleSet>>(withQuery('/scalesets', { before: filters.get('before') }))
  return <>
    <PageTitle title="Scale sets" subtitle="GitHub listeners, runner demand, and image rollouts." />
    <Panel title="Configured scale sets" flush>
      <Load query={query}>{data => <>
        <ScaleSetTable rows={data.items} />
        <Pagination before={data.before} />
      </>}</Load>
    </Panel>
  </>
}

function ScaleSetSamples({ path }: { path: string }) {
  const range = useRange('range', '24h')
  const query = useData<WebPage<WebScaleSetSample>>(withQuery(`${path}/samples`, { range: range.value }))
  return <Panel title="Runner and job activity" subtitle="Demand and phase counts as reported by the controller"
    action={<Select label="Chart range" options={sampleRanges} {...range} />}>
    <Load query={query}>{data => <Chart title="Runner and job activity" values={data.items} series={[
      ...runnerSeries, { label: 'Desired runners', value: row => row.desired }, { label: 'Assigned jobs', value: row => row.assignedJobs },
    ]} />}</Load>
  </Panel>
}

function SetRunners({ name }: { name: string }) {
  const query = useData<WebPage<WebRunner>>(withQuery('/runners', { scaleSet: name, limit: '8' }))
  return <Panel title="Recent runners" flush action={<TextLink to={withQuery('/runners', { scaleSet: name })}>All for this scale set</TextLink>}>
    <Load query={query}>{data => <RunnerTable rows={data.items} />}</Load>
  </Panel>
}

export function ScaleSet() {
  const name = useParams().name ?? ''
  const path = detailPath('scalesets', name)
  const query = useData<WebScaleSet>(path)
  return <>
    <PageTitle title={name} subtitle="Configuration, GitHub listener state, demand, and rollout."
      crumb={{ to: '/scalesets', text: 'Scale sets' }} aside={query.data && <Badge value={query.data.state} />} />
    <Load query={query}>{set => <div className={styles.stack}>
      <div className={styles.two}>
        <Panel title="Loaded configuration" subtitle="The controller reads these settings from its config file."><Facts values={[
          ['GitHub instance', set.config.github || undefined], ['GitHub URL', <SetLink set={set} />],
          ['GitHub scale set name', set.config.scaleSetName || undefined], ['Runner group', set.config.runnerGroup || 'Default group'],
          ['Runner range', `${number(set.config.minRunners)}–${number(set.config.maxRunners)}`], ['Labels', <Tags values={set.config.labels} />],
          ['Server labels', <Tags values={labelTags(set.config.serverLabels)} />], ['vCPUs per runner', number(set.config.vcpus)],
          ['Memory per runner', mebibytes(set.config.memoryMiB)], ['Disk per runner', gibibytes(set.config.diskGiB)],
          ['Idle timeout', set.config.idleTimeout || undefined], ['Maximum runner lifetime', set.config.maxRunnerLifetime || undefined],
        ]} /></Panel>
        <div className={styles.stack}>
          <Panel title="GitHub listener"><Facts values={[
            ['Listener status', <Badge value={set.listening ? 'listening' : 'not listening'} tone={set.listening ? 'good' : 'warn'} />],
            ['GitHub scale set ID', set.githubID ? String(set.githubID) : undefined],
            ['Desired runners', number(set.desired)], ['Assigned jobs', number(set.assignedJobs)],
            ['GitHub labels', <Tags values={set.labelsOnGitHub} />],
            ['Fleet hold', set.held ? <Badge value="held" /> : 'Not held'],
          ]} />
            {set.listenerError && <p className={styles.message}>Listener error: {set.listenerError}</p>}
            {set.lastError && set.lastError !== set.listenerError && <p className={styles.message}>Last error: {set.lastError}</p>}
          </Panel>
          <Panel title="Runners by phase"><Facts values={Object.entries(set.phases ?? {}).length
            ? Object.entries(set.phases).sort().map(([phase, count]) => [words(phase), number(count)])
            : [['Current runners', 'None']]} /></Panel>
        </div>
      </div>
      {set.githubStatistics && <Panel title="GitHub statistics" subtitle="Queue and runner counts reported by GitHub.">
        <Facts values={[
          ['Available jobs', number(set.githubStatistics.totalAvailableJobs)],
          ['Acquired jobs', number(set.githubStatistics.totalAcquiredJobs)],
          ['Assigned jobs', number(set.githubStatistics.totalAssignedJobs)],
          ['Running jobs', number(set.githubStatistics.totalRunningJobs)],
          ['Registered runners', number(set.githubStatistics.totalRegisteredRunners)],
          ['Busy runners', number(set.githubStatistics.totalBusyRunners)],
          ['Idle runners', number(set.githubStatistics.totalIdleRunners)],
        ]} />
      </Panel>}
      <div className={styles.two}>
        <Panel title="Image rollout"><Facts values={[
          ['Configured image', <code>{set.config.image || '—'}</code>],
          ['Active digest', <code>{set.imageDigest || '—'}</code>],
          ['Accepted reference', set.imageReference ? <code>{set.imageReference}</code> : undefined],
          ['Version', set.imageVersion || undefined],
          ['Source', set.imageSource ? <ExternalLink href={set.imageSource}>{set.imageSource}</ExternalLink> : undefined],
          ['Servers ready', `${number(set.rolloutReady)} / ${number(set.rolloutTotal)}`],
          ['Rejected digest', set.rejectedDigest ? <code>{set.rejectedDigest}</code> : undefined],
        ]} />{set.rejectedReason && <p className={styles.message}>{set.rejectedReason}</p>}</Panel>
        <Panel title="Open breakers"><Breakers items={set.breakers} linkTo="servers" /></Panel>
      </div>
      <ScaleSetSamples path={path} />
      <SetRunners name={name} />
      <Stats scaleSet={name} />
      <ObjectEvents object={`scaleset/${name}`} />
    </div>}</Load>
  </>
}
