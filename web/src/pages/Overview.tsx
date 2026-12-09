import { Activity, Boxes, CircleCheck, ClipboardList, Server, TriangleAlert, Workflow } from 'lucide-react'
import { Link } from 'react-router-dom'
import { useData } from '../api/client'
import type { WebOverview, WebPage, WebScaleSet } from '../api/types'
import { Chart } from '../components/Chart'
import { bytes, number } from '../components/format'
import { Capacity, Load, PageTitle, Panel, TextLink, Tile } from '../components/ui'
import { EventsPreview, runnerSeries, Stats } from './common'
import { ScaleSetTable } from './ScaleSets'
import styles from './dashboard.module.css'

function Health({ data }: { data: WebOverview }) {
  const count = data.problems?.length ?? 0
  return <section className={`${styles.health} ${data.healthy ? styles.good : styles.warn}`} aria-labelledby="fleet-health">
    <span className={styles.healthIcon} aria-hidden="true">{data.healthy ? <CircleCheck size={19} /> : <TriangleAlert size={19} />}</span>
    <div>
      <h2 id="fleet-health">{data.healthy ? 'Healthy' : `Degraded${count ? ` · ${count} ${count === 1 ? 'problem' : 'problems'}` : ''}`}</h2>
      {data.healthy ? <p>No active health problems reported.</p> : count > 0 && <ul>
        {data.problems.map((problem, index) => {
          const name = problem.object?.split('/').at(-1)
          const description = name && !problem.message.includes(name) ? `${name}: ${problem.message}` : problem.message
          return <li key={`${problem.kind}/${problem.object}/${index}`}>
            {/^(\/events|\/(servers|scalesets|runners)\/[^/\\?#]+)$/.test(problem.link)
              ? <Link to={problem.link}>{description}</Link> : description}
          </li>
        })}
      </ul>}
    </div>
  </section>
}

export function Overview() {
  const overview = useData<WebOverview>('/overview')
  const scales = useData<WebPage<WebScaleSet>>('/scalesets')
  return <>
    <PageTitle title="Fleet overview" subtitle="Cluster health, capacity, and GitHub Actions activity."
      aside={<span className={styles.live}><Activity size={15} aria-hidden="true" /> Updates every 5s while visible</span>} />
    <div className={styles.stack}>
      <Load query={overview}>{data => <>
        <Health data={data} />
        <div className={styles.tiles}>
          <Tile label="Servers ready" icon={<Server size={18} />} to="/servers"
            value={`${number(data.serversReady)} / ${number(data.serversTotal)}`} note="Ready to host runners" />
          <Tile label="Busy runners" color="teal" icon={<Workflow size={18} />} to="/runners"
            value={number(data.runners?.busy ?? 0)} note={`${number(data.runners?.idle ?? 0)} idle · ${number(data.runners?.pending ?? 0)} pending`} />
          <Tile label="Running jobs" color="violet" icon={<ClipboardList size={18} />} to="/jobs"
            value={number(data.jobsRunning)} note={`${number(data.jobsWaiting)} waiting for a runner`} />
          <Tile label="Scale sets listening" color="sky" icon={<Boxes size={18} />} to="/scalesets"
            value={number(data.scaleSetsListening)} note={`${number(data.scaleSetsTotal)} configured scale sets`} />
        </div>
        <div className={styles.wideNarrow}>
          <div className={styles.stack}>
            <Panel title="Fleet capacity" subtitle="Resources reserved by runners">
              <div className={styles.two}>
                <Capacity label="vCPUs" format={number} used={data.allocated.vcpus} total={data.capacity.vcpus} />
                <Capacity label="Memory" format={value => bytes(value * 1024 ** 2)} used={data.allocated.memoryMiB} total={data.capacity.memoryMiB} tone="good" />
              </div>
            </Panel>
            <Panel title="Runner and job activity" subtitle="Fleet samples · Last 24 hours">
              <Chart title="Runner and job activity over 24 hours" values={data.samples} series={[
                ...runnerSeries, { label: 'Assigned jobs', value: point => point.assignedJobs },
              ]} />
            </Panel>
          </div>
          <Panel title="Latest events" subtitle="Recent changes across the fleet" action={<TextLink to="/events">All events</TextLink>}>
            <EventsPreview events={data.events} />
          </Panel>
        </div>
      </>}</Load>
      <Panel title="Scale sets" subtitle="Listeners and runner demand" action={<TextLink to="/scalesets">All scale sets</TextLink>} flush>
        <Load query={scales}>{data => <ScaleSetTable rows={data.items?.slice(0, 5)} compact />}</Load>
      </Panel>
      <Stats />
    </div>
  </>
}
