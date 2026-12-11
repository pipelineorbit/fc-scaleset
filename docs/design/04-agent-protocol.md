# Agent protocol

Agents talk to the controller over HTTPS with four JSON endpoints. An agent
joins once, connects every time it starts, then keeps one long poll open for
its assignments and sends its full state every 10 seconds. It's the
Kubernetes list-and-watch contract, with each watch carried by a long poll
that ends after at most 50 seconds, and every message is safe to lose or
repeat. A message that arrives late, after a newer one, is recognized and
ignored.

Agents don't ask for work. The controller's scheduler, which sees every
server, decides where each runner goes, so the fleet is used evenly rather
than by whichever agent asks first. An agent can only refuse a runner it
can't take ([Agent](03-agent.md#loops)).

![Join, connect, watch and report](../diagrams/agent-protocol.svg)

## Endpoints

| Request | Auth | Does |
|---|---|---|
| `POST /agent/v1/join` | Join token | Trades a join token for the server's identity. Once per server. |
| `POST /agent/v1/connect` | Server token | Starts a run of the agent. |
| `GET /agent/v1/assignments?since=<revision>&wait=50s` | Server token | Returns the assignments that changed after `since`, waiting up to `wait` for one. |
| `PUT /agent/v1/status` | Server token | The server's full state. Also renews its lease. |

Every request after joining carries `Authorization: Bearer <server token>` and
`FCS-Run: <run number>.<run ID>` ([Connecting](#connecting)). Every response
carries `FCS-Controller: <instance ID>`, a random ID the controller picks each
time it starts.

The server a request is about comes from its token, never from the body. A
request can only read or change that server's runners: a status report that
names another server's runner is treated as naming an unknown one.

The agent API listens on its own address (`agents.listen`), apart from the
web UI, so the UI can stay private while servers reach the agent port.

## TLS

The agent API is always HTTPS, TLS 1.3 only: both ends are fc-scaleset. There
are two ways to set it up:

- **The controller's own CA** (the default, when `agents.certFile` is empty).
  On first start the controller creates a CA, valid for 10 years, and keeps
  its certificate and key in the database, so a backup carries it: a
  controller restored on a new machine is still the one agents trust
  ([Storage](05-storage.md#backups-restores-and-losing-the-database)). It
  issues itself a serving certificate for the
  host in `agents.url` and for `localhost`, `127.0.0.1` and `::1`, so an agent
  on the same machine can use `https://127.0.0.1:8443`. The serving
  certificate is valid for a year and renewed 30 days before it expires,
  without a restart. Join tokens carry the CA's certificate.
- **Your own certificate**, from a public CA or your own: set `certFile` and
  `keyFile`. Join tokens then carry no CA, and agents check the
  certificate against the system's roots, or `caFile` in their config. A
  reload picks up renewed files.

When an agent joins, it trusts only the CA certificate in its join token,
and Go's standard TLS verification checks the controller against it, before
anything is sent: a chain to that CA, valid now, naming the host in the
controller URL. The agent saves that CA and trusts only it from then on. It
never falls back to anything weaker, never follows a redirect, and has no
certificate checking of its own to get wrong. Nobody copies CA files around,
and nobody needs an "insecure" flag.

Replacing the controller's CA means joining the agents again; that's rare
enough not to automate in the first version.

Anything that terminates TLS in front of the agent port, such as a load
balancer, sees server tokens and JIT configs. Trust it like the controller,
and make sure it neither logs nor buffers request and response bodies.
Assignments are sent with `Cache-Control: no-store`. It must also allow a
response to take 65 seconds, for the long poll.

## Joining

```sh
$ sudo fc-scaleset ctl join-token create --labels pool=large,region=fsn1
fcs1.k3v9q2.Zt0b8...Qw.MIIBnjCCAUSg...Aw
```

A join token is `fcs1.<id>.<secret>.<CA>`, where `<CA>` is the controller's
CA certificate (DER, base64url), a few hundred characters with the
controller's ECDSA P-256 key, or empty when the controller uses your own
certificate. It's long, but it's copied as a file. The controller stores
the id with a hash of the secret, the expiry, the uses left and the labels
that servers joining with it get (with `--dedicated`, some of them can be
[dedicated](02-controller.md#servers)). It's good for one join within an hour,
unless `--uses` and `--ttl` say otherwise, and it can be deleted at any time
without affecting servers that already joined. Whoever holds an unused token
can add a server, so make one per server, close to when it joins
([Security](08-security.md#what-each-part-could-give-away)).

The agent makes its own server token (32 random bytes) and saves it in
`<stateDir>/agent/identity.json` (mode 0600) before it asks, then sends only
its SHA-256:

```http
POST /agent/v1/join
{"token": "fcs1.k3v9q2.Zt0b8...", "name": "fsn1-04", "tokenHash": "9b2e..."}

200 {"serverID": "8d3f...", "labels": {"pool": "large", "region": "fsn1"}}
```

In one transaction, the controller checks the join token, takes one of its
uses, creates the server with a new ID and the token's labels, and records
which join token and token hash it was created with.

Joining can be retried safely. If the answer is lost, or the agent crashes
before saving it, it asks again with the same join token and token hash and
gets the same server back, even when that used up the join token's last use,
until the join token expires or is deleted. Any other combination can't
recover it, so an agent whose join token file now holds a different token
makes a new server token for it. The controller never has a secret it could leak or would need to
send twice: it keeps only hashes.

Once its server ID is saved, the agent deletes the join token file, since it
won't need it again, and warns in its log if it can't.

Server names are unique, and are 1 to 63 lowercase letters, digits, dots
and hyphens, starting and ending with a letter or digit. Joining with the name of a server that exists fails,
even a lost one: a lost server may only be cut off from the controller, still
running jobs, and taking over its name would revoke it. To reuse a name,
delete the old server first (`ctl server delete`). A new server always gets a
new ID, and only the labels of the token it joined with.

## Connecting

```http
POST /agent/v1/connect
FCS-Run: 42.6f1c0e9a
{"agentVersion": "0.4.0"}

200 {"server": "fsn1-04", "reportInterval": "10s", "leaseDuration": "40s"}
```

A run is one start of the agent. It has a run number, which the agent adds
one to and saves in `<stateDir>/agent/run` (synced to disk) every time it
starts, and a random run ID. A random ID alone would only show that two runs
are different; the number shows which one is newer. The agent sends both with
every request, and reuses them when it retries.

| Connect from a run that, compared with the one the controller has, is | Controller |
|---|---|
| Newer (a higher number) | A new run. In one transaction, it records the run and moves every runner it had on that server to `stopping` (`agent-restarted`): the agent killed their microVMs when it started ([Agent](03-agent.md#starting-up)). Only then does the agent list its assignments, so it can't be handed a runner from before. |
| The same (number and ID) | A retry. Same answer, nothing changes. |
| Older, or the same number with another ID | `409 run_superseded`. Nothing changes. |

So a connect that was delayed in the network, from a process that has since
been replaced, can't end the newer process's runners.

Other requests carry the run too:

- From the current run: answered as usual.
- From a newer run than the controller knows: `409 reconnect_required`. The
  agent sends connect again with the same run, instead of exiting. This
  happens after the controller's database is restored from a backup taken
  before the agent last started; the microVMs the restored database doesn't
  know are then stopped
  ([Storage](05-storage.md#backups-restores-and-losing-the-database)).
- From an older run, or the same number with another ID:
  `409 run_superseded`.

A long poll checks the run and the server's token again when it wakes, before
it answers, so a poll that was waiting when its run was replaced or its
server deleted gets the error rather than assignments.

## Watching assignments

![How revisions keep an agent in step](../diagrams/watch.svg)

```http
GET /agent/v1/assignments?since=1840&wait=50s

200
{
  "revision": 1842,
  "full": false,
  "firecracker": {"version": "1.18.0"},
  "images": [
    {"reference": "ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04@sha256:3b1f...", "diskGiB": [40, 75]}
  ],
  "runners": [
    {
      "name": "fc-3f2a9c1d07be4e15",
      "revision": 1842,
      "scaleSet": "firecracker",
      "phase": "starting",
      "desired": "running",
      "image": "ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04@sha256:3b1f...",
      "vcpus": 4,
      "memoryMiB": 16384,
      "diskGiB": 75,
      "bootArgs": "",
      "stopIn": 21599,
      "jitConfig": "eyJk..."
    }
  ]
}
```

- A server's assignments are its runners from `starting` on. A runner the
  scheduler placed but that's still `registering` has no JIT config yet, so
  agents don't see it.
- `since=0`, the first request after connecting, returns every assignment
  that isn't `terminated`, with `"full": true`. The agent replaces what it
  knew, and stops microVMs that aren't in it.
- `since=N` returns the assignments whose revision is above `N`, terminated
  ones included, so the agent hears about every end. When there are none,
  the request waits up to `wait` (at most 55 seconds) for a change, then
  returns an empty list.
- The agent remembers `revision` and asks from there next time. Revisions
  start at 1, so `since=0` only ever asks for a full list; a full list at
  revision 0, from a controller that hasn't changed anything yet, makes the
  agent wait a few seconds before asking again, rather than ask in a loop.
- When the `FCS-Controller` instance ID changes, the controller has restarted,
  maybe from a backup with an older counter, so the agent asks with
  `since=0` again. A full list is small: one server's runners. It also asks
  for one when a status answer says `resync` ([Status](#status)).
- `images` and `firecracker` are small and always complete.
- `jitConfig` is only there while the runner is `starting` and the
  controller's JIT cache still has it. After a controller restart it may be
  missing; the agent leaves such a runner alone
  ([Failures](07-failures.md#the-controller-restarts)).
- `caCerts` comes with `jitConfig` when the scale set's `github` entry has a
  `caFile`: its PEM certificates, which the agent puts in the guest's
  metadata next to the JIT config
  ([Runner images](09-runner-images.md#the-metadata)). They aren't secret,
  but they're only sent while the runner is `starting`, so full lists stay
  small.
- `stopIn` is the seconds left until the runner's stop time, worked out when
  the controller writes the response, not when the request arrived, so a long
  poll's wait doesn't stretch it ([Agent](03-agent.md#stop-times-and-clocks)).
  It's `0` once the stop time has passed, and left out while the runner has
  none (`maxRunnerLifetime: 0`, until its job completes).
- A server has one watch at a time. A new poll from the same run ends the
  previous one at once: it answers with what's current, usually nothing.
  A controller that's shutting down ends every waiting poll at once the
  same way, so a restart doesn't wait 50 seconds for them. However a poll
  ends, it checks the server's token and run again before it answers.

How the controller answers, and why it can't skip a change:

1. Every transaction that changes what agents see (a runner's phase, desired
   state or stop time) takes the next value of a single counter row as its
   first statement, and stamps it on the rows it changes. Write transactions
   run one at a time, so they commit in revision order
   ([Storage](05-storage.md#revisions-and-conditional-updates)).
2. To answer, the controller reads the counter first (`C`), then the server's
   assignments with a revision above `since` (or all of them, for a full
   list), and returns `C` as the next `revision`. Everything at or below `C`
   was committed before the read, so it's in the answer. A row that changed
   after `C` was read comes too, as it is now, and may come again next time,
   which is harmless.
3. A runner that changed several times is sent once, as it is now. The agent
   only needs the latest state.
4. If there's nothing, the handler gives back its database connection and
   waits on the notifier, which fires after every commit that touches the
   server (and after image or Firecracker changes, for every server). A lost
   wake-up costs at most one `wait`.

There's no event log to fall behind, so no "revision too old" error.
Answering is one indexed query on `(server_id, revision)`. A gap the watch
can't see, such as a termination whose row the garbage collector deleted
while the agent was away for weeks, is caught by `resync` instead.

## Status

```http
PUT /agent/v1/status
FCS-Run: 42.6f1c0e9a
{
  "seq": 318,
  "observedController": "c41e7b...",
  "observedRevision": 1842,
  "agentTime": "2026-12-07T18:30:06.002Z",
  "agentVersion": "0.6.0",
  "host": {
    "os": "Ubuntu 24.04.3 LTS", "kernel": "6.8.0-88-generic", "cpus": 16, "memoryMiB": 128512,
    "network": {"dns": ["185.12.64.1", "185.12.64.2"], "allow": []},
    "allocatable": {"vcpus": 16, "memoryMiB": 124416, "diskGiB": 1580, "microVMs": 16384, "parallelLaunches": 4},
    "usage": {"cpuPercent": 41.5, "memoryUsedMiB": 70211, "diskFreeGiB": 812, "load1": 6.2},
    "firecracker": {"version": "1.18.0", "installed": ["1.18.0"]},
    "checks": [
      {"name": "kvm", "ok": true},
      {"name": "network", "ok": true},
      {"name": "disk", "ok": true, "message": "812 GiB free"}
    ]
  },
  "images": [
    {"digest": "sha256:3b1f...", "diskGiB": 75, "state": "ready"}
  ],
  "microVMs": [
    {"name": "fc-3f2a9c1d07be4e15", "state": "running", "listening": true, "since": "2026-12-07T18:30:05.9Z"},
    {"name": "fc-9be04a7c51d203aa", "state": "exited", "exit": "guest-reboot", "since": "2026-12-07T18:29:51Z"},
    {"name": "fc-12aa0b3e9f47c860", "state": "failed", "error": "copy root file system: no space left on device", "consoleTail": "..."},
    {"name": "fc-5b10e2d43c8e9f01", "state": "refused", "error": "needs 16384 MiB of memory, 9216 MiB free"}
  ]
}

200 {"done": ["fc-9be04a7c51d203aa"], "resync": false}
```

MicroVM states are `preparing` (taken, from the moment it arrives, even while
it waits for a launch slot), `booting`, `running` (with `listening` once the
runner is listening for jobs), `stopping`, `exited` (`exit` is
`guest-reboot`, `stopped` or `crashed`), `failed` (it never started; `error`
says why) and `refused` (the agent couldn't take it; `error` says why).

The report is the whole truth about the server, every time:

- **It's a consistent snapshot.** The agent applies each assignments response
  (taking or refusing every new runner) and moves its observed instance and
  revision in one step, under the lock the report is read under. So a report
  can't claim a revision without the runners that came with it. After a
  controller restart, the agent moves to the new instance only once it has
  applied that instance's full list.
- **It's ordered.** `seq` goes up by one with each report of a run. The
  controller accepts a report only if its `seq` is higher than the last one it
  accepted from that run, which it keeps in memory, and moves that mark
  before it writes anything. An older or repeated report, such as one a proxy
  delivered late, changes nothing and doesn't renew the lease.
- An accepted report renews the lease at once, before anything is written,
  so a report the controller can't store (a `503` while its disk is full)
  still shows the server is alive. The controller doesn't apply it later: the
  next report says everything again. Leases live in memory, and the server's
  last-seen time is written to the database at most every 30 seconds.
- The fleet compares the microVMs with the runners it placed there, as the
  table in [Controller](02-controller.md#servers) describes. A runner missing
  from a report only counts as gone if `observedController` is this
  controller's instance ID and `observedRevision` is at least the revision at
  which the runner was assigned. That covers a runner placed a moment ago, a
  report the agent wrote before it read its latest assignments, and a
  database restored from a backup, whose counter is lower than revisions the
  agent saw before.
- Host facts, checks and images replace the previous ones. They're written to
  the database when they change, and sampled for metrics every minute.
- The answer lists, in `done`, the reported microVMs that have ended
  (`exited`, `failed` or `refused`, and cleaned up) and that the controller
  has finished with: their runners are `terminated`, or it doesn't know them.
  The agent stops reporting those, once their console tail, if any, has been
  delivered, so a runner row deleted by the retention rules can't make an
  agent report an exit forever. A microVM that's still running is never in
  `done`.
- The answer sets `resync` when the report lists a microVM that isn't over
  (`preparing`, `booting` or `running`) that the controller doesn't expect
  there: one it doesn't know, has terminated, or placed on another server.
  The agent's next poll asks for a full list, which doesn't include it, so
  the agent cancels it before it boots, or stops it.

Diagnostics, `error` and `consoleTail`, are cleaned by the agent: valid UTF-8,
no NUL bytes, no control characters other than newlines and tabs, and no
terminal escape sequences. The controller checks them again, and stores them
apart from the report's other changes, so a diagnostic it can't store never
fails a report. Each error and console tail is delivered once: it goes with the next
report that has room for it in the diagnostics budget, until a report that
includes it is accepted, and later reports leave it out. The agent stops
reporting a microVM listed in `done` only once both are delivered.

If a report is lost, the next one, 10 seconds later, says everything again.

## Limits

| What | Limit | Beyond it |
|---|---|---|
| A join or connect request | 16 KiB | `413` |
| A status report | 4 MiB, room for tens of thousands of microVMs | `413` |
| `host` in a report: facts and checks | 64 KiB | `413` |
| `images` in a report | 256 KiB | `413` |
| `error`, per microVM | 1 KiB | The agent cuts it. |
| `consoleTail`, per microVM | 16 KiB | The agent cuts it. |
| Diagnostics in one report | 256 KiB | The agent sends the rest with later reports. |
| Reports per server | 1 a second, averaged over 10 seconds | `429` with `Retry-After` |
| Long polls per server | 1 | The older one ends at once. |
| Join attempts per address | 10 a minute | `429` with `Retry-After` |
| Any request but a long poll's wait | 15 seconds of handling | `503` |

The agent never leaves microVMs out of a report to make it fit: diagnostics
go first. The controller rejects a report that's too big or doesn't parse as a
whole, and never applies part of one or reads one it can't parse as an empty
server. After a `413`, the agent's next report has no diagnostics. The limits
on `host` and `images` are far above what a working agent sends (a few
hundred bytes per image), so a report over them comes from a broken or
hostile agent, and its server goes not ready.

## Errors and retries

The controller says why it refuses something with a code in the body, such as
`{"error": "run_superseded"}`. The agent only stops microVMs on one of the
codes below; a bare status code without one, as a proxy or a load balancer
might return, is retried like a network error.

| Answer | Agent does |
|---|---|
| Network error, timeout, `5xx`, or any `4xx` without a code below | Retries with backoff: 1 second, doubling to 30, with jitter. Its microVMs keep running and everything carries on locally ([Agent](03-agent.md#when-the-controller-is-unreachable)). |
| `401 identity_revoked` | The server was deleted (`ctl server delete`), or the controller's database doesn't have it. The agent stops its microVMs and exits with a status that systemd won't restart (`RestartPreventExitStatus`). Join again with a new token. |
| `409 run_superseded` | A newer run connected as this server: another process, or another machine with a copy of this state directory. The agent stops its microVMs and exits without restarting, so two machines sharing an identity stop rather than take turns. The controller shows the problem on the server's page. |
| `409 reconnect_required` | Sends connect again with the same run. Nothing is stopped. |
| `413` | Sends its next report without diagnostics. |
| `429` | Waits as `Retry-After` says, for that request and the ones like it: a change doesn't hurry the next report. |
| `403 join_refused` or `409 name_taken` on join | The join token is unknown, expired or used up, or another server has the name. The agent exits with the error; a retry can't fix either ([Joining](#joining)). |
| `426 version_unsupported` on connect or a report | The controller doesn't support this agent's version; the message says which ones it does, and which side to upgrade. The agent keeps its microVMs and retries every minute, so upgrading either side fixes it. |

Timeouts: the agent's HTTP client allows 70 seconds for a long poll and 15 for
other requests.

## Versions

The path carries the protocol version (`/agent/v1`). Within `v1`, changes are
additions only, and both sides ignore fields they don't know. The controller
supports agents of its own minor version and the one before, in the same
major version, so upgrades go controller first, then servers a few at a
time, each drained first, one minor version at a time
([Controller](02-controller.md#installing-and-upgrading)). Versions are
release tags such as `v0.3.1`. It answers an agent of any other version
with `426 version_unsupported` and `Retry-After: 60`, on connect and on
every report, since a run that connected before the controller was upgraded
doesn't connect again. The server then stops reporting, so it becomes not
ready and, after 5 minutes, lost. Builds that aren't releases, such as `dev`
or a commit, are exempt on either side.
