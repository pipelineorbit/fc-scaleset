# Web UI and metrics

The controller can serve a web UI, a read-only JSON API and Prometheus
metrics on a listener of their own, behind a single password. The UI is a
React app built with Vite and compiled into the binary; Chi serves it and the
API. It shows the cluster's health, the servers, scale sets, runners and jobs,
and charts from samples the controller keeps. It doesn't change anything: the
config file defines scale sets, and `fc-scaleset ctl` runs operations.

![The overview page](../diagrams/web-ui.svg)

## Turning it on

The `web` section of the [config file](02-controller.md#the-config-file) turns
it on. Without it, there's no listener, no UI and no `/metrics`.

```yaml
web:
  listen: "127.0.0.1:8080"
  passwordFile: /etc/fc-scaleset/ui-password
  metricsTokenFile: /etc/fc-scaleset/metrics-token   # optional
  trustedProxies: [127.0.0.1]   # a reverse proxy on the same host
  certFile: ""
  keyFile: ""
```

- It's a separate listener from the agent API, so agents can reach their port
  while the UI stays on a private address. The default is loopback: reach it
  with `ssh -L 8080:127.0.0.1:8080`, a VPN, or a reverse proxy.
- On any address other than loopback it needs `certFile` and `keyFile`,
  because a password crosses it. A reverse proxy that terminates TLS can talk
  to a loopback listener instead.
- Behind a reverse proxy, list it in `trustedProxies`. The controller then
  takes the client's address and scheme from the proxy's `X-Forwarded-For` and
  `X-Forwarded-Proto`, and from nobody else's, so rate limits apply per
  client rather than to the proxy, and nobody can claim another address by
  sending those headers directly.
- A reload re-reads the password, metrics token and certificate files, so a
  renewed certificate or a new password takes effect without a restart.

## Signing in

There's one password, stored as a bcrypt hash:

```sh
fc-scaleset controller hash-password
sudo systemctl reload fc-scaleset-controller
```

Write the printed hash to `passwordFile`, mode `0600`, owned by the
controller's user. The command reads the password twice without echoing it.
For setup, see [the operator guide](../guide/web-ui.md).

- `POST /api/v1/session` with the password creates a session: 32 random bytes
  in an `HttpOnly`, `SameSite=Strict` cookie. The cookie is `Secure` whenever
  the browser uses HTTPS, which includes HTTPS to a trusted proxy in front of
  a loopback listener; only a browser on the controller's own host, talking
  HTTP to loopback, gets one without it. The database keeps only a hash of
  the session, so sessions survive restarts. Sessions end after 12 hours
  unused, or 7 days.
- Each session records which password hash it was made with. Changing the
  password ends every session.
- Rate limits come before the password is checked, because checking a bcrypt
  hash takes real CPU time. Five wrong passwords from one client in five
  minutes get `429` for the rest of those five minutes. At most two password
  checks run at once, the table of clients is bounded, and passwords over 72
  bytes (bcrypt's limit) are refused outright. A flood of wrong passwords can
  slow logins down, but can't starve the controller.
- `/metrics` also accepts `Authorization: Bearer <token>` with the token in
  `metricsTokenFile`, compared in constant time, because Prometheus can't sign
  in. The token works on `/metrics` only. `/healthz` and `/readyz` need
  nothing.
- Responses carry a strict Content Security Policy (`default-src 'self'`, no
  framing), `nosniff` and `no-referrer`. The API only accepts JSON, and with
  `SameSite=Strict` cookies another site can't make requests as you.

## JSON API

The UI uses it, and so can scripts with a session cookie. Lists are paged with
`limit` (1–200, default 50) and a `before` cursor. A list returns `items` and,
when there is more, an opaque `before` to send with the same filters. API
timestamps are Unix milliseconds and elapsed durations are seconds.

| Request | Returns |
|---|---|
| `GET /api/v1/overview` | Health and its problems, counts, fleet capacity, latest events |
| `GET /api/v1/servers` | Every server: status, labels, capacity and use, versions, last report |
| `GET /api/v1/servers/{name}` | Facts, checks, images, runners on it |
| `GET /api/v1/servers/{name}/samples?range=24h` | CPU, memory, disk, load and microVMs over time |
| `GET /api/v1/scalesets` | Every scale set: state, counts by phase, assigned jobs, image, breakers open (by server) and whether they hold it everywhere |
| `GET /api/v1/scalesets/{name}` | Its config as loaded (no secrets), GitHub statistics, listener state and last error, image rollout |
| `GET /api/v1/scalesets/{name}/samples?range=24h` | Desired, pending, starting, idle and busy runners, and assigned jobs, over time |
| `GET /api/v1/runners?scaleSet=&server=&phase=` | Runners |
| `GET /api/v1/runners/{name}` | Its timeline, server, image, job, end reason and console tail |
| `GET /api/v1/jobs?scaleSet=&repository=&result=` | Jobs |
| `GET /api/v1/stats?scaleSet=&range=7d` | The stats below |
| `GET /api/v1/events?severity=&kind=&object=` | Events |
| `POST`, `DELETE /api/v1/session` | Sign in, sign out |

The TypeScript types the app uses are generated from the Go response types
(with [tygo](https://github.com/gzuidhof/tygo)) by running
`go generate ./internal/controller/webtypes`.

Sample and statistics ranges are `1h`, `6h`, `24h`, `7d` and `30d`, limited
by the data retained. The controller samples once a minute while the web
listener is enabled. A chart keeps the latest point in each 10-minute
bucket for `7d` and each 30-minute bucket for `30d`.

## The app

```text
web/
  package.json           React, React Router, TanStack Query, Recharts; Vite, TypeScript, Vitest
  vite.config.ts         dev server on :5173, proxying /api to the controller
  src/
    api/                 generated types and fetch helpers
    pages/               Overview, Servers, Server, ScaleSets, ScaleSet, Runners, Runner, Jobs, Events, Login
    components/          tables, capacity bars, charts, status badges
  embed.go               //go:build ui   - embeds dist/
  noembed.go             //go:build !ui  - a page saying the UI isn't built in
```

- TanStack Query fetches each page's data and refetches it every 5 seconds
  while the tab is visible, so pages stay current without a push channel.
  Stats are the exception: they're refetched every minute.
- The API's reads go through the database's read-only connections, so a busy
  UI can't hold up agents' reports ([Storage](05-storage.md#sqlite)).
- Console tails and every other text that comes from a guest or from GitHub is
  rendered as plain text, never as HTML or terminal colors.
- Plain CSS modules and a few CSS variables, with light and dark themes; no
  component library.
- `go build` without Node gives a controller without the UI. Release builds
  run `npm ci && npm run build` in `web/`, then
  `CGO_ENABLED=0 go build -trimpath -tags ui -o bin/fc-scaleset .`, so the app
  is inside the one binary. Chi serves the hashed assets with long caching,
  and `index.html` for any other path, so links into the app work.

## Pages

| Page | Shows |
|---|---|
| Overview | A health banner ("Healthy", or the problems, each linking to where it is); servers ready of total; runners busy, idle and pending; jobs running and waiting; the fleet's vCPUs and memory, used and free; runners and jobs over the last 24 hours; the latest events |
| Servers | A table: status (ready, not ready, lost, cordoned, draining), labels, microVMs, vCPU and memory bars, free disk, load, agent and Firecracker versions, last report |
| Server | Facts and checks, its guests' DNS servers and allowed addresses, images and their state, the runners on it, charts of CPU, memory, disk and microVMs, its events |
| Scale sets | A table: GitHub URL and runner group, labels, state (listening, backing off, held, paused, draining), min and max, runners by phase, assigned jobs, image, breakers open |
| Scale set | Config as loaded, the listener's state and last error, GitHub's statistics, image digest with its version and source, rollout (servers ready of total), runners, job stats, charts, events |
| Runners, runner | Filterable list; one runner's timeline from `pending` to `terminated`, its server and job, and the console tail if it failed |
| Jobs | Repository, workflow, job, result, waited, ran, runner and server, with filters; each links to its workflow run on the GitHub it ran on (github.com, GHE.com or GHES) |
| Events | Everything above, newest first, filterable by severity and object |

### Health

The overview is **Healthy** when nothing below applies, and otherwise lists
each problem:

- A server is not ready or lost, has a failing check, low disk, an open
  breaker, an image that won't pull, a clock more than 5 seconds off, or a
  second machine using its identity.
- A scale set's listener isn't running (with the error), a breaker of its
  is open on a server, its breakers hold it everywhere, or a new digest of
  its image was rejected (with the reason).
- A runner has been `pending` for more than 5 minutes (with the reason it
  can't be placed).
- The last config reload failed.
- A certificate the controller serves expires within 30 days.

## Stats

From the `jobs` and `runners` tables, over a chosen range, per scale set or
overall:

| Stat | Is |
|---|---|
| Waiting time | From the job being queued to a runner getting it (`queueTime` to `runnerAssignTime` in GitHub's job messages), p50 and p95 |
| Run time | From a runner getting the job to its end, p50 and p95 |
| Results | Jobs by result: succeeded, failed, canceled |
| Boot time | From placing a runner to its runner listening, p50 and p95 |
| Ends | Runners by end reason: completed, early exit, boot failed, refused, lifetime, lost |
| Busy share | Busy runners over all running ones, from the samples |
| Fleet use | vCPUs and memory used over what servers offer, from the samples |

Percentiles use nearest rank and are computed in Go. The controller works
the stats out at most once a minute for each scale set and range, and serves
them from memory in between, so viewers don't add database work. A request
can return `503` when the statistics cache is full, two statistics
calculations are already running, or a range has more than 250,000 timing
observations of one kind. Try again or choose a shorter range.

When a message has no runner request ID, the controller uses its job ID
instead. Messages without either ID still drive runner state but don't enter
the history. Missing timestamps don't contribute to duration percentiles.

## Prometheus

`GET /metrics` on the web listener. Agents have no open port, so the
controller exports what they report too.

| Metric | Labels |
|---|---|
| `fcs_scale_set_desired_runners`, `fcs_scale_set_assigned_jobs` | `scale_set` |
| `fcs_runners` | `scale_set`, `phase` |
| `fcs_scale_set_listener_up`, `fcs_scale_set_held` (its breakers hold it everywhere), `fcs_scale_set_image_rejected` (its tag's newest digest failed the image check) | `scale_set` |
| `fcs_jobs_completed_total` | `scale_set`, `result` |
| `fcs_job_wait_seconds`, `fcs_job_run_seconds`, `fcs_runner_boot_seconds` (histograms) | `scale_set` |
| `fcs_runner_ends_total` | `scale_set`, `reason` |
| `fcs_server_ready`, `fcs_server_breaker_open`, `fcs_server_report_age_seconds` | `server` |
| `fcs_server_vcpus`, `fcs_server_memory_bytes` | `server`, `kind` (`allocatable`, `allocated`) |
| `fcs_server_cpu_usage_ratio`, `fcs_server_memory_used_bytes`, `fcs_server_disk_free_bytes`, `fcs_server_microvms` | `server` |
| `fcs_server_launches_waiting`, `fcs_server_clock_skew_seconds` | `server` |
| `fcs_github_requests_total` | `scale_set`, `call`, `outcome` |
| `fcs_unknown_registrations` | `scale_set` |
| `fcs_certificate_expiry_timestamp_seconds` | `certificate` (`ca`, `agents`, `web`) |
| `fcs_config_reload_success`, `fcs_config_reload_timestamp_seconds` | |

Plus the Go runtime and process metrics.
Event counters and histograms start over on controller restart; they do
not depend on retained job or runner history.

Worth alerting on: a server not ready for 5 minutes (`fcs_server_ready`), a
listener down for 10 minutes (`fcs_scale_set_listener_up`), a scale set held
everywhere (`fcs_scale_set_held`), a new build that doesn't roll out
(`fcs_scale_set_image_rejected`), a certificate within 14 days of expiring,
and a failed config reload. The backup timer is a systemd unit, so a failed
backup shows wherever you watch failed units.

## Health checks

| Endpoint | On | Answers `200` when |
|---|---|---|
| `/healthz` | Both listeners | The process is up. |
| `/readyz` | Both listeners | The database answers and a config is loaded. For a load balancer in front of the agent port. |
