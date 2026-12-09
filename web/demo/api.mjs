import { createServer } from 'node:http'
import { readFile } from 'node:fs/promises'

// Synthetic data for local previews; this server is not bundled with the UI.
const now = Date.UTC(2026, 11, 8, 18, 45)
const minute = 60_000
const capacity = (vcpus, memoryMiB, diskGiB, microVMs, parallelLaunches = 4) =>
  ({ vcpus, memoryMiB, diskGiB, microVMs, parallelLaunches })
const digest = 'sha256:' + '7b2a316ef05cd9ab'.repeat(4)
const image = 'ghcr.io/example/ubuntu-24.04:stable'
const labels = { region: 'eu-central', architecture: 'amd64' }
const breaker = {
  server: 'fsn-03', scaleSet: 'linux-x64', since: now - 7 * minute, waitSeconds: 120,
  lastFailure: 'Guest readiness check timed out', trial: '',
}
const makeSet = (name, state, busy, idle, pending, minRunners, maxRunners) => ({
  name, state, listening: state === 'listening', listenerError: state === 'backing off' ? 'GitHub returned a temporary error' : '',
  lastError: '', githubID: 101 + minRunners, labelsOnGitHub: [name],
  config: {
    github: 'public', scaleSetName: name, url: 'https://github.com/example', runnerGroup: 'Build fleet', labels: [name, 'self-hosted'],
    minRunners, maxRunners, serverLabels: labels, image, vcpus: 4, memoryMiB: 8192, diskGiB: 48, idleTimeout: '10m', maxRunnerLifetime: '1h',
  },
  desired: busy + idle + pending, assignedJobs: busy + pending, phases: { busy, idle, pending, starting: 2 },
  imageDigest: digest, imageSource: 'https://github.com/example/runner-images',
  imageReference: `ghcr.io/example/ubuntu-24.04@${digest}`, imageVersion: '2026.12.1', rejectedDigest: '', rejectedReason: '',
  githubStatistics: {
    totalAvailableJobs: pending, totalAcquiredJobs: busy, totalAssignedJobs: busy + pending, totalRunningJobs: busy,
    totalRegisteredRunners: busy + idle, totalBusyRunners: busy, totalIdleRunners: idle,
  },
  rolloutReady: 3, rolloutTotal: 4, breakers: name === 'linux-x64' ? [breaker] : [], held: false,
})
const scalesets = [
  makeSet('linux-x64', 'listening', 24, 4, 1, 3, 48),
  makeSet('release-builds', 'listening', 9, 4, 0, 2, 24),
  makeSet('large-builds', 'backing off', 5, 1, 2, 1, 16),
]
const servers = ['fsn-01', 'fsn-02', 'fsn-03', 'fsn-04'].map((name, index) => ({
  name, status: index === 2 ? 'not ready' : 'ready', ready: index !== 2, labels, dedicated: [],
  capacity: capacity(64, 131072, 900, 32), allocated: capacity(24 + 5 * index, 49152 + 8192 * index, 280, 8 + 2 * index),
  usage: { at: now, cpuPercent: 55 - index * 7, memoryUsedMiB: 60248 + index * 1850, diskFreeGiB: 475 - index * 61, load1: 13.5 - index, microVMs: 10 + index },
  agentVersion: '0.6.0', firecracker: '1.15.0', lastReport: now - (index === 2 ? 240_000 : 2300 * index),
  clockSkew: index === 2 ? 2.4 : null, identityClash: false, breakers: index === 2 ? [breaker] : [],
}))
const runners = [
  { name: 'fc-6d22b', scaleSet: 'linux-x64', server: 'fsn-01', phase: 'busy', image: digest, createdAt: now - 7 * minute, endReason: '' },
  { name: 'fc-b13ad', scaleSet: 'release-builds', server: 'fsn-02', phase: 'idle', image: digest, createdAt: now - 9 * minute, endReason: '' },
  { name: 'fc-4e51a', scaleSet: 'large-builds', server: '', phase: 'pending', image: digest, createdAt: now - 12 * minute, endReason: '' },
  { name: 'fc-1af2c', scaleSet: 'linux-x64', server: 'fsn-03', phase: 'terminated', image: digest, createdAt: now - 14 * minute, endReason: 'boot failed' },
]
const jobs = runners.filter(row => row.server).map((row, index) => ({
  scaleSet: row.scaleSet, jobID: String(201 + index), repository: 'example/flight-control',
  workflowRef: '.github/workflows/build.yml', jobDisplayName: ['Build and test', 'Publish artifacts', 'Integration tests'][index],
  eventName: 'push', runURL: `https://github.com/example/flight-control/actions/runs/${95001 + index}`,
  runner: row.name, server: row.server, result: ['', 'succeeded', 'failed'][index], queuedAt: row.createdAt - 50_000,
  runnerAssignedAt: row.createdAt + 4000, finishedAt: index ? row.createdAt + 3 * minute : null,
  waitSeconds: 54, runSeconds: index ? 176 : null,
}))
const events = [
  ['warning', 'server readiness', 'server/fsn-03', 'Health check failed', 'Host readiness probe failed. New runners will not be placed here.'],
  ['error', 'runner ended', 'runner/fc-1af2c', 'Boot failed', 'Guest readiness check timed out.'],
  ['info', 'image rollout', 'scaleset/linux-x64', '', 'Image 2026.12.1 is ready on 3 of 4 servers.'],
  ['warning', 'listener restart', 'scaleset/large-builds', 'Backing off', 'GitHub listener will reconnect after a temporary error.'],
  ['info', 'server joined', 'server/fsn-04', '', 'Server joined with 64 vCPUs and 128 GiB of memory.'],
  ['info', 'config reloaded', 'controller', '', 'Controller configuration reloaded.'],
].map(([severity, kind, object, reason, message], index) => ({ id: String(index + 1), at: now - (index + 1) * 3 * minute, severity, kind, object, reason, message }))

function samples(range, makeSample) {
  const hours = { '1h': 1, '6h': 6, '24h': 24, '7d': 168, '30d': 720 }[range] ?? 24
  return { items: Array.from({ length: 49 }, (_, index) => {
    const at = now - (48 - index) * hours * 60 * minute / 48
    return makeSample(at, index)
  }) }
}

function demand(at, index, ratio = 1) {
  const busy = Math.round((33 + 9 * Math.sin(index / 4.5) + 4 * Math.cos(index * 1.65)) * ratio)
  const idle = Math.round((9 + 4 * Math.sin(index / 5.6 + 1.8)) * ratio)
  const pending = Math.round((1 + Math.max(0, 4 * Math.cos(index / 3.1))) * ratio)
  return { at, desired: busy + idle + pending, pending, starting: Math.round((3 + 2 * Math.cos(index / 6)) * ratio), idle, busy, assignedJobs: busy + pending }
}

function send(response, status, data) {
  response.writeHead(status, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' })
  response.end(data === undefined ? undefined : JSON.stringify(data))
}

function list(url, rows, filters) {
  const matches = rows.filter(row => filters.every(key => !url.searchParams.get(key) || row[key] === url.searchParams.get(key)))
  const start = Math.max(Number(url.searchParams.get('before')) || 0, 0)
  const limit = Math.min(Math.max(Number(url.searchParams.get('limit')) || 4, 1), 50)
  return { items: matches.slice(start, start + limit), before: start + limit < matches.length ? String(start + limit) : undefined }
}

async function api(request, response, url) {
  const [, , , collection, slug, subpath] = url.pathname.split('/')
  const name = slug && decodeURIComponent(slug)
  if (collection === 'session') {
    if (request.method === 'DELETE') {
      response.setHeader('Set-Cookie', 'fc_demo=; Path=/; HttpOnly; SameSite=Strict; Max-Age=0')
      return send(response, 204)
    }
    if (request.method === 'POST') {
      let body = ''
      for await (const chunk of request) {
        body += chunk
        if (body.length > 1024) return send(response, 400)
      }
      if (JSON.parse(body).password !== 'demo') return send(response, 401)
      response.setHeader('Set-Cookie', 'fc_demo=1; Path=/; HttpOnly; SameSite=Strict')
      return send(response, 204)
    }
  }
  if (!request.headers.cookie?.split(';').some(cookie => cookie.trim() === 'fc_demo=1')) return send(response, 401)
  if (request.method !== 'GET') return send(response, 405)
  const range = url.searchParams.get('range')
  if (collection === 'overview') {
    return send(response, 200, {
      healthy: false, serversReady: 3, serversTotal: servers.length, scaleSetsListening: 2, scaleSetsTotal: scalesets.length,
      runners: { busy: 38, idle: 9, pending: 3, starting: 6 }, jobsRunning: 38, jobsWaiting: 3,
      capacity: capacity(256, 524288, 3600, 128), allocated: capacity(126, 245760, 1120, 44),
      samples: samples('24h', (at, index) => index === 48 ? {
        at, desired: 50, pending: 3, starting: 6, idle: 9, busy: 38, assignedJobs: 41,
      } : demand(at, index)).items, events,
      problems: [
        { kind: 'server', object: 'server/fsn-03', message: 'fsn-03 isn’t ready', link: '/servers/fsn-03' },
        { kind: 'scaleset', object: 'scaleset/large-builds', message: 'The large-builds listener is backing off', link: '/scalesets/large-builds' },
      ],
    })
  }
  if (collection === 'stats') return send(response, 200, {
    waiting: { p50: 18, p95: 92 }, run: { p50: 176, p95: 449 }, boot: { p50: 4.5, p95: 14.7 },
    results: { succeeded: 274, failed: 9, canceled: 3 }, ends: { completed: 274, 'boot failed': 2, lifetime: 4 },
    busyShare: .77, vcpuUse: .49, memoryUse: .47, from: now - 7 * 24 * 60 * minute, to: now,
  })
  if (collection === 'servers') {
    if (!name) return send(response, 200, list(url, servers, []))
    const server = servers.find(item => item.name === name)
    if (server && subpath === 'samples') return send(response, 200, samples(range, (at, index) => ({
      ...server.usage, at, cpuPercent: Math.round(48 + 18 * Math.sin(index / 5) + 8 * Math.cos(index * 1.8)),
      memoryUsedMiB: Math.round(60100 + 11500 * Math.sin(index / 7)), diskFreeGiB: 600 - 3 * index,
      load1: 10 + 4 * Math.sin(index / 4), microVMs: Math.round(12 + 5 * Math.sin(index / 6)),
    })))
    if (server) return send(response, 200, {
      ...server, os: 'Ubuntu 24.04 LTS', kernel: '6.8.0', cpus: 72, memoryMiB: 135168,
      dns: ['1.1.1.1', '9.9.9.9'], allow: [],
      checks: [{ name: 'KVM', ok: true, message: 'Hardware virtualization available' }, { name: 'Guest networking', ok: server.ready, message: server.ready ? '' : 'Connectivity probe timed out' }],
      images: [{ digest, diskGiB: 15, state: 'ready', error: '' }],
      runners: { items: runners.filter(item => item.server === name) },
    })
  }
  if (collection === 'scalesets') {
    if (!name) return send(response, 200, list(url, scalesets, []))
    const set = scalesets.find(item => item.name === name)
    if (set && subpath === 'samples') return send(response, 200, samples(range, (at, index) => demand(at, index, set.assignedJobs / 41)))
    if (set) return send(response, 200, set)
  }
  if (collection === 'runners') {
    if (!name) return send(response, 200, list(url, runners, ['scaleSet', 'server', 'phase']))
    const runner = runners.find(item => item.name === name)
    if (runner) {
      const phases = ['pending', 'registering', 'starting', 'idle', 'busy']
      const timeline = (runner.phase === 'terminated' ? [...phases.slice(0, 3), 'stopping', 'terminated'] : phases.slice(0, phases.indexOf(runner.phase) + 1))
        .map((phase, index) => ({ phase, at: runner.createdAt + index * 1250 }))
      return send(response, 200, {
        ...runner, timeline, job: jobs.find(job => job.runner === name),
        pendingReason: runner.phase === 'pending' ? 'No ready server meets the requested capacity' : '',
        error: runner.phase === 'terminated' ? 'Guest readiness check timed out' : '',
        consoleTail: runner.phase === 'terminated' ? '[    0.000000] Linux booting\n[    1.125563] Network link detected\n[    5.024124] Waiting for runner init\n' : '',
      })
    }
  }
  if (collection === 'events') return send(response, 200, list(url, events, ['severity', 'kind', 'object']))
  if (collection === 'jobs') return send(response, 200, list(url, jobs, ['scaleSet', 'repository', 'result']))
  return send(response, 404)
}

const contentTypes = { js: 'text/javascript', css: 'text/css', html: 'text/html' }
const port = Number(process.env.DEMO_PORT || 8080)
createServer(async (request, response) => {
  try {
    const url = new URL(request.url, 'http://127.0.0.1')
    if (url.pathname.startsWith('/api/v1/')) return await api(request, response, url)
    const asset = /^\/assets\/([A-Za-z0-9_.-]+\.(js|css))$/.exec(url.pathname)
    const file = asset ? `assets/${asset[1]}` : 'index.html'
    const content = await readFile(new URL(`../dist/${file}`, import.meta.url))
    response.writeHead(200, {
      'Content-Type': contentTypes[asset?.[2] ?? 'html'],
      'Content-Security-Policy': "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'",
      'X-Content-Type-Options': 'nosniff',
      'Referrer-Policy': 'no-referrer',
    })
    response.end(content)
  } catch (error) {
    if (response.headersSent) return response.end()
    if (error.code === 'ENOENT') {
      response.writeHead(404, { 'Content-Type': 'text/plain' })
      return response.end('Run npm run build to preview the built app here, or npm run dev for Vite.\n')
    }
    send(response, 400)
  }
}).listen(port, '127.0.0.1', () => {
  console.log(`Synthetic fleet available at http://127.0.0.1:${port} with password "demo".`)
})
