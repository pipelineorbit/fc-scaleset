# Failures

Each part can fail without taking down the others. Running microVMs don't
need the controller. A broken image or server slows one scale set or one
server, not the whole process. Every fact has one source of truth, and the
controller rebuilds its view from them after any interruption.

![What keeps working when each part fails](../diagrams/failures.svg)

## Principles

- **The data plane doesn't need the control plane.** A runner in a microVM
  talks to GitHub directly, and the agent enforces stop times and clears
  metadata itself. Jobs that are running finish whatever happens to the
  controller.
- **Each fact has one owner.** GitHub owns job state: started, completed,
  result. The agent owns microVM state: what runs on its server. The database
  owns intent: which runners should exist and where. When they disagree, the
  owner wins, and the controller changes the database to match.
- **Full state, not events.** Agents report everything they have, and the
  controller serves the latest state of every assignment. A lost message is
  corrected by the next one.
- **Late messages lose.** Runs are numbered and reports are sequenced, so a
  connect or a report that arrives after a newer one changes nothing.
- **Every step can be repeated.** Phases only move forward, job records are
  upserts, removing a runner that's already gone isn't an error, and a
  message from GitHub is acknowledged only after it's recorded.
- **Failures stay where they happen.** A server, or a scale set on a server,
  backs off instead of the whole process exiting.

## At a glance

| What fails | Noticed by | What happens | Recovery |
|---|---|---|---|
| Controller process | systemd; agents' requests fail | No new runners. Running and idle runners carry on; idle ones still take jobs. | Restarts in 15 seconds; agents list again, and it reconciles from the database and their reports. |
| The controller's disk | Failed writes | The controller stops changing things; messages from GitHub aren't acknowledged, so they come again. Agents' reports get `503` but still renew their leases; their microVMs keep running. | Free the space, or restore a backup to a new disk: the backup carries the CA, so agents reconnect. |
| Agent process | systemd; a connect from a newer run | Its microVMs are killed and their runners end. | Restarts in 15 seconds; replacements go elsewhere at once. |
| A whole server | Its lease: not ready after 40 seconds without a report, lost after 5 more minutes | No new runners on it; once lost, its runners are replaced elsewhere. | It connects as a new run when it's back. |
| The network between a server and the controller | Its lease | Jobs carry on; once the server is lost, its idle runners are removed and replaced elsewhere. | The agent stops what the controller gave up on. |
| GitHub's API | Listener and API errors | That scale set's worker backs off. Others carry on. | Automatic, once GitHub answers. |
| The image registry | Agents' pulls | A new digest doesn't roll out; servers keep using the previous one. | Pulls are retried with backoff. |
| A broken guest image | The controller's check of each new digest; runners ending, or never listening, before their job | A digest that isn't a runner image isn't rolled out. One that is, but doesn't work, makes its scale set back off on each server, then everywhere: one runner at a time, with growing waits. | Pin a digest that works and reload. |
| A broken server (disk, network, Firecracker) | Boot failures, refusals, host checks, guests that never listen | That server backs off, or its checks make it unschedulable. Scale sets keep running elsewhere. | Fix it; the breakers close on the next good runner. |

## The controller restarts

While it's down:

- Running microVMs keep running and their jobs finish. Agents enforce stop
  times, clear each runner's metadata once it's listening, and clean up
  microVMs that end.
- Idle runners are registered and connected, so GitHub still gives them jobs.
- Jobs that need a new runner wait in GitHub's queue.
- Agents retry with backoff and keep the latest state to report.

When it starts again:

1. It takes the lock, backs up and migrates the database if a migration is
   due, loads the config and the database, and checks the config against
   the database.
2. Every server starts not ready, with a full 40 seconds to report, so the
   restart doesn't make servers look lost.
3. Its responses carry a new instance ID, so every agent lists its
   assignments from scratch.
4. JIT configs were only in memory. A `starting` runner whose agent already
   got its config carries on: the agent lists it in its reports from the
   moment it arrives. One the agent never got shows up in its new list
   without a config; the agent leaves it alone, and once a report shows the
   agent has applied this instance's full list and seen that assignment (its
   observed instance and revision) without listing it, the runner ends as
   `interrupted`. That counts against nobody, its registration is removed,
   and a new runner replaces it. The observed instance and revision matter
   here: a report written just before an older response arrived doesn't list
   the runner either, and mustn't end it.
5. Runners in `registering` may or may not exist on GitHub. They end as
   `interrupted` once the worker has looked them up by name and removed
   them.
6. Each worker opens a new message session. If the old one wasn't closed (a
   crash), GitHub answers `409` until it expires, and the worker retries. The
   session's first message carries the statistics, and scaling resumes.

Breakers lived in memory, so they start closed; failures open them again if
the cause is still there. A clean stop (`SIGTERM`) ends waiting long polls at
once and closes the message sessions, so the next start gets new ones at
once. A controller stop leaves every microVM running.

## A server goes away

![Server states](../diagrams/server-lifecycle.svg)

- **40 seconds without a report**: the server is *not ready*. The scheduler
  stops using it; nothing else changes, because a blip shouldn't cost jobs.
- **5 minutes not ready**: it's *lost*. Its `registering` runners are dropped.
  Its `starting` and `idle` runners are removed from GitHub first, then end as
  `lost` and are replaced on other servers. If one of them took a job in the
  meantime, GitHub refuses the removal: it stays, and finishes its job.
- **Busy runners** on a lost server are left to GitHub. If the server is
  really gone, GitHub fails the job once the runner stops answering, and
  sends `JobCompleted`. As backstops, the worker asks GitHub every 15 minutes
  whether each one still exists, and the runner's stop time applies.
- **It comes back** after a reboot: the agent connects as a new run,
  everything the controller still had there ends as `agent-restarted`, and
  the server is ready again once its checks pass. If it comes back without a
  restart, its agent stops the microVMs the controller gave up on, and the
  server gets no new runners until a report shows they're gone.

## The server and the controller can't reach each other

Both still reach GitHub, so:

- Busy runners finish their jobs. GitHub still sends `JobStarted` and
  `JobCompleted` to the controller, which keeps their phases right without
  hearing from the server.
- Idle runners there still get jobs from GitHub, and become `busy` the same
  way.
- The agent clears each runner's metadata itself once the runner is
  listening, without the controller.
- After 5 minutes not ready, the server is lost, and its idle runners are
  removed from GitHub, through GitHub first, and replaced elsewhere. When the
  network is back, the agent finds them `terminated` in its assignments and
  stops their microVMs. Any that took a job meanwhile stay and finish it.

## An agent restarts

`SIGTERM` stops every microVM, and a crash ends
them too (systemd kills the unit's processes). On the next start the agent
kills anything left over, checks it's gone, and connects as a new run, and the
controller ends the runners that were there. Busy jobs on them fail on
GitHub. For planned restarts,
drain the server first ([Agent](03-agent.md#restarts-and-shutdown)).

## A broken image

Something that isn't a runner image at all (a container image pushed to the
tag, a manifest without declared sizes, a contract version the controller
doesn't know) never reaches a server: the controller checks each new
digest's manifest, keeps the previous digest, and says why
([Controller](02-controller.md#images-and-firecracker)). The rest of this
section is about images that pass that check but don't work.

Runners that boot but end, or never get to `listening`, before their job
starts count against their scale set on that server, as soon as the agent
reports them. Three in a row stop that scale set on that server; while that's
the case on two servers, or on the only one it can use, the scheduler places
the scale set nowhere else either. Each of those breakers waits 30 seconds,
then lets one runner through on its server; each failure doubles the wait, up
to 10 minutes, and a runner that gets to `listening` closes its breaker, on
probation: one more failure in the next 10 minutes opens it again. Once fewer
than two are open, the scale set is placed everywhere else again. A short job
whose `JobStarted` arrives after its microVM exited takes its failure back.
The scale set page shows the end reason and the console tail of each failed
runner. To roll back, put the previous digest in the config
(`image: ...@sha256:...`) and reload. Other scale sets aren't affected. Today
the whole service exits and restarts every 15 seconds instead.

A guest that boots but whose runner never connects (a broken runner, or no
network in the guest) is caught the same way: its runner never says it's
listening, so it stays `starting` and ends at the 5-minute boot timeout.
Today such a runner looks idle until its lifetime runs out.

## A broken server

When an agent can't start a microVM (no disk space, a tap device it can't
create, Firecracker failing), or one doesn't come up within 5 minutes, the
failure counts against the server. Three in a row open the server's breaker,
with the same waits as above, and a runner that gets to `listening` on it
afterwards closes it.

A runner the agent refuses means the server's last report promised room or an
image it didn't have. The scheduler places nothing more there until the
server's next report, a few seconds later, and three refusals in a row open
its breaker. Host checks failing, or disk pressure, make the server
unschedulable without waiting for failures.

A server whose guests can't reach GitHub (its NAT or uplink is broken while
the host itself looks fine) shows up as runners that never listen. Those
count against each scale set on that server, so the scale sets stop using
that server but keep running on the others, instead of stopping everywhere.

## GitHub fails

- **The message long poll fails** (network, `5xx`, authentication): the
  scaleset client retries a few times first; then the worker records the
  error and restarts the listener with backoff, 30 seconds doubling to 10
  minutes, and back to 30 seconds once a listener has run for 10 minutes. The
  message that was being handled wasn't acknowledged, so GitHub sends it
  again. Without a live listener, the worker adds and registers no runners.
  Runners whose jobs end meanwhile look like early exits until their job
  messages arrive; messages that arrive within 10 minutes take the failures
  back.
- **A JIT config request fails or times out**: the runner ends as
  `registration-failed`. If the request may have reached GitHub, the worker
  looks the runner up by name and removes it, now and after 1 and 10 minutes,
  since a request that timed out on our side can still complete on GitHub's.
  A registration that appears later never connects, since nobody has its JIT
  config, and GitHub removes it itself. A new runner replaces it after the
  worker's backoff, and the lookups hold nothing up.
- **Removing a runner fails**: the worker tries again on its next pass. A
  runner it was ending (scale-down, a drain, the boot timeout) stays as it
  was meanwhile, still running. One whose microVM is already gone stays
  `stopping`, holding a row but no room on its server.
- **GitHub is slow, or rate-limits**: every call other than the message long
  poll has a 30-second deadline that includes the scaleset client's retries
  and waits, and a reconcile pass spends at most 30 seconds on GitHub calls,
  after its bookkeeping (timeouts, scaling decisions). A slow GitHub delays
  registrations and clean-up, not the rest. At most 5 runners per scale set
  wait in `registering`, so it can't hold room on many servers.
- **The scale set's credentials stop working for good** (revoked, or the
  organization is gone): its worker keeps failing and the UI says why. Fix the
  credentials, or remove the scale set from the config and run
  `ctl scaleset forget` once it can't drain.

## The database fails

The database is a file on the controller's disk. When the disk is full, or
returns errors:

- A transaction fails as a whole, so no runner is half-moved.
- `Scale` returns the error and the message isn't acknowledged; GitHub sends
  it again once the listener restarts.
- Agents' reports get `503`, and agents retry. Their microVMs keep running,
  and the reports still renew their leases, so the controller's own disk
  can't get servers declared lost.
- The UI and logs say why.

A database that's corrupt (rare with WAL and `synchronous=FULL`, and mostly a
failing disk) or lost is restored from a backup
([Storage](05-storage.md#backups-restores-and-losing-the-database)).

## Mistakes

- **Two controllers on one database**: the lock stops the second one at start.
- **Two controllers on two databases with the same config**: unsupported.
  GitHub allows one message session per scale set, and a worker only adds and
  registers runners while its listener holds the session and has fresh
  statistics, so the second one mostly waits on `409`. But removing runners
  doesn't go through the session, so the session isn't a real lock. Give each
  scale set to one controller.
- **Two servers with one identity** (a copied state directory): the one
  that connects with the higher run number wins; the same number with another
  run ID is refused. The other gets `run_superseded`, stops its microVMs and
  exits without restarting, and the server's page shows the problem. Give
  the copy its own identity by joining it again, and keep `<stateDir>/agent/`
  out of machine images you build servers from.
- **A proxy in front of the controller** answering `401` or `409` on its own:
  agents only stop microVMs on the controller's explicit error codes, so a
  misbehaving proxy delays work without killing jobs.
- **Guests that can't reach a private GitHub Enterprise Server**: no
  `network.allow` entry for it, DNS servers that can't resolve its name, or
  an image that doesn't trust its CA. Its runners never listen, so that scale
  set's breakers open on those servers, and each runner's page shows the
  console tail with the runner's error. Servers that are set up right keep
  running it ([GHE.com and GHES](10-github-enterprise.md#when-it-doesnt-work)).
- **A wrong clock on a server**: stop times reach the agent as time left,
  which it counts on its monotonic clock ([Agent](03-agent.md#stop-times-and-clocks)),
  and leases are timed by the controller's clock, so a skew can't stop
  microVMs early or late. The controller warns above 5 seconds.
