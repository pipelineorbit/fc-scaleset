# Controller

The controller is one process that reads a config file, runs a goroutine per
scale set that talks to GitHub, places runners on servers, and serves the
agents. It never runs a microVM, needs no root and no KVM. Everything it
knows is in its SQLite database, or can be rebuilt from GitHub and agent
reports.

![Goroutines inside the controller](../diagrams/controller.svg)

## Inside the controller

| Part | Does |
|---|---|
| Supervisor | Loads the config file. Starts, stops and updates scale set workers, and reloads on `SIGHUP`. |
| Scale set worker | One per scale set: a *listener* goroutine (`listener.Run` from [actions/scaleset](https://github.com/actions/scaleset), with a `Scaler` that writes to the database) and a *reconcile* goroutine that registers, removes and scales runners. Only these two talk to GitHub for that scale set. |
| Scheduler | One goroutine that places pending runners on servers. |
| Fleet | Handles agent requests (join, connect, watch, status), tracks each server's lease, and turns agent reports into runner changes. |
| Breakers | In memory: which servers, and which scale sets on which servers, are backing off after failures ([Failures and breakers](#failures-and-breakers)). |
| Notifier | In-memory wake-ups: "server X has changes" for long polls, "scale set Y has work" for workers, "something to place" for the scheduler. A lost wake-up only delays work until the next tick. |
| JIT cache | Runner name to JIT config, in memory only. A config is dropped as soon as its runner leaves `starting`, whatever the reason, and after 10 minutes at the latest. |
| Store | The SQLite database ([Storage](05-storage.md)). |
| Web | The UI, JSON API and `/metrics`, if configured ([Web UI](06-web-ui.md)). |
| Admin socket | `fc-scaleset ctl` commands ([Operator commands](#operator-commands)). |
| Background | Image resolver, a metrics sampler every minute, and a garbage collector every hour. |

Every loop is level-triggered: it reads the current state, decides, and acts.
Wake-ups make it act sooner, and a tick makes sure it acts at all.

## The config file

`/etc/fc-scaleset/controller.yaml`. It holds paths to secrets, never secrets,
so it can live in version control.

```yaml
agents:                       # the agent API; always HTTPS
  listen: ":8443"
  url: https://ctl.example.com:8443   # what agents dial; written into join tokens
  certFile: ""                # empty: the controller makes its own CA and certificate
  keyFile: ""

web:                          # optional: leave it out to turn the UI, JSON API and /metrics off
  listen: "127.0.0.1:8080"    # the default
  passwordFile: /etc/fc-scaleset/ui-password   # a bcrypt hash; see `fc-scaleset controller hash-password`
  metricsTokenFile: ""        # optional bearer token for Prometheus
  trustedProxies: []          # reverse proxies whose X-Forwarded-For and -Proto are believed
  certFile: ""                # required unless listen is a loopback address
  keyFile: ""

stateDir: /var/lib/fc-scaleset-controller      # SQLite database (the CA is in it), lock, backups

firecracker:
  version: 1.18.0             # agents install this release and boot new microVMs with it

scheduling:
  strategy: spread            # spread: most free memory first; pack: fill servers in turn

serverLostAfter: 5m           # not ready this long: replace the server's runners elsewhere

retention:                    # how long history is kept
  runners: 30d
  consoleTails: 7d
  jobs: 30d
  events: 14d
  samples: 14d

github:                       # credentials, referenced by name; each entry serves one GitHub
  - name: acme
    app:
      clientID: Iv23xxxxxxxxxxxxxxxx
      installationID: 12345678
      privateKeyFile: /etc/fc-scaleset/acme.pem
  - name: enterprise
    tokenFile: /etc/fc-scaleset/enterprise.token   # a personal access token; an enterprise scale set needs a classic one
  - name: ghes                # a GitHub Enterprise Server: its scale sets' URLs are on its host
    tokenFile: /etc/fc-scaleset/ghes.token
    caFile: /etc/fc-scaleset/ghes-ca.pem   # only if its certificate comes from a private CA

defaults:                     # for every scale set that doesn't set them
  image: ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest
  vcpus: 2
  memoryMiB: 8192
  diskGiB: 40
  idleTimeout: 10m
  maxRunnerLifetime: 6h

scaleSets:
  - name: firecracker         # unique here; also the name on GitHub unless scaleSetName says otherwise
    url: https://github.com/acme   # or on GHE.com or a GitHub Enterprise Server
    github: acme
    runnerGroup: firecracker
    maxRunners: 20
    vcpus: 4
    memoryMiB: 16384
    diskGiB: 75

  - name: fc-ubuntu-26-04
    url: https://github.com/acme/app
    github: acme
    labels: [fc-ubuntu-26-04, firecracker]
    image: ghcr.io/pipelineorbit/fc-runner-images/ubuntu-26.04:latest
    minRunners: 1
    maxRunners: 4
    serverLabels: {pool: large}   # only servers with this label (set by their join token)
```

The scale set fields replace the legacy flags (see
[Migration](11-migration-and-plan.md#migrating-from-the-single-service)), plus
`github` and `serverLabels`. Durations accept `s`, `m`, `h` and `d`. A scale
set's `url` is an organization, a repository or `enterprises/<name>`, as
actions/scaleset accepts, and is kept normalized (lowercase host, no default
port, `www.github.com` as `github.com`, no trailing slash), so the same GitHub
is always written the same way. It decides which GitHub the scale set is on,
github.com, GHE.com or a GitHub Enterprise Server, and `image` can name any image that meets the runner
contract ([GHE.com and GHES](10-github-enterprise.md),
[Runner images](09-runner-images.md)).

Rules:

- Unknown keys are errors, so a misspelled key fails at start.
  The whole file is validated before anything starts:
  credentials files readable, URLs, sizes, names unique, no two entries for the
  same scale set on GitHub, `minRunners <= maxRunners`, and a
  `firecracker.version` this build knows the SHA-256 of: the release
  `versions.env` pins, or the one before it
  ([Agent](03-agent.md#firecracker)).
- Every scale set that names a `github` entry is on the same GitHub (scheme
  and host), since credentials only work on the GitHub that issued them. An
  entry's `caFile` holds PEM certificates and nothing else, 16 KiB at most,
  so it fits in a guest's metadata next to the JIT config, within
  Firecracker's 50 KiB.
- A scale set's shape (vCPUs, memory, disk) must fit at least one server's
  capacity, or it's flagged in the UI as unschedulable. That isn't a config
  error, because servers come and go.
- `systemctl reload` sends `SIGHUP`. The controller validates the new file and,
  if anything is wrong, keeps running the old config and reports why in the
  log, the UI and `ctl status`. It never applies part of a file.
- At start, the controller checks the file against the scale sets in its
  database by the same rules as a reload (below), so stopping it, editing the
  file and starting it again can't get around them. A change a reload would
  reject fails the start, with the reason.

What a reload changes:

| Change | Applied |
|---|---|
| Scale set added | Its worker starts. |
| Scale set removed | Its worker drains it: it stops listening, cancels pending runners, removes idle ones (through GitHub first, as always) and lets busy ones finish. Its row stays until it's drained, which means no runner with a microVM or a known registration is left, and its name can't be reused until then. The scale set stays on GitHub until `ctl scaleset delete`. |
| `minRunners`, `maxRunners`, `idleTimeout`, `maxRunnerLifetime` | At once. `maxRunners` also goes to the listener (`SetMaxRunners`). A shorter lifetime brings existing runners' stop times forward, measured from registration. Stop times never move later; a longer or zero limit only changes new runners. |
| `image`, `vcpus`, `memoryMiB`, `diskGiB`, `bootArgs`, `serverLabels` | For new runners. Running ones finish as they are. Pending ones of another shape are cancelled (`reconfigured`) and made again, since none has started, and no server may prepare the image at their old disk size. |
| `labels` | GitHub keeps the labels a scale set was created with. A warning lists both sets; delete and recreate the scale set to change them. |
| `url`, `github`, `runnerGroup`, `scaleSetName` | Rejected while the scale set has runners, because cleaning them up needs the old identity. Remove it, wait for it to drain (`ctl scalesets` shows when), then add it back, or add the new one under another name. |
| A `github` entry removed | Rejected while a configured scale set uses it, or a removed one still has runners to drain. Keep the entry until those runners are gone, or use `ctl scaleset forget` before removing it when the credentials no longer work anyway. Retained identities, even drained ones, keep an entry bound to one GitHub host; use a different entry for a different host until those rows are deleted or forgotten. |
| A `github` entry's credentials or `caFile`, or their files' contents | The workers that use it restart. Runners booted from then on get the new certificates. |
| `web.passwordFile`, `web.metricsTokenFile`, `web.trustedProxies`, and the certificate and key files of both listeners | At once. The files are read again, so a renewed certificate, a new password or a new token takes effect without a restart. A new password ends every UI session. |
| `firecracker.version` | Agents install it and use it for new microVMs. |
| `agents.listen`, `agents.url`, `web.listen`, adding or removing `web`, `stateDir` | Need a restart; the reload says so. |

The [controller guide](/guide/controller#configuration) describes reload
for workers, scheduling, images, GitHub credentials and the web settings
listed above.
Operator TLS files take effect only after a successful whole-file reload,
not on an individual handshake. The controller's own CA-signed serving
certificate still renews automatically.

Reload prepares clients and TLS before stopping any worker. Reconcile and
scheduler passes finish before the database transaction and runtime config
are updated; image resolution cannot publish an old configuration's result
afterward. The transaction repeats startup's identity and credential-host
checks. A failure leaves the old config running. Paused flags are stored
separately and survive both updates and worker replacement.

## Scale set workers

A worker creates the GitHub client
(trusting its entry's `caFile`, if any, as well as the system's CAs),
resolves the runner group, finds or creates the scale set (turning off runner
self-updates), opens a message session and runs the listener. It reports each
step in the scale set's status, which the UI shows. A scale set that's
draining after it left the config rebuilds its client from the identity kept
in its row, with the credentials of the `github` entry it names.

**The listener's `Scale`** stays quick: it acquires the jobs it's offered and
records the messages, so a message is acknowledged as soon as it's recorded:

1. Acquire every `JobAvailable`.
2. In one transaction: record the job messages in `jobs`. Move the runner of
   each `JobStarted` from `starting` or `idle` to `busy`. Move the runner of
   each `JobCompleted` from `starting`, `idle` or `busy` to `stopping`, mark
   its registration as removed (GitHub removes an ephemeral runner after its
   job), and give it 30 seconds to exit. A job message for a runner that has
   just exited, whose end isn't settled yet, makes it `completed` and takes
   back the failure its exit counted. Save the statistics.
3. Wake the reconcile goroutine.

A redelivered message changes nothing the second time: phases only move
forward and jobs are upserts. `JobStarted` can arrive before the agent's report
that the runner is listening, which is why it's accepted from `starting`.

**The reconcile goroutine** runs on wake-ups and every 15 seconds. It does its
bookkeeping first and its GitHub calls last, so a slow GitHub can't hold up
the rest:

1. Time out: runners that have been `starting` for 5 minutes without their
   runner listening are ended as `boot-timeout`, through GitHub first, as in
   step 5: one GitHub refuses to remove took a job after all, and stays. If
   the microVM never started, the timeout counts against the server;
   otherwise against the scale set on that server.
2. Settle ends: a runner whose microVM exited before any job message arrived
   for it counts as a failure of the scale set on that server as soon as the
   exit is reported, so a broken image backs off after three. A
   `JobStarted` or `JobCompleted` for it within 10 minutes
   makes it `completed` and takes the failure back: the exit
   counts as a success instead, and a breaker that failure opened closes,
   unless a failure since has kept it open. A short job's messages can come
   after its guest rebooted, and every message comes late while the listener
   restarts. Otherwise it ends as `early-exit`, which is what the metrics
   count. Settling only changes its end reason and the breakers: the runner
   moves on to `terminated` meanwhile, and holds no room.
3. Scale: the desired count is `min(maxRunners, minRunners + assigned jobs)`,
   and active runners are those `pending` to `busy`. Below it, add
   `pending` runners, but only while the listener holds a session and has
   statistics from it: when it's down the counts are stale, and the session
   is also what keeps a second controller, pointed at the same scale set by
   mistake, from adding runners at the same time. Above it, cancel `pending`
   runners first (they cost nothing), then pick idle runners that have been
   idle for `idleTimeout`, oldest first, to remove in step 5.
4. Register, on GitHub: for each runner the scheduler moved to `registering`,
   ask for a JIT config, put it in the JIT cache, then move the runner to
   `starting` with its stop time (`now + maxRunnerLifetime`). That commit is
   what makes the runner visible to its agent, so an agent never sees a
   runner it can't boot yet. If the request fails or times out, the runner
   ends as `registration-failed` with its registration `unknown`, and a new
   one replaces it after the worker's backoff. Retrying the same name could
   collide with a registration that did reach GitHub. Registering, like
   adding runners, needs a live listener: if the scale set was paused or lost
   its session while a request was out, the new registration is removed
   instead of published.
5. Remove, on GitHub: every runner the controller wants to end while its
   microVM may be running (`starting` or `idle`) goes through GitHub first.
   That's runners picked for scale-down, on a draining or lost server, of a
   removed scale set, or kept past their stop time by their agent. The worker
   removes the registration, and only once GitHub has removed it (or says
   it's gone already) moves the runner to `stopping`. GitHub refuses to remove a runner
   that was just given a job: that runner stays, becomes `busy` when
   `JobStarted` arrives, and finishes its job.
6. Clean up, on GitHub: for runners that are `stopping` with their microVM
   gone, remove the registration if there is one, then mark them
   `terminated`. An `unknown` registration is looked up by name now and after
   1 and 10 minutes, since a request that timed out may still complete on
   GitHub, and removed if it's there. After that the runner is terminated
   anyway: nobody has its JIT config, so a registration that appears later
   never connects, and
   [GitHub removes a JIT runner that never runs a job](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/remove-runners)
   by itself. The lookups don't hold anything up.
   For busy runners on a lost server, the worker asks GitHub every 15 minutes
   whether the runner still exists, and terminates it if not, so a runner
   can't stay busy forever, even with `maxRunnerLifetime: 0`.
7. Save a summary for the UI: counts by phase, the listener's state, the last
   error.

Every GitHub call other than the message long poll has a 30-second deadline
that covers the scaleset client's own retries and rate-limit waits. The long
poll keeps the client's own timeouts, since a quiet poll normally takes about
50 seconds. Calls run a few at a time, and a pass spends at most 30 seconds on
them in all; what's left waits for the next pass, so the bookkeeping steps run
at least every 45 seconds however slow GitHub is.

Errors don't stop the controller. A failed GitHub call is retried on the next
pass. The scaleset client already retries a call a few times when the network,
a `5xx` or a rate limit gets in the way, so a blip doesn't stop the listener.
If the listener fails anyway (an outage, authentication, a `409` because the
last controller's session hasn't expired), the worker records the error, waits
(30 seconds, doubling to 10 minutes) and starts it again. The wait goes back
to 30 seconds once a listener has run for 10 minutes. Other scale sets aren't
affected.

`ctl scaleset pause` closes the message session, so GitHub stops sending
jobs, and empties the scale set: pending runners are cancelled, and
starting and idle ones are removed through GitHub first, since an idle
runner takes jobs without the listener. Busy ones finish. Without a
session no job message arrives, so an exit while paused can't be told
from a short job, and is taken as one rather than counted as a failure.
`resume` opens the session again at once. The flag is kept in the scale
set's row, so a paused scale set opens no session after a restart either.

## Runner lifecycle

![Runner phases and who moves a runner between them](../diagrams/runner-lifecycle.svg)

| Phase | Means | Counts toward desired | Holds server room |
|---|---|---|---|
| `pending` | Wanted, waiting for a server | yes | no |
| `registering` | Server chosen, JIT config being requested from GitHub. Agents don't see it yet. | yes | yes |
| `starting` | Registered on GitHub; the agent is booting the microVM, and the runner isn't listening yet | yes | yes |
| `idle` | The runner is listening for jobs | yes | yes |
| `busy` | Running a job | yes | yes |
| `stopping` | Done or being removed; its microVM or its registration may still exist | no | until its microVM is gone |
| `terminated` | MicroVM gone, or given up on with a lost server, and no registration left on GitHub that could run a job | no | no |

`idle` means more than a running microVM: the guest's `fc-runner` prints a
line on the serial console once the runner is listening for jobs, and the
agent waits for it ([Agent](03-agent.md#loops)). A guest that boots but whose
runner never connects stays `starting` and times out after 5 minutes, instead
of looking idle until its lifetime runs out.

Every change names the phases a runner may come from:

| To | From | When |
|---|---|---|
| `registering` | `pending` | The scheduler picks a server. |
| `starting` | `registering` | GitHub returned a JIT config. |
| `idle` | `starting` | The agent reports the runner listening. |
| `busy` | `starting`, `idle` | GitHub sends `JobStarted`. |
| `stopping` | `starting`, `idle`, `busy` | GitHub sends `JobCompleted`; the agent reports the microVM exited, failed or refused; the agent restarted; an operator stops it; a busy runner is still reported running 5 minutes after its stop time. |
| `stopping` | `starting`, `idle` | GitHub removed the registration first: scale-down, the boot timeout, a draining or lost server, a paused or removed scale set, an idle runner kept past its stop time. |
| `stopping` | `registering` | The JIT config request failed; the server was lost; the controller restarted mid-request. |
| `terminated` | `pending` | Cancelled: fewer runners wanted, or the scale set paused; nothing to clean up. |
| `terminated` | `stopping` | Its microVM is gone and no registration of it can run a job. |

Rules:

- **Phases only move forward.** Every change is a conditional update such as
  `UPDATE runners SET phase = 'busy' ... WHERE name = ? AND phase IN ('starting', 'idle')`.
  If no row changed, the runner was already further along, or the message is
  a repeat: re-read it and decide again. This replaces the scaler's mutexes.
- **Ending a runner that may be running goes through GitHub first**, as in
  step 5 above. The controller never ends a busy runner itself: busy runners
  end with their job, at their stop time (enforced by their agent, and by the
  controller 5 minutes later if the agent doesn't), or when an operator stops
  them.
- **A registration is never forgotten.** The runner's row is written before
  its registration is requested, and is only deleted once no registration of
  it can run a job. Its `registration` column is `none`, `unknown` (requested,
  answer not recorded), `registered` or `removed`. After a crash or a timeout,
  `unknown` registrations are looked up by name, now and after 1 and 10
  minutes, and removed (step 6). This replaces the runner journal.
- **Names are long enough not to collide.** A runner is `fc-` and 16 random
  hex digits (64 bits). Today's 8 digits are enough among a few live runners,
  but the controller keeps 30 days of runners across every scale set, where
  32 bits would almost certainly collide. If a new name ever matches an
  existing row, the worker picks another.
- **Each end has a reason**: `completed`, `scaled-down`, `lifetime`,
  `early-exit` (the microVM ended before a job started), `boot-failed`,
  `boot-timeout`, `refused` (the agent couldn't take it),
  `registration-failed`, `lost` (server lost), `drained` (server drained),
  `agent-restarted`, `interrupted` (the controller restarted mid-way),
  `removed` (scale set left the config), `reconfigured` (a pending runner of
  a shape the configuration no longer has), `stopped` (operator),
  `forgotten` (operator forgets a removed scale set).

### Failures and breakers

Failures are counted where they belong, instead of stopping the whole process
after three in a row:

| Failure | Probably the fault of | Counted against |
|---|---|---|
| The agent couldn't start the microVM (jail, copy, tap, Firecracker), or it didn't start within the boot timeout | The server | The server |
| The agent refused the runner: it didn't fit, or its image wasn't ready there | The controller's view of the server, which was out of date | The server, with its own rule (below) |
| The microVM started, but ended or never had its runner listening before a job started | The image, its config, or the guests' network on that server | The scale set, on that server |

Three in a row open a breaker on what they count against:

- A **server's** breaker: no runners are placed on it.
- A **scale set's breaker on a server**: that scale set isn't placed on that
  server. While a scale set's breakers are open on two servers, or on the
  only server it can use, it isn't placed on any other server either. That
  hold isn't a breaker of its own, with a timer: it lasts as long as those
  breakers are open, and lifts as soon as fewer are.

So a broken image stops its scale set, a broken server stops itself, and a
server whose guests can't reach GitHub doesn't stop a scale set that works
everywhere else. A breaker stays open for 30 seconds, doubling each time to
10 minutes, then lets one runner through, on its own server, even while its
scale set is held everywhere else. A runner placed after the breaker
opened that gets to `listening` closes it, which shows that the server boots
microVMs and that the image's runner connects; it doesn't need a job, so a
warm runner nobody uses closes it too. Runners placed before the breaker
opened don't count. A breaker that closes stays on probation for 10 minutes:
one failure in that time opens it again, with the next longer wait, so an
image whose runner listens and then fails can't set off a new burst every
time.

A refusal doesn't open the server's breaker straight away. The scheduler
places nothing more on the server until its next report after the refusal,
which carries fresh figures, a few seconds later at most. Three refusals in a
row open its breaker. So a race costs seconds, even on a single server, and a
server whose figures are wrong can't refuse in a loop.

Breakers live in memory, so a controller restart closes them; failures soon
open them again if the cause is still there. The UI shows open breakers with
the last failure's console output.

## Scheduling

![Placing pending runners on servers](../diagrams/scheduling.svg)

Each agent reports what its server can take:

- vCPUs: cores times `cpuOvercommit` (default 1), minus reserved vCPUs.
- Memory: total minus reserved memory (default 4 GiB). Memory isn't
  overcommitted: guests touch all of it soon enough.
- Disk: the state directory's file system, minus headroom (10 GiB or 5%,
  whichever is more), the space images take and the space set aside for pulls in
  progress, times `diskOvercommit` (default 1, so each runner's whole disk is
  set aside). Space is counted as the blocks actually used, since prepared
  root file systems are sparse files. Raise `diskOvercommit` if your jobs
  write much less than their disk size; at 1, a full disk can't happen.
- MicroVMs: `maxMicroVMs`, if set.
- Launches: `maxParallelLaunches`, how many microVMs it boots at once.

A runner uses its vCPUs, its memory plus 64 MiB (for Firecracker and the
kernel's page tables for the guest), and its disk on its server from
`registering` until the agent says its microVM is gone, or the server is
declared lost. Removing its registration from GitHub can take longer, but doesn't
hold room. The scheduler adds this up from the database on every pass, so
there's no counter to drift.

Placement counts these sizes, not live usage. A guest's memory use grows to
its full size as its page cache fills, and CPU load changes with every job, so
a server that looks idle now can be full a few minutes later. The CPU, memory
and load figures in agents' reports are for the UI and metrics; of the live
figures, only low disk stops placement. If your jobs leave CPUs idle, raise
`cpuOvercommit` instead.

On a wake-up or every 5 seconds, the scheduler takes the `pending` runners in
turn across scale sets, oldest first within each, so a scale set with a
200-job matrix can't hold up the others. For each runner it checks the
servers in this order, remembering the first check that failed:

1. Ready: a report in the last 40 seconds, and its host checks pass.
2. Not cordoned, not draining, not backing off (its own breaker, or this
   scale set's breaker on it), not held after a refusal or a return from
   lost, and not low on disk: less than 10 GiB free on the state
   directory's file system, the smallest headroom, which can happen with a
   `diskOvercommit` above 1.
3. Labels: the server has every label in the scale set's `serverLabels`, and
   the scale set asks for every label the server is dedicated to
   ([Servers](#servers)).
4. Has the scale set's image prepared at its disk size.
5. Has room for the runner's vCPUs, memory and disk, and for one more
   microVM, and has fewer runners `registering` or `starting` than twice its
   launches, so a burst spreads over servers instead of queueing behind one
   server's disk.

From the servers left, `spread` picks the one with the most free memory after
placing, and `pack` the one with the least. Ties go to the server with fewer
runners, then by name. The scheduler moves the runner to `registering` on that
server and wakes its scale set's worker. It keeps at most 5 of a scale set's
runners in `registering` at once, so a slow GitHub can't hold room on many
servers, and it skips scale sets that are paused, draining, held by their
breakers (apart from each breaker's one runner), or without a live listener.

A runner that fits nowhere stays `pending` with the reason ("no ready server
with 16 GiB free", "image not ready on any server with label pool=large"),
which the UI shows. Smaller runners behind it can still be placed. Under
steady load that can keep a large runner waiting, so give large shapes servers
of their own with labels. Only one goroutine places runners, so two can't take
the same room.

## Servers

An agent's reports decide its server's status. The
[server lifecycle](07-failures.md#a-server-goes-away) has a diagram.

- **Ready**: reported in the last 40 seconds, and its checks pass (KVM,
  network rules, Firecracker installed).
- **Not ready**: no report for 40 seconds, or a check failing. No new runners;
  the ones it has are left alone.
- **Lost**: not ready for 5 minutes (`serverLostAfter`). Its `registering`
  runners are dropped, and its `starting` and `idle` runners are removed from
  GitHub first, then ended and replaced elsewhere. One that took a job in the
  meantime is refused by GitHub, stays, and finishes its job. `busy` runners
  are left to GitHub, which fails their jobs when the runners stop answering
  and then sends `JobCompleted`. The worker also checks them on GitHub every
  15 minutes, and they end at their stop time. When the agent comes back, the
  microVMs the controller gave up on aren't in its assignments, and it stops
  them. Their room was released when the server was lost, so the server gets
  no new runners until a report shows those microVMs are gone.

When the controller starts, every server starts *not ready* with a full 40
seconds to report, so a controller restart never makes servers look lost.

Agents report every microVM they have, from the moment they receive its
runner. The fleet compares that with the runners it placed there:

| Agent reports | Runner was | Becomes |
|---|---|---|
| preparing, booting, or running without the runner listening yet | `starting` | stays `starting` |
| running, and the runner is listening | `starting` | `idle` |
| failed to start | `starting` | `stopping` (`boot-failed`), counted against the server |
| refused | `starting` | `stopping` (`refused`), its room free at once. The server is held until its next report, and a new runner replaces this one. |
| exited | `starting` or `idle` | `stopping`, and a failure of the scale set on that server, which a late job message can take back within 10 minutes ([Scale set workers](#scale-set-workers)). A full report can skip `running`, so `starting` is handled too. |
| exited | `busy` or `stopping` | `stopping`; the worker removes the registration if GitHub hasn't |
| running, 5 minutes after the runner's stop time | `idle`, `busy` or `stopping` | Counted against the server, once: its agent should have stopped it. An `idle` or `busy` runner moves to `stopping` (`lifetime`), through GitHub first if it's `idle`. The room stays held until a report shows the microVM gone. |
| nothing, though the agent has seen the runner | `starting` to `stopping` | gone, as if it exited; see below |

"Has seen" means the report was written after the agent applied a full list
from this controller instance, and its observed revision is at least the
revision at which the runner was assigned. So a runner placed a moment ago, a
report written before the agent read its latest assignments, or one counted
against a database restored with an older counter, is never taken for a
missing one ([Agent protocol](04-agent-protocol.md#status)). A `starting`
runner that's missing although seen ends as `interrupted` when the JIT cache
no longer has its config (the controller restarted before the agent got it),
which counts against nobody; otherwise as `boot-failed`. A report that lists
a running microVM the controller doesn't expect there gets a `resync`
answer, after which the agent stops it.

A connect from a newer run means the agent restarted and its microVMs are
gone: every runner on that server moves to `stopping` (`agent-restarted`).
Runs are numbered, so a connect from an older run, delayed in the network,
changes nothing ([Agent protocol](04-agent-protocol.md#connecting)).

A server's **labels**, which scale sets' `serverLabels` match, are set on the
controller: by the join token it joined with, and by `ctl server label`.
Agents can't choose them. Labels decide which scale sets' jobs, and secrets,
a server gets, so a server mustn't be able to claim a label it wasn't given.
A label can also be **dedicated**: then only scale sets whose `serverLabels`
include it are placed on that server. Without that, a scale set with no
`serverLabels` can land on any server, including one meant for a more
sensitive pool.

Operators:

| Command | Does |
|---|---|
| `ctl server cordon <name>` | No new runners on it. |
| `ctl server drain <name> [--wait] [--timeout 2h]` | Cordon, then remove its idle runners, through GitHub first; busy ones finish. `--wait` lists the runners left as it goes, returns once there are none, and fails after `--timeout`. |
| `ctl server uncordon <name>` | Undo either. |
| `ctl server label <name> key=value ... [key-] [--dedicated key,...]` | Set or remove labels, or dedicate some. New runners follow them; running ones aren't moved. |
| `ctl server delete <name>` | Forget the server and revoke its token; its name can be used again. Refuses while it has runners, unless `--force`. |

## Images and Firecracker

The controller resolves each scale set's `image` tag to a digest when it
starts, on reload, and every hour; an image given by digest
(`...@sha256:...`) is never re-resolved. It reads registry credentials from
`DOCKER_CONFIG`, else `~/.docker/config.json`.
Servers need them too for a private image, since they pull it.

Before it uses a new digest, the controller reads its manifest and checks
that it's a runner image: a contract version this build knows, a kernel and
a root file system with their sizes declared, and a root file system no
bigger than the scale set's `diskGiB`
([Runner images](09-runner-images.md#how-fc-scaleset-checks-an-image)). A
digest that fails isn't rolled out: the scale set keeps the one it has, and
an event and the UI say why. So a tag pushed with something else, such as a
container image, never reaches a server, and a scale set whose first digest
fails gets no runners until it's fixed. A reload that lowers `diskGiB` below
the current image's root file system makes the scale set unschedulable, like
a shape no server can fit, until one of the two changes. The UI shows the
manifest's version and source annotations with the digest.

A new digest that passes is a rollout: the controller records an event, and
the assignments of every server that can run the scale set list the new
digest. Agents pull it and prepare it at the scale set's disk size.

Until a server has the current digest ready, its assignments also list the
newest earlier digest that server has ready, and the scheduler places the
scale set's runners there with that one. Each server keeps what it can run
until it can run the new build, so a new build never leaves a gap in
capacity, even when two builds come out in quick succession. The controller
remembers each scale set's last few digests for this. A server's older
digests drop off its list once the current one is ready there and no runner
placed there with them is left (one still registering isn't known to its
agent yet), and agents delete images nobody lists and nothing uses.

`firecracker.version` works the same way: the assignments carry it, agents
download the release and check it against the SHA-256 they were built with,
and boot new microVMs with it once it's installed
([Agent](03-agent.md#firecracker)). The UI shows which version each server
runs.

## Operator commands

`fc-scaleset ctl` talks to the running controller over its admin socket,
`/run/fc-scaleset-controller/controller.sock`. The socket (mode 0600) is in a
directory only the controller's user can open (mode 0700), so `ctl` runs as
root or as that user. The controller holds a lock on `controller.sock.lock`
beside it while it listens, so a second controller given the same socket
fails to start instead of taking it over.

| Command | Does |
|---|---|
| `ctl status` | Health, servers, scale sets and problems on one screen. |
| `ctl join-token create [--ttl 1h] [--uses 1] [--labels k=v,...] [--dedicated k,...]` | A token for new agents; the servers that join with it get its labels ([Agent protocol](04-agent-protocol.md#joining)). |
| `ctl join-token list`, `ctl join-token delete <id>` | |
| `ctl servers`, `ctl server cordon/uncordon/drain/label/delete` | See [Servers](#servers). |
| `ctl scalesets`, `ctl scaleset pause/resume <name>` | |
| `ctl scaleset delete <name>` | Delete a scale set from GitHub. It must be out of the config file and drained. Resolve its stored URL, runner group and name on GitHub rather than trusting a cached ID. Refuse when another local row shares that remote identity; forget the removed row instead. A missing remote set or group counts as already deleted; authentication failures (including token endpoint 404s) and other API failures keep the local row. |
| `ctl scaleset forget <name>` | For a removed scale set whose cleanup can't finish, because its credentials were revoked or its organization is gone: stop its runners, busy ones too, and drop its scale set row and breakers without contacting GitHub. Runner history stays, and microVMs hold their room until their agents report them gone. The scale set and remaining registrations stay on GitHub; clean them up there. |
| `ctl runners [--scale-set x] [--server y]` | |
| `ctl runner stop <name>` | Stop a runner at once, busy or not. |

`fc-scaleset controller` subcommands manage the process itself: run it,
`hash-password`, `migrate status`, and `backup <file>` and
`restore <file>` ([Storage](05-storage.md#backups-restores-and-losing-the-database)).
Maintenance commands take `--state-dir`, not `--config`, and default to
`/var/lib/fc-scaleset-controller`.

## Installing and upgrading

`host/install.sh controller --binary ./bin/fc-scaleset --controller
https://ctl.example.com:8443` sets up a controller only, for agents on other
servers. A fresh install requires the advertised URL; the default listen
address is `:8443`:

1. Create the controller's system user, its state directory and
   `/etc/fc-scaleset`.
2. Install the binary, a `controller.yaml` to fill in, and
   `fc-scaleset-controller.service` with the hardening in
   [Security](08-security.md#what-each-part-could-give-away).
3. Install `fc-scaleset-backup.service` and `.timer`, which run
   `controller backup --state-dir /var/lib/fc-scaleset-controller` every day.
   The helper keeps seven `daily-*.db` copies in that directory's `backups`,
   without pruning migration or manual history. Copy them off the machine too:
   after a lost disk they're the only way back, and they hold the CA key
   ([Storage](05-storage.md#backups-restores-and-losing-the-database)).

`host/install.sh all-in-one` does the same and installs an agent on the same
machine ([Agent](03-agent.md#installing-an-agent)), joined to
`https://127.0.0.1:8443` with a token it makes over the admin socket. One
server takes one command, and there's no token to copy. Without
`--controller` the agent API listens on `127.0.0.1:8443` only. With
`--controller https://ctl.example.com:8443` it listens on `:8443` with that
URL, so other servers can join too, while the local agent still dials
loopback: the [serving certificate](04-agent-protocol.md#tls) covers the URL's
host and loopback. The installer lists the public name in the agent's
`network.controllerHosts`, so guests can't reach the controller through it
([Network rules](03-agent.md#network-rules)). The installer never rewrites configuration, so opening an
existing all-in-one later is an edit and a restart
([Installing](/guide/install#opening-an-existing-all-in-one)).
It refuses partial installs with only one role's configuration present.
Add a missing role explicitly instead; reruns with both configurations
preserve them and do not move an agent to a different controller.

The installer uses a local binary only, defaulting to `../fc-scaleset`
relative to itself for release archives. `--no-start` stages the files.
Reruns preserve configuration, credentials and state, install the binary and
units, and enable/start inactive services only. Active services are never
automatically restarted. Symlink destinations and an active or enabled
legacy service are refused.

For custom controller state, override the backup helper's `--state-dir` in
a systemd drop-in; changing the controller YAML does not retarget the timer.
See [Backups](/guide/operating#backups).

To upgrade, install and explicitly restart the new controller first. It
backs up its database before it migrates ([Storage](05-storage.md#migrations)).
Then upgrade and explicitly restart the agents one at a time, draining each first
([Agent](03-agent.md#restarts-and-shutdown)), and raise `firecracker.version`
once every agent knows that release. Go one minor version at a time: the
controller supports agents of its own minor version and the one before
([Agent protocol](04-agent-protocol.md#versions)).

Before it changes anything, a rerun of the installer says which version it
replaces and refuses an older one without `--allow-downgrade`. On the
controller it also runs `fc-scaleset controller check-config`, which makes
the checks the controller makes on its start that need no database, and
`controller migrate status` on the configured `stateDir`, from a copy of the
new binary, as the controller's user, so credential files are read as the service reads them
and SQLite never leaves root-owned files in the state directory. It refuses
a configuration the new binary rejects and, without `--allow-downgrade`, a
database a newer version migrated. It says whether the next start migrates,
and warns when an upgrade skips a minor version. Rolling back goes in the
reverse order, agents first; a controller that migrated goes back with the
backup it made before migrating
([Rolling back](/guide/operating#rolling-back)).

## Timings

| What | Default |
|---|---|
| Agent status report | every 10 s, and on every change |
| Server not ready without a report | 40 s |
| Server lost after not ready | 5 min (`serverLostAfter`) |
| Agent long poll | up to 50 s |
| Scale set reconcile | every 15 s, and on wake-ups |
| Scheduler | every 5 s, and on wake-ups |
| Boot timeout (`starting`, until the runner listens) | 5 min |
| Settling whether an exit was early | 10 min after it; it counts toward breakers at once |
| Time to exit after a job completes | 30 s |
| Ctrl+Alt+Del before a kill | 10 s |
| A runner still running past its stop time | ended 5 min later, against its server |
| Breakers | 3 failures in a row; 30 s doubling to 10 min; 10 min of probation after closing |
| After a refusal | the server waits for its next report; 3 in a row open its breaker |
| Restarting a failed listener | 30 s doubling to 10 min; back to 30 s after 10 min of running |
| A GitHub call other than the long poll, retries included | 30 s; at most 30 s of calls per pass |
| Runners `registering` per scale set | 5 at most |
| Runners `registering` or `starting` per server | fewer than twice its launches |
| A JIT config in the cache | until its runner leaves `starting`, 10 min at most |
| Busy runners on a lost server, checked on GitHub | every 15 min |
| Re-resolving image tags | 1 h |
| Join tokens | 1 use and 1 h, unless given more |
