# Operating

What to do once fc-scaleset is [installed](./install): change its
configuration, upgrade, back up and restore the controller, and look after
the servers' networks and disks. [The controller](./controller) covers
servers, scale sets and runners day to day: draining, pausing, removing.

## Changing configuration

The controller re-reads `/etc/fc-scaleset/controller.yaml` on reload:

```sh
sudoedit /etc/fc-scaleset/controller.yaml
sudo systemctl reload fc-scaleset-controller
sudo fc-scaleset ctl status
```

A reload checks everything before it changes anything, and a rejected one
keeps the old configuration. `systemctl reload` only sends the signal: the
outcome is in `ctl status`, under recent problems, and in
`journalctl -u fc-scaleset-controller`. Listener addresses, `stateDir`, and
turning the web UI on or off need a restart. [What a reload
changes](./controller#configuration) lists the rest.

The agent doesn't reload yet
([issue 41](https://github.com/pipelineorbit/fc-scaleset/issues/41)). To
change `agent.yaml`, drain the server, restart its agent, and uncordon it:

```sh
sudo fc-scaleset ctl server drain fsn1-01 --wait --timeout 2h   # on the controller
sudo systemctl restart fc-scaleset-agent                         # on the server
sudo fc-scaleset ctl server uncordon fsn1-01                     # on the controller, once it's ready
```

Restarting an agent stops every microVM it runs, busy ones too, which is why
the server is drained first.

## Upgrades

Upgrade one minor version at a time, such as v0.2 to v0.3 rather than v0.2
to v0.4: the controller first, then the agents one at a time. A controller
supports agents of its own minor version and the one before. It refuses
others, and after 5 minutes their servers count as lost. The installer
never restarts a running service, so each restart below is deliberate.

On each machine, download and check the new release, and run the installer
from its folder ([Get a release](./install#get-a-release)). From a checkout
you built, add `--binary ./bin/fc-scaleset`.

1. **Back up the controller** and copy the backup off the host
   ([Backups](#backups)).
2. **Upgrade the controller.** Install the new binary and units, then
   restart it:

   ```sh
   sudo host/install.sh controller
   sudo systemctl restart fc-scaleset-controller
   sudo fc-scaleset ctl status
   ```

   Before it changes anything, the installer says which version it
   replaces, checks `controller.yaml` with the new binary as the
   controller's user, and says whether the restart migrates the database.
   It refuses a version older than the installed one
   ([Rolling back](#rolling-back)), and warns if the upgrade skips a minor
   version. Don't repeat `--controller`. If the new version changes the
   database schema, the controller backs the database up before migrating
   it.
3. **Upgrade each agent, one at a time.** Drain the server on the
   controller:

   ```sh
   sudo fc-scaleset ctl server drain fsn1-01 --wait --timeout 2h
   ```

   On the server, install and restart:

   ```sh
   sudo host/install.sh agent
   sudo systemctl restart fc-scaleset-agent
   ```

   Back on the controller, wait for `ctl servers` to show it `ready` with
   the new `VERSION`, then `sudo fc-scaleset ctl server uncordon fsn1-01`.
4. **Raise `firecracker.version`** in `controller.yaml` to the release
   `versions.env` pins, once every agent runs the new version. Each build
   knows that release and the one pinned before it, so until then the
   controller keeps accepting the old `firecracker.version` and the agents
   keep installing it.

On an all-in-one server, follow the same order: `install.sh all-in-one`,
restart the controller, drain the server, restart the agent, uncordon. Agents on
other servers that joined it follow step 3, one at a time.

## Rolling back

Roll back in the reverse order: the agents first, then the controller. A
controller refuses agents of a newer minor version than its own. If you
raised `firecracker.version`, lower it first: the older agents may not know
the new release.

For each agent, drain the server, install the older binary with
`--allow-downgrade`, restart the agent and uncordon the server, as in
[Upgrades](#upgrades).

For the controller, if the upgrade didn't migrate the database, install the
older binary with `--allow-downgrade` and restart it. If it did, the older
binary can't run the database, and the installer warns about that. Restore
the backup the controller made before migrating, which costs what happened
since the upgrade ([Restore](#restore)). Keep the controller stopped until
the restore is done: `--no-start` keeps the installer from starting it.

```sh
sudo systemctl stop fc-scaleset-controller
cd fc-scaleset-vOLD    # the older release's folder
sudo host/install.sh controller --allow-downgrade --no-start
sudo ls /var/lib/fc-scaleset-controller/backups/
sudo -u fc-scaleset fc-scaleset controller restore \
  --state-dir /var/lib/fc-scaleset-controller \
  /var/lib/fc-scaleset-controller/backups/before-migration-VERSION-TIME.db
sudo systemctl start fc-scaleset-controller
```

The listing shows the backup to restore: `before-migration-VERSION-TIME.db`,
from the upgrade's first start. The directory is readable only by
`fc-scaleset`, so list it with `sudo` rather than a wildcard your own shell
would expand. The older binary may not be able to read the current
database, so restore may ask for `--delete-server` or `--keep-servers`, as
described in [Restore](#restore).

## Backups

The `fc-scaleset-backup.timer` backs up the controller's database every day
and keeps seven `daily-*.db` files in
`/var/lib/fc-scaleset-controller/backups`. It never deletes the backups
migrations make before changing the schema, or ones you make yourself.

A backup holds the controller's CA private key. Anyone with it, and a place
on the network between the agents and the controller, could pose as the
controller. Keep backups mode 0600, out of world-readable directories, and
copy them off the host somewhere as well protected.

Run maintenance commands as `fc-scaleset`. They take `--state-dir`, not
`--config`, and default to `/var/lib/fc-scaleset-controller`:

```sh
sudo -u fc-scaleset fc-scaleset controller backup \
  --state-dir /var/lib/fc-scaleset-controller \
  /var/lib/fc-scaleset-controller/backups/manual.db
sudo -u fc-scaleset fc-scaleset controller migrate status \
  --state-dir /var/lib/fc-scaleset-controller
sudo systemctl list-timers fc-scaleset-backup.timer
```

A backup is consistent while the controller runs. `migrate status` shows
which migrations a database has, without changing it.

The timer backs up the default state directory, whatever `controller.yaml`
says. For another directory, override the helper in a drop-in with
`sudo systemctl edit fc-scaleset-backup.service`:

```ini
[Service]
ExecStart=
ExecStart=/usr/local/libexec/fc-scaleset/backup --state-dir /srv/fc-scaleset-controller
ReadWritePaths=/srv/fc-scaleset-controller
```

Create that directory owned by `fc-scaleset` with mode 0700, give the
controller's unit the same write access, then test it with
`sudo systemctl start fc-scaleset-backup.service`.

## Restore

Restore replaces the controller's database with a backup. Stop the
controller first, and run it as `fc-scaleset`; it refuses any other user,
and the backup must be readable by `fc-scaleset`:

```sh
sudo systemctl stop fc-scaleset-controller
sudo -u fc-scaleset fc-scaleset controller restore \
  --state-dir /var/lib/fc-scaleset-controller /path/to/backup.db
sudo systemctl start fc-scaleset-controller
sudo fc-scaleset ctl status
```

Restore checks the backup's integrity and schema before it touches
anything. Then it:

- keeps the current database as a safety copy in
  `backups/before-restore-<time>-<random>/`, or its raw files if it can't be
  read;
- deletes every UI session and join token in the backup: log in again, and
  make new tokens;
- keeps servers deleted since the backup deleted, by comparing the current
  database's server IDs and token hashes. Their runners stop, as with
  `ctl server delete --force`.

If the current database is missing or unreadable, restore lists the
backup's servers and stops. Run it again with `--delete-server <name>` for
each server you deleted after the backup was taken, or `--keep-servers` if
there were none.

The CA comes back with the database, so agents keep trusting the controller
and keep their identities. They notice the restore and reconnect on their
own. A restore costs what happened after the backup:
runners created since then are stopped, busy ones too, and servers that
joined since then must join again.
[Backups, restores, and losing the database](/design/05-storage#backups-restores-and-losing-the-database)
has the details.

### On a new machine

To move the controller to a new machine, or replace a lost one, restore
**before** its first start. A started controller creates a new, empty
database, and restoring over a readable database deletes every server the
backup has but it lacks: all of them.

1. Install without starting, with the same `--controller` URL the agents
   use, and point that address at the new machine:

   ```sh
   sudo host/install.sh controller \
     --controller https://ctl.example.com:8443 --no-start
   ```

2. Copy back `controller.yaml`, and the credential files it names, owned
   by `fc-scaleset` with mode 0600.
3. Put the backup where `fc-scaleset` can read it, and restore. With no
   current database to compare with, restore needs to be told about servers
   deleted since the backup: `--keep-servers` if there are none, or
   `--delete-server <name>` for each one. Without either, it lists the
   backup's servers and stops.

   ```sh
   sudo install -m 0600 -o fc-scaleset -g fc-scaleset ./backup.db \
     /var/lib/fc-scaleset-controller/backups/restore.db
   sudo -u fc-scaleset fc-scaleset controller restore \
     --keep-servers /var/lib/fc-scaleset-controller/backups/restore.db
   ```

4. Start it, and check that the agents reconnect:

   ```sh
   sudo systemctl enable --now fc-scaleset-controller fc-scaleset-backup.timer
   sudo fc-scaleset ctl servers
   ```

If the controller has already started there, stop it and move its
`state.db`, `state.db-wal` and `state.db-shm` out of
`/var/lib/fc-scaleset-controller` before restoring.

## Agent identity

`<stateDir>/agent/` holds the server's identity. It isn't a cache. Don't
delete it when cleaning up images, never copy it to another server or into a
machine image, and keep its ownership and modes when moving the state
directory. Two copies connecting as the same server make one of them exit
with status 4.

## Networking

Each microVM gets a tap device and a /30 subnet. The agent turns on IPv4
forwarding, NATs guest traffic out of the uplink, and applies its own
nftables table, `inet fc_scaleset`. It checks the table every 30 seconds
and before every boot, and puts it back if something removed it. Guests have
IPv4 only.

Guests can't reach the host, other guests, link-local addresses, the
controller or port 25, and can't send from another address. Private ranges
are blocked too, except destinations you allow with `network.allow`. No
allowance can open what's always blocked. Keep allowances narrow, with
ports, and never allow a proxy that reaches more of your network
([Network rules](/design/03-agent#network-rules)).

To see the rules:

```sh
sudo nft list table inet fc_scaleset
fc-scaleset agent network print --config /etc/fc-scaleset/agent.yaml
```

Don't run `host/network-up` on a server with an agent; it's a reference for
tests. To test rules in isolated network namespaces, without touching the
host's own network:

```sh
go build -o fc-scaleset .
sudo host/test-network-up.sh --agent ./fc-scaleset
```

Behind a stateless provider firewall, allow replies to outbound connections
for the host and the NATed guests, and on a separate controller let the
agents reach its agent API. Never bridge guests' MAC addresses onto a
provider's uplink.

## Storage and sizing

Keep the controller's database on a local persistent disk, not a network
file system. It and the agent's identity must survive reboots and
upgrades. Images and prepared root file systems can be made again, but an
agent's state directory as a whole can't be thrown away.

For guests' disks, XFS with reflinks or btrfs makes each root file system
copy cheap: blocks are shared until written. On ext4 every copy writes the
image's data, and boots at the same time compete for the disk. To move an
agent's state to another volume, drain and stop the agent, then copy the
whole directory, keeping ownership and modes. Never format or mount over a
live state directory.

Turn swap off on agents, as
[Firecracker's production host setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md#disabling-swapping-to-disk-or-enabling-secure-swap)
recommends: under memory pressure it writes guests' memory, which can hold
the secrets jobs use, to disk. Runners don't need it. Their memory is never
overcommitted, and the agent keeps `reserved.memoryMiB` back for the host;
raise that rather than adding swap. If the host must have swap, encrypt it.

Size a server for the memory and disk of the runners it runs at once, plus
room for the host, images and preparing them. The agent keeps some back and
reports what's left; [Firecracker and images](./agent#firecracker-and-images)
says how. vCPUs can be overcommitted, at the cost of slower jobs. A scale
set's `maxRunners` limits it across the fleet, not on one server.

## Smoke test

`fc-scaleset smoke` boots one microVM from an image, without GitHub, and
runs the image's own test. Drain and stop the agent first, and apply its
network rules. Never run smoke beside a running agent: the rules cover one
tap prefix, and applying rules for another would replace the agent's.

```sh
sudo fc-scaleset ctl server drain fsn1-01 --wait --timeout 2h   # on the controller
sudo systemctl stop fc-scaleset-agent
sudo fc-scaleset agent network apply
sudo fc-scaleset smoke \
  --firecracker /var/lib/fc-scaleset/bin/firecracker-VERSION/firecracker \
  --jailer /var/lib/fc-scaleset/bin/firecracker-VERSION/jailer
sudo systemctl start fc-scaleset-agent
```

Replace `VERSION` with the installed release: smoke doesn't find the
agent's Firecracker by itself. Uncordon the server once the agent is ready.

## Troubleshooting

| Look at | For |
|---|---|
| `sudo fc-scaleset ctl status` | Fleet health, scale sets, open breakers and the last day's problems |
| `journalctl -u fc-scaleset-controller` | GitHub, scheduling, reload and database errors |
| `journalctl -u fc-scaleset-agent` | Host checks, image pulls and microVMs starting and stopping |
| `<stateDir>/logs/` on a server | Guests' console and Firecracker logs, bounded and kept for seven days. Treat what guests print as untrusted. |
| The [web UI](./web-ui) | Servers, scale sets, runners, jobs and events in one place |

Two agent exit statuses need a person, so systemd doesn't restart the agent
after them:

| Status | Means | Do |
|---|---|---|
| 3 | The controller deleted this server, or doesn't know it. | Join it again with a new token. |
| 4 | Another process connected as this server, maybe a copy of its state directory. | Stop the other one. |
