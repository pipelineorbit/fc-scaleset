# Installing and operating servers

An installation has one controller and one agent per runner server. A single
server can run both. The controller runs as the `fc-scaleset` system user,
without KVM or root. Agents run as root on x86_64 Linux with KVM and cgroup v2.
One agent runs runners for many scale sets.

Ubuntu 24.04 and Debian 12 are suitable. On a Hetzner dedicated server,
install either with `installimage`; the default RAID 1 is fine for the OS.
Prefer a reflink-capable file system for guest disks (see
[Storage and sizing](#storage-and-sizing)).

## Build or unpack

Build from a trusted checkout, with Go at the version in
[go.mod](../go.mod) and Node.js 20 or newer:

```sh
(cd web && npm ci && npm run build)
CGO_ENABLED=0 go build -trimpath -tags ui -o bin/fc-scaleset .
```

Build on Linux, or add `GOOS=linux GOARCH=amd64` to the Go command.
The release workflow builds and tests on pull requests, `v*` tag pushes and
manual runs. It uploads `fc-scaleset-linux-amd64.tar.gz` and `SHA256SUMS` as
workflow artifacts; only `v*` tags publish them as a GitHub release.
The archive contains the UI-embedded Linux amd64 binary, `versions.env`,
the installer, units, backup helper,
[controller.yaml.example](controller.yaml.example),
[agent.yaml.example](agent.yaml.example), and the root and host READMEs.
In an extracted archive, the binary's default location
is `../fc-scaleset` relative to `host/install.sh`. From a checkout, pass
`--binary ./bin/fc-scaleset`.

The installer never downloads a release. A checksum downloaded alongside
an archive doesn't independently establish trust; build from a reviewed
checkout if that is your trust path.

## Install

Run the installer as root on the target Linux host.

### One server

```sh
sudo host/install.sh one-server --binary ./bin/fc-scaleset
```

This installs both services, listens at `127.0.0.1:8443` by default, creates
a short-lived join token over the admin socket and joins the local agent.
There is no token to copy. Configure your scale sets and credential files
after installation.

`one-server` accepts a fresh host or an existing install with both
`controller.yaml` and `agent.yaml`. It refuses partial installs: to add an
agent beside a standalone controller, use `install.sh agent` with that
controller's URL and a join-token file. To add a controller to an agent
host, use the explicit controller role; the installer does not move the
existing agent to that controller or replace its identity.

### Standalone controller

```sh
sudo host/install.sh controller --binary ./bin/fc-scaleset \
  --controller https://ctl.example.com:8443
```

A fresh standalone install requires `--controller`: this is the HTTPS URL
agents use, not a listen address. The default listen address is `:8443`.
Restrict inbound access to agent networks; expose the optional web listener
only where operators need it. Agents need no inbound ports.

### Agent

On the controller, make a short-lived join token:

```sh
sudo sh -c 'umask 077; fc-scaleset ctl join-token create --uses 1 --ttl 1h > ./token'
```

Save it in a root-owned mode-0600 file and transfer it privately to the new server.
On that server:

```sh
sudo host/install.sh agent --binary ./bin/fc-scaleset \
  --controller https://ctl.example.com:8443 --join-token-file ./token
```

Add `--ca-file ./ca.pem` for an operator-provided CA when needed. The
controller's built-in CA is carried in its join token. The agent deletes
its installed join-token file after joining; remove any source copy too.
Never put tokens in command-line arguments, logs or machine images.

The agent installer checks the architecture, KVM and cgroup v2, installs
`nftables`, `e2fsprogs`, `iproute2`, `curl` and `ca-certificates`, and creates
the unprivileged `fcs-image` user. The agent later installs the controller's
pinned Firecracker release under
`<stateDir>/bin/firecracker-VERSION/{firecracker,jailer}`, checking the
download against a hash built into the binary, not one fetched beside it.

### Staging and reruns

`--no-start` installs files without starting services. Use it to edit
configuration and place credential files before starting. To finish a
staged one-server install, run `install.sh one-server` again without
`--no-start`: it starts the controller, writes a short-lived join token to
the `joinTokenFile` that `agent.yaml` names (unless the agent already has
an identity), and starts the agent.

Reruns install the binary and units, preserve existing configuration,
credentials and state, and enable/start inactive services only. They do
**not** restart active services. Review config examples for new options.
For reruns, pass the role and `--binary` only; connection options are for
fresh installs and are refused when configuration already exists.
The installer refuses symlink destinations and refuses to coexist with an
active or enabled old `fc-scaleset.service`; migrate first.

## Configuration and services

| Path or unit | Purpose |
|---|---|
| `/etc/fc-scaleset/controller.yaml` | GitHub credential paths, scale sets, agent listener, optional web UI |
| `/etc/fc-scaleset/agent.yaml` | Controller URL, server storage, network and capacity settings |
| `/var/lib/fc-scaleset-controller` | SQLite database, CA key and backups; owned by `fc-scaleset`, mode 0700 |
| `/var/lib/fc-scaleset` | Agent identity, images, jails and logs |
| `/run/fc-scaleset-controller/controller.sock` | Local admin socket for `ctl` |
| `fc-scaleset-controller.service` | Unprivileged controller |
| `fc-scaleset-agent.service` | Root agent |
| `fc-scaleset-backup.service`, `fc-scaleset-backup.timer` | Daily controller backup |

The [controller guide](https://pipelineorbit.github.io/fc-scaleset/guide/controller)
and [agent guide](https://pipelineorbit.github.io/fc-scaleset/guide/agent)
describe every configuration setting. Keep GitHub keys and tokens in
separate mode-0600 files readable only by the controller user; the YAML
holds paths, never secret values. The controller unit uses
`DOCKER_CONFIG=/etc/fc-scaleset/docker` for private registry credentials.
Agents pulling private images need their own registry access as well.
The installer generates fresh configurations from the packaged examples
and preserves existing files. When using the commented GitHub and scale set
examples, replace the empty `github: []` and `scaleSets: []` entries rather
than adding duplicate keys.

```sh
sudo systemctl reload fc-scaleset-controller
sudo fc-scaleset ctl status
sudo journalctl -u fc-scaleset-controller -u fc-scaleset-agent -f
```

Reload validates changes before applying them. Check `ctl status` and logs:
the signal itself doesn't prove the configuration was accepted. Listener
addresses and state directory changes require a restart. Agent changes
require draining and restarting that agent.

## Upgrades

1. Back up the controller and copy the backup off the host.
2. Install the new controller binary and units, then explicitly restart
   `fc-scaleset-controller`. Migrations back up the database before changing
   its schema; a binary that is older than the schema refuses to start.
   For an existing standalone install, use
   `sudo host/install.sh controller --binary ./bin/fc-scaleset`, without
   repeating `--controller`.
3. Upgrade agents **one at a time**. On the controller:

   ```sh
   sudo fc-scaleset ctl server drain <server> --wait --timeout 2h
   ```

4. On that server, run
   `sudo host/install.sh agent --binary ./bin/fc-scaleset`, without repeating
   connection or token options, then explicitly restart
   `fc-scaleset-agent`. On the controller, confirm it is ready and run
   `sudo fc-scaleset ctl server uncordon <server>`.
5. Raise `firecracker.version` only after every agent knows that release.

An agent restart stops every microVM it runs, busy ones included. The
installer deliberately doesn't restart active services. A one-server
upgrade still follows controller-first order and drains its agent.

## Backups and restore

The backup timer writes daily consistent SQLite copies and retains seven
`daily-*.db` files. It does not prune migration or manual backups. Backups
include the controller's CA private key: protect them like credentials,
keep them mode 0600, and copy them off the machine.

Maintenance commands use `--state-dir`, **not** `--config`, and default to
`/var/lib/fc-scaleset-controller`. Run them as `fc-scaleset`: restore
refuses any other user, and the backup it reads must be readable by
`fc-scaleset`:

```sh
sudo -u fc-scaleset fc-scaleset controller backup \
  --state-dir /var/lib/fc-scaleset-controller /var/lib/fc-scaleset-controller/backups/manual.db
sudo -u fc-scaleset fc-scaleset controller migrate status \
  --state-dir /var/lib/fc-scaleset-controller
# Stop the controller before restoring:
sudo systemctl stop fc-scaleset-controller
sudo -u fc-scaleset fc-scaleset controller restore \
  --state-dir /var/lib/fc-scaleset-controller /path/to/backup.db
sudo systemctl start fc-scaleset-controller
```

The timer uses the default state directory; changing `controller.yaml`
does not change its target. For a custom directory, use
`sudo systemctl edit fc-scaleset-backup.service`:

```ini
[Service]
ExecStart=
ExecStart=/usr/local/libexec/fc-scaleset/backup --state-dir /srv/fc-scaleset-controller
ReadWritePaths=/srv/fc-scaleset-controller
```

Create that directory with owner `fc-scaleset` and mode 0700, and update the
controller unit's write permissions too. Run `systemctl daemon-reload` and
test with `sudo systemctl start fc-scaleset-backup.service`. Keep backups
outside world-readable parent directories.

Restore preserves a safety copy of the current database, clears UI sessions
and join tokens, and carries forward server revocations from a readable
current database by server ID and token hash, not reusable server name.
If the current database is missing or unreadable, restore requires an explicit decision
about the backup's server identities. Read the
[restore procedure](https://pipelineorbit.github.io/fc-scaleset/design/05-storage#backups-restores-and-losing-the-database)
before proceeding. Jobs and server joins after a backup can be lost.

Agent identity in `<stateDir>/agent/` is **not disposable**. Don't delete it
when pruning images, clone it to another server, or include it in machine
images. Moving scratch disks must preserve identity and permissions.

## Migrating an old single-service install

Drain or finish existing work, then stop and disable the old service:

```sh
sudo systemctl disable --now fc-scaleset.service
```

Check any remaining runner records in `/var/lib/fc-scaleset/runners` and
remove their registrations in GitHub if needed. The new controller does
not import that old cleanup journal. Keep the records until cleanup is
confirmed. Translate the old env file into controller and agent YAML,
then use the one-server installer. See the
[migration table](https://pipelineorbit.github.io/fc-scaleset/design/11-migration-and-plan#migrating-from-the-single-service).
Several old per-scale-set services become one agent and several
`scaleSets` entries. Stop and disable every old unit before installation.

The old `setup.sh`, `fc-scaleset.service` and env-file example are removed.
`network-up` remains a standalone test reference, not a production service
dependency; the agent applies its own network rules.

## Networking

Each microVM gets a tap device and a /30 subnet. The agent enables forwarding,
applies NAT and its own `inet fc_scaleset` nftables table, and restores the
rules periodically and before boots. Do not run `network-up` alongside it.
Guests have IPv4 only.

Guests cannot reach the host, other microVMs, link-local ranges, the
controller or port 25, or spoof another source address. Private ranges are
blocked unless the operator grants specific destinations in
`network.allow`. Exceptions cannot open the always-blocked destinations.
Keep exceptions narrow, with ports, and never allow a proxy that exposes
more of your network. See
[network rules](https://pipelineorbit.github.io/fc-scaleset/design/03-agent#network-rules).

On a stateless provider firewall, allow replies to outbound connections for
the host and NATed guests. On a separate controller, also allow the agents
to reach its API. Never bridge guest MAC addresses onto a provider uplink.

To inspect rules or test them in isolated network namespaces:

```sh
sudo nft list table inet fc_scaleset
go build -o fc-scaleset .
sudo host/test-network-up.sh --agent ./fc-scaleset
```

## Storage and sizing

Keep the controller database on local persistent disk, not a network file
system. It and the agent's identity must survive reboots and upgrades.
Images and prepared root file systems can be recreated, but agent state as
a whole cannot safely be discarded.

For guest disks, XFS with reflinks or btrfs makes root file system copies
cheap: blocks are shared until written. On ext4, sparse copies still copy
the image's data and concurrent boots compete for disk bandwidth. Drain
and stop the agent before moving its state onto another volume; preserve
the complete state directory, including identity, ownership and modes.
Do not format or mount over a live state directory.

Size for the sum of active guests' memory and disk, plus room for the host,
images and preparation. The agent reserves host capacity and reports what
is allocatable. vCPUs can be overcommitted at the cost of slower jobs.
`maxRunners` limits each scale set across the fleet, not the number of
microVMs on a particular server.

## Smoke test

After an agent has installed Firecracker, drain and stop it before using
the standalone smoke command. Never run smoke beside a running agent: the
guests' rules cover one tap prefix, and applying rules for another replaces
the agent's. Smoke doesn't automatically find agent-managed binaries.
For the installed version, replace `VERSION` below:

```sh
sudo fc-scaleset smoke \
  --firecracker /var/lib/fc-scaleset/bin/firecracker-VERSION/firecracker \
  --jailer /var/lib/fc-scaleset/bin/firecracker-VERSION/jailer
```

With the agent stopped, apply its network rules before running smoke:
`sudo fc-scaleset agent network apply`. The retained `network-up` helper is
for standalone tests only.

## Troubleshooting

- `sudo fc-scaleset ctl status`: fleet health, scale sets and recent problems.
- `journalctl -u fc-scaleset-controller`: GitHub, scheduling, reload and database errors.
- `journalctl -u fc-scaleset-agent`: host checks, pulls and microVM lifecycle.
- `<stateDir>/logs/`: guest console and Firecracker logs, bounded and retained
  for seven days. Treat guest output as untrusted.
- Agent exit 3: identity revoked; deliberately rejoin with a new token.
  Exit 4: another process used this identity; stop the other copy.
  Neither status is automatically restarted by systemd.
