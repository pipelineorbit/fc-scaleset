# Migration and plan

How an existing single-server install moves to the controller and agent, how
the code is laid out, the order to build it in, and what's still open.

## Migrating from the single service

The controller and agent replace the removed single service. A
single-service install becomes an all-in-one installation: a controller and
an agent on the same machine.

1. Finish existing work, then stop and disable every old service:
   `sudo systemctl disable --now fc-scaleset.service`. A clean
   stop removes its runners from GitHub. `/var/lib/fc-scaleset/runners` should
   then be empty; any file left there is a runner to remove in GitHub's
   settings. The controller doesn't import that journal; preserve remaining
   records until cleanup is confirmed. Remove any extra per-scale-set units
   from active/enabled service too. The installer refuses an active or
   enabled legacy `fc-scaleset.service`.
2. Build the dashboard and binary from a trusted checkout:

   ```sh
   (cd web && npm ci && npm run build)
   CGO_ENABLED=0 go build -trimpath -tags ui -o bin/fc-scaleset .
   sudo host/install.sh all-in-one --binary ./bin/fc-scaleset --no-start
   ```

   It installs the controller and an agent without starting them
   ([Controller](02-controller.md#installing-and-upgrading)). The agent uses
   `/var/lib/fc-scaleset`; do not discard its new persistent identity when
   cleaning up old images or journals.
3. Write the scale set into `/etc/fc-scaleset/controller.yaml` and the
   server's settings into `/etc/fc-scaleset/agent.yaml` from the old env
   file (table below), then run the installer again without `--no-start`:
   that starts the controller, makes the agent's join-token file and starts
   the agent, joined over `https://127.0.0.1:8443`. Agent settings must be in
   place first: a controller reload doesn't apply them, and the agent's
   identity stays in the state directory it joined with. An image pinned by
   digest in the env file has to be a build that meets the runner contract: older
   builds of fc-runner-images lack the declared sizes and the listening line,
   so the controller won't roll them out
   ([Runner images](09-runner-images.md#how-fc-scaleset-checks-an-image)).
   Pin a newer build, or use the tag.
4. The controller finds the existing scale set on GitHub by name and runner
   group and reuses it, as the service did on every start.

Several legacy services on one server become one agent and several entries
in `scaleSets`. Extra state directories, tap prefixes, subnets and UID
ranges are no longer needed, but remove their leftovers only after confirming
no process or registration still uses them.

Several servers that each ran the old service can share one controller.
Install the first with `host/install.sh all-in-one --controller
https://HOST:8443`, or open it later
([Installing](/guide/install#opening-an-existing-all-in-one)), and the others
with `host/install.sh agent` and a join token from it. A separate controller
is better once the fleet grows ([Overview](01-overview.md#where-it-runs)).

| Old flag | Now |
|---|---|
| `--url`, `--name`, `--labels`, `--runner-group` | Scale set `url`, `name`, `labels`, `runnerGroup` |
| `--min-runners`, `--max-runners` | Scale set `minRunners`, `maxRunners`. `maxRunners` no longer limits a server; its capacity does. |
| `--idle-timeout`, `--max-runner-lifetime` | Scale set `idleTimeout`, `maxRunnerLifetime` |
| `--app-client-id`, `--app-installation-id`, `--app-private-key-file`, `--token`, `GITHUB_TOKEN` | A `github` entry (`app` or `tokenFile`), named by the scale set's `github`. `--app-private-key` (the key itself) has no equivalent: keys stay in files. |
| `--image`, `--vcpus`, `--memory-mib`, `--disk-gib`, `--boot-args` | Scale set `image`, `vcpus`, `memoryMiB`, `diskGiB`, `bootArgs` |
| `--state-dir`, `--subnet`, `--tap-prefix`, `--jail-uid-base`, `--dns` | Agent config `stateDir`, `network.subnet`, `network.tapPrefix`, `jailUIDBase`, `network.dns` |
| `--firecracker`, `--jailer` | Agent config `firecracker.firecrackerBin`, `firecracker.jailerBin`; by default the agent installs the release the controller pins |
| `--log-level`, `--log-format` | The same flags on `fc-scaleset controller` and `fc-scaleset agent` |
| `fc-scaleset delete` | `fc-scaleset ctl scaleset delete` |
| `fc-scaleset smoke`, `fc-scaleset image pull` | Standalone commands remain. Smoke needs explicit paths to agent-installed Firecracker and jailer; drain and stop the agent and apply its network rules first, never beside a running agent. |
| Legacy setup script and network service hook | `host/install.sh agent`; the agent applies the [network rules](03-agent.md#network-rules) itself. `host/network-up` remains a standalone test reference, not a service dependency. |

## Code layout

```text
main.go                    commands: controller, agent, ctl, smoke, image
internal/controller/       config, supervisor, scale set workers, scheduler, fleet, notifier, JIT cache
internal/agent/            start-up, loops, host setup, microVM manager
internal/agentapi/         the protocol's request and response types, and the agent's client
internal/store/            queries, migrations, generated code, the Store
internal/web/              Chi handlers: UI, JSON API, /metrics
internal/firecracker/      jailer and Firecracker API
internal/network/          tap devices and network slots
internal/image/            OCI artifacts and root file system preparation
web/                       the React app
docs/                      these documents
```

The single-service code moved as follows (historical migration map):

| Legacy code | Controller/agent implementation |
|---|---|
| `internal/firecracker` | Used by the agent, with changes. A microVM's size, boot arguments and Firecracker binaries move from the launcher's `Config` to each microVM's `Spec`, since one agent runs several shapes and, during an upgrade, two Firecracker releases. The console tail comes from a 16 KiB buffer in memory, since the log file stops at 32 MiB, and nothing reading the console may block or fail. |
| `internal/image` | Used by the agent, with changes. `Prune` keeps a set of images, every one the assignments list or a microVM uses, rather than one. `Prepare` uses a temporary file of its own for each call, and runs its commands as the unprivileged `fcs-image` user. A pull checks the artifact type against the contract versions it knows, and stops when a part decompresses to more than the image declares. The image info layer becomes optional. A new `Push` makes the artifact from a directory, for `image push`, and the controller uses the manifest checks too ([Runner images](09-runner-images.md#how-fc-scaleset-checks-an-image)). |
| `internal/network` | Used by the agent as it is. |
| `scaler.go` | Split. Acquiring jobs, the desired count, early-exit accounting, JIT configs and removing runners go to the scale set worker. Booting, stop grace and stopping after a job go to the agent, driven by stop times. Its tests move with each part. |
| `host.go` | The agent's host setup and launcher. |
| `journal.go` | Replaced by the `runners` table and its `registration` column. |
| `config.go`, `main.go` | The two config files, and the new commands. |
| `host/network-up` | The agent owns the production rules in [Agent](03-agent.md#network-rules). [host/test-network-up.sh](../../host/test-network-up.sh) tests both the retained standalone reference and agent-generated rules. |
| `versions.env` | Pins the Firecracker release hashes agents know and sqlc's version. |

## Build order

This is the completed implementation order; the
[roadmap](../guide/roadmap.md) tracks the release steps in more detail.
Each step ends with something that runs and is tested. Foundations include
source-address isolation, pinned Firecracker hashes and fc-runner-images'
`fc-runner: listening` console line. Later work remains under
[Open questions](#open-questions).

1. **Store**: schema, queries, migrations, and the tests that run every
   query.
2. **Agent and protocol**: join, connect, watch and status against a fake
   controller; the agent's host setup, network rules, image sync and microVM
   loop, on the changed `internal/firecracker` and `internal/image`, with
   `network.allow`. `smoke` keeps working throughout; `image push` and
   `image pull --dir` are added. In fc-runner-images, `build.sh push` adds the
   `vnd.pipelineorbit.firecracker.uncompressed-size` annotation to each layer
   ([Agent](03-agent.md#images)), `fc-runner` trusts `runner.caCerts`, and
   the README's boot contract section points to
   [Runner images](09-runner-images.md) instead of restating it.
3. **Controller core**: config, scale set workers (with `caFile`),
   scheduler, fleet, JIT cache, and the image check before a rollout. End to
   end on one server with a real scale set.
4. **Failures and operations**: leases, lost servers, breakers, restart
   reconciliation, drain and cordon, `ctl`, config reload. A test for every
   case in [Failures](07-failures.md).
5. **Web**: JSON API, the React app, stats, Prometheus.
6. **Release** (roadmap Step 7): local-binary `host/install.sh`
   (`all-in-one`, optionally open to other servers with `--controller`;
   `controller`; and `agent`), systemd units, the daily backup timer and
   maintenance commands, tagged Linux amd64 archives with the UI embedded,
   updated installation guides, and the single service removed. No installer
   release downloads or automatic restarts of active services. Releases are
   versioned, immutable and carry a build provenance attestation, which
   `gh attestation verify` and `get.sh` check. Still later: reproducible
   builds, so anyone can rebuild a tag and compare.

## Testing

- **Unit tests with fakes**: GitHub, Firecracker's API and the
  registry. No KVM, root or credentials needed.
- **Store**: every query run against a real SQLite database.
- **Controller**: a fake GitHub behind the small interfaces the worker uses
  (the listener's client, and the JIT, remove and lookup calls), and fake
  agents that speak the real protocol in-process. Each failure in
  [Failures](07-failures.md) gets a test: a lost report, a restart mid-way, a
  server that goes away, a `409` session. So does each case below, where the
  design has to get ordering or timing right:

  | Case | Passes when |
  |---|---|
  | A connect's answer is lost, and its retry arrives after a newer run has connected, with a long poll still waiting. | The newer run keeps its runners and lease; the old run changes nothing and gets no JIT config. |
  | Two reports from one run arrive out of order; a report is taken while a new runner is being assigned; a second server reports at the same time. | The newer facts win, the late report doesn't renew the lease, the new runner isn't taken for a missing one, and the other server's runners are untouched. |
  | Two servers race for a join token's last use, and the winner's answer is lost. | One server is created; the winner's retry gets the same server; the other gets nothing. |
  | Retention shorter than a runner's lifetime, the runner's row collected, and the agent comes back with its old cursor. | The agent's next report gets `resync`, the full list doesn't have the runner, and the agent stops it without booting it again. |
  | 50 servers holding long polls, healthy reports flowing, and one report over the size limit. | Healthy leases renew within 40 seconds; the rejected report changes nothing; that server's next report, without diagnostics, gets through. |
  | A short job ends, and its microVM exits, before `JobStarted` arrives. | The exit counts toward the breakers at once, and when `JobStarted` arrives the runner ends as `completed`, not as an early exit, and its failure is taken back. |
  | The listener is down for 3 minutes while jobs end on two servers. | When the job messages arrive, those runners end as `completed`, their failures are taken back, and no breaker stays open. |
  | An image whose runner exits as soon as it boots, on three servers. | The scale set stops on each server after three exits and everywhere once two servers have stopped it, without a burst of replacements meanwhile; a runner that listens closes its server's breaker, on probation, and the scale set is placed everywhere again once fewer than two are open. |
  | A runner on a lost server takes a job just before the server comes back. | GitHub refuses its removal, the runner stays, becomes `busy`, and its job finishes. |
  | A database restored from before a server was deleted. | The deleted server's token doesn't work after the restore. |
  | A backup restored on a new machine, with an empty state directory. | Agents that joined before the backup connect without joining again. |
  | The controller's disk is full for 10 minutes while servers report. | No server is declared lost, and once writes work again the next reports bring the database up to date. |
  | A report with oversized host facts, and an agent that keeps a runner past its stop time. | The report gets `413` and changes nothing; the runner ends as `lifetime` 5 minutes after its stop time, counted against the server. |
  | A server's clock is set an hour back while its runners run. | They stop at their stop times, not an hour late. |
- **Agent**: a fake launcher and a fake controller.
- **Other GitHubs and images**: a fake GitHub on a GHE.com-style host and on
  a GHES-style one, with a certificate from a test CA that the worker
  accepts only with `caFile`. A tag that moves to a container image, or to
  an image too big for `diskGiB`, never rolls out. An agent that doesn't know
  an image's contract version reports it `failed` and gets none of its
  runners. `image push`, then `image pull --dir`, gives back the same files.
  `host/test-network-up.sh` checks that an allowed address is reachable
  through a second interface, with Docker's forward policy set to drop; that
  an entry with a port opens only that port; that other private addresses,
  the controller, the host and a port Docker publishes on it aren't
  reachable; and that an entry covering the guests' subnet or link-local,
  put straight into the template past validation, still opens neither. In fc-runner-images, `fc-runner-test.sh`
  checks that `caCerts` lands in the system store and in the runner's
  `NODE_EXTRA_CA_CERTS`.
- **CI on a KVM runner**: besides the smoke job, a controller and an
  agent on one GitHub-hosted runner, under their systemd units, run a job
  from a test repository on a scale set of their own in a test
  organization, booting the published image, and stop leaving no microVM,
  tap device or jail behind ([host/test-e2e.sh](../../host/test-e2e.sh)).
  The credentials are in the `e2e` environment, which forks' pull requests
  don't get.
- **By hand**: a real scale set on a test repository, as during the first
  implementation.

## Open questions

- Should the UI get buttons for cordon, drain and pause, now that it has a
  password? The API would then need CSRF tokens.
- When the fleet is full, should some scale sets go first (priorities or
  quotas)? For now scale sets take turns, oldest pending runner first within
  each.
- A standby controller. It would need a shared database, so PostgreSQL first
  ([Storage](05-storage.md#postgresql-later)), a lock or lease the standby can
  wait on, with a fencing check on every write, and patience: taking over a
  scale set waits for GitHub to expire the old message session.
- Keeping microVMs across agent restarts, by finding their Firecracker
  processes and API sockets again from their jails.
- Full console logs in the UI: agents have no open port, so the controller
  would ask over the watch and the agent would upload.
- Preparing a runner's jail while it's still `registering`, to take the root
  file system copy out of the boot time on ext4.
- arm64 servers, which need arm64 images and Firecracker builds.
- PostgreSQL, if people need it ([Storage](05-storage.md#postgresql-later)).
- Disk overcommit: the default (1) sets each runner's whole disk aside, which
  is safe but may leave room unused on servers whose jobs write little.
- Rotating a server's token without deleting the server, which stops its
  microVMs. For now a token is rotated by draining, deleting and joining the
  server again.
- Limits on what one microVM can take from its neighbors: cgroups for the
  microVMs, with room kept back for the host, and Firecracker's rate limiters
  for disk and network.
- Rolling a new image out to a few servers first, rather than to every server
  at once. For now, pin digests to choose when a build reaches a pool.
- Keeping room for a large runner that's waiting while smaller ones keep
  taking the space it needs. For now, give large shapes servers of their own.
- Proxy settings for guests, sent in the metadata as `caCerts` is, so the
  stock images work where jobs must use a proxy.
- `network.allow` entries for some scale sets only, rather than every guest
  on the server.
- A sweep for registrations nobody tracks any more (after a lost database),
  instead of waiting for GitHub to remove them. The scaleset client has no
  call to list a scale set's runners, so it would need the REST API.
