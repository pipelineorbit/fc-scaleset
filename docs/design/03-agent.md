# Agent

The agent runs on every server, as root. It prepares the host, pulls guest
images, and boots and stops microVMs so that the server matches what the
controller assigned to it. It reports everything it has, and it keeps its
microVMs running, and their stop times enforced, while the controller is
unreachable. It never talks to GitHub.

The agent uses `internal/firecracker`, `internal/network` and
`internal/image` for several microVM sizes and images on one server
([Migration and plan](11-migration-and-plan.md#code-layout)). Placement
decisions come from the controller.

![What an agent does when it starts, and the loops it runs](../diagrams/agent.svg)

## Configuration

`/etc/fc-scaleset/agent.yaml` holds only what's specific to the server.
Everything about runners (images, sizes, the Firecracker release) comes from
the controller. What guests may reach on the server's network (`network.dns`
and `network.allow`) is decided here, so a controller can't open a server's
private network to the guests it runs.

```yaml
controller: https://ctl.example.com:8443
caFile: ""                  # PEM certificates to trust for the controller, if its own certificate comes from a private CA
joinTokenFile: /etc/fc-scaleset/join-token   # read on the first start, then deleted
name: ""                    # default: the host name, in lowercase
stateDir: /var/lib/fc-scaleset
network:
  uplink: ""                # default: the interface with the default route
  subnet: 172.16.0.0/16     # one /30 per microVM, inside 10/8, 100.64/10, 172.16/12 or 192.168/16
  tapPrefix: fcs
  dns: [185.12.64.1, 185.12.64.2]   # default 1.1.1.1 and 8.8.8.8
  allow: []                 # private addresses guests may reach, with a port where possible: [10.20.0.15:443]
  blockController: true     # guests can't reach the controller's addresses
  controllerHosts: []       # the controller's other names or addresses, which guests can't reach either
jailUIDBase: 10000
reserved:                   # kept back for the host
  memoryMiB: 4096
  vcpus: 0
cpuOvercommit: 1.0          # allocatable vCPUs = cores x this - reserved
diskOvercommit: 1.0         # allocatable disk = (file system - headroom - images - the host's other files) x this; headroom is 10 GiB or 5%, whichever is more
maxMicroVMs: 0              # 0: as many as fit
maxParallelLaunches: 4      # root file system copies compete for the disk on ext4
firecracker:                # optional: use these instead of installing the pinned release
  firecrackerBin: ""
  jailerBin: ""
```

The agent reads the file strictly: a key it doesn't know is an error rather
than ignored, and it lists every problem at once. A server's name is 1 to 63
lowercase letters, digits, dots and hyphens, starting and ending with a
letter or digit. A `network.dns` server or `network.allow` entry in a range
guests can never reach (loopback, link-local, multicast, reserved, `0/8` or
the guests' own subnet), or an entry that opens port 25, is refused when the
file is read ([Network rules](#network-rules)).

One agent runs every scale set's microVMs on its server, so a server has one
state directory, one subnet, one tap prefix and one UID range, instead of one
of each per legacy service. Each microVM's Firecracker runs as
`jailUIDBase` plus its slot number; the agent checks at start that none of
those IDs belongs to an existing user or group, and that they stay below
60000, under systemd's range for dynamic users.

There are no labels here: a server's labels come from its join token and
`ctl server label` on the controller, so a server can't claim one it wasn't
given ([Controller](02-controller.md#servers)).

## Starting up

1. **Check the host**: root, x86_64, `/dev/kvm`, cgroup v2, the UID range,
   and `ip`, `nft`, `cp`, `e2fsck` and `resize2fs`. What fails is reported to
   the controller as a check, so the UI shows why the server isn't ready. The
   agent re-checks every 30 seconds and boots nothing until the checks pass.
2. **Lock** the state directory so two agents can't share it.
3. **Clean up** after an earlier run: kill leftover Firecracker processes in
   any jail (the binaries are always named `firecracker` and `jailer`,
   whatever their version, so one scan finds them all), then check `/proc`
   until none are left, before deleting leftover jails and tap devices. A
   process that won't die (stuck in the kernel) may still be running a job,
   so the agent doesn't connect as a new run until it's gone: it keeps trying
   and logs why, and the controller sees the server as not ready meanwhile.
   This comes before anything that needs the network or the registry.
4. **Set up the network**: IPv4 forwarding and the `inet fc_scaleset`
   nftables table ([Network rules](#network-rules)).
5. **Join**, the first time only: make the server's own token, save it, send
   its hash with the join token, then delete the join token file
   ([Agent protocol](04-agent-protocol.md#joining)).
6. **Connect** as a new run: add one to the run number and save it, pick a
   run ID, and connect. The controller treats the runners it had placed here
   as gone, because step 3 killed them.
7. **Start the loops** below at once, so the server reports from the first
   minute, as not ready while there's work left. Installing Firecracker and
   pulling images happen in the images loop, which can take minutes on a new
   server. The server is ready once its checks pass and Firecracker is
   installed; each scale set can use it once its image is ready too.

## Network rules

The agent owns the production rules; `host/network-up` is a standalone
test reference. The rules are a template in the agent
(`fc-scaleset agent network print` shows them, and
`fc-scaleset agent network apply` applies them):

- Guests reach the internet through NAT out of the uplink, so the network
  only sees the server's own MAC and IP address.
- Guests can't reach the host, each other, private or link-local ranges, or
  port 25. When Docker runs on the host, an exception in its `DOCKER-USER`
  chain lets guest traffic past Docker's own forward rules, on any interface,
  since the agent's table already decides where guests may go.
- A guest can only send from its own address. A job has root in its
  microVM and can change the guest's address; without this rule, a forged
  source address outside the guest range would leave the uplink without NAT,
  and providers such as Hetzner lock servers that send spoofed traffic. A
  packet from a tap device has to come from an address routed through that
  device, which is only its guest's /30 (strict reverse path filtering,
  `fib saddr . iif` in nftables), so the rule needs no list of guests to
  keep up to date. Guest traffic from outside the guest range is dropped
  too, rather than sent without NAT.
- **New:** a guest packet addressed to the host itself is dropped before any
  address translation, in the same early chain as the source check. Without
  that, a port Docker publishes on the host would forward it to a container.
- **New:** guests can't reach the controller's addresses, which the agent
  resolves from the controller URL every few minutes: jobs have no business
  there. `network.controllerHosts` lists the controller's other names or
  addresses, which are resolved and dropped the same way. An all-in-one that
  other servers join needs it: its agent dials `127.0.0.1`, but a public
  name behind a NAT or load balancer would otherwise lead back to the
  controller. If any of these names doesn't resolve, the rules aren't
  applied and no microVM boots. Set `network.blockController: false` if the
  controller shares an address with something jobs need, such as a proxy.
- **New:** a DNS server from `network.dns` that's in a private range is
  allowed on port 53, and only there, so a resolver on the local network
  works without opening the rest of it.
- **New:** guests can reach the entries in `network.allow`, although they're
  in blocked ranges: a GitHub Enterprise Server on a private network, its
  storage, a mirror
  ([GHE.com and GHES](10-github-enterprise.md#a-private-network)). An entry
  is an IPv4 address or prefix with an optional port, such as
  `10.20.0.15:443`, which opens that port only (TCP and UDP); an entry
  without one opens every port but 25. Traffic to the entries, and to
  private DNS servers, leaves through whichever interface the host routes it
  to, such as a private VLAN or a VPN, with NAT there as on the uplink;
  everything else still leaves only through the uplink. An entry for
  something that forwards traffic (a proxy, a router, a VPN gateway) opens
  whatever that can reach, which can include this server and its neighbors,
  so list the services jobs need instead.

Guest traffic meets the rules in this order, so the exceptions in step 3 can
never open what an earlier step drops:

1. **Before address translation**: drop a packet from a forged source
   address, or addressed to the host itself. Packets that reach the host's
   input are dropped too, so no service on the host is reachable.
2. **Always dropped**: IPv6; anything for another tap device, the guests'
   subnet, loopback, link-local (where cloud metadata services live),
   multicast or reserved addresses; the controller's addresses; port 25.
3. **The exceptions**: the `network.allow` entries, on their ports, and
   private DNS servers on port 53, out of any interface.
4. **Also dropped**: every other private address, and anything that wouldn't
   leave through the uplink.
5. **Allowed**: the rest, which is the internet through the uplink, with NAT.

An entry that overlaps step 2's ranges is refused when the file is read, so
the mistake shows at once; the order means it couldn't open them anyway.
With `network.allow` empty, which is the default, guests reach no private
address but the DNS servers.

The agent applies the whole table in one transaction (`nft -f`), so the rules
are never half there. It checks them every 30 seconds and before every boot,
and puts them back if something removed them, such as an `nftables.service`
restart that flushed everything.

`systemctl reload fc-scaleset-agent` will re-read `network.dns` and
`network.allow` without stopping microVMs. This isn't implemented yet
([issue 41](https://github.com/pipelineorbit/fc-scaleset/issues/41)): until
it is, drain and restart the agent to change them. Once implemented,
the rules change at once, and
microVMs booted afterwards get the new DNS servers. A DNS server that running
microVMs booted with stays allowed until they've ended, so changing
resolvers doesn't cut off jobs in progress. A file that doesn't validate
changes nothing, and other changes to it need a restart, which the log says.
Reports include both settings, and the server's page in the UI shows them.

## Loops

| Loop | Runs | Does |
|---|---|---|
| Watch | Always one long poll open | Asks for assignments changed since its revision. It applies each answer under the lock reports are read under: takes or refuses every new runner, notes ends, and only then moves its observed instance and revision ([Agent protocol](04-agent-protocol.md#status)). On a new controller instance ID, or a `resync` from the controller, it asks for everything again. |
| Reconcile | On wake-ups, and every 5 seconds | Makes the microVMs match the assignments: see below. |
| Images | On new lists, and every 5 minutes | Installs the pinned Firecracker release, pulls missing images, prepares root file systems, deletes unused ones. |
| Report | Every 10 seconds, and within a second of any change | Sends the server's full state, with the next `seq` ([Agent protocol](04-agent-protocol.md#status)). |
| Host | Every 30 seconds | Re-runs the checks, the network rules included, and measures CPU, memory, disk and load. |
| Logs | Every hour | Deletes console logs older than 7 days. |

The reconcile loop, for every assignment:

- **New**: as soon as a runner arrives, the agent decides once whether it can
  take it. It refuses it at once if it wouldn't fit, in vCPUs, memory, disk
  or microVMs, next to everything the server already holds: microVMs running,
  booting or stopping (strays included), and runners it has taken but not
  booted yet. It also refuses one whose image isn't ready here at its disk
  size. The controller's view should never allow either, but the agent is
  the one that knows what's physically there, and refusing at once lets the
  controller replace the runner on another server instead of waiting out the
  boot timeout. A refused runner is in the next report, within a second, as
  `refused` with the reason, and is never booted. A runner that arrives
  without a JIT config, and that the agent doesn't already have, is neither
  taken nor refused: it's left alone and not reported. That only happens
  after the controller restarted and lost the config, and the controller
  ends it.
- **Taken, not started yet**: boot it, at most `maxParallelLaunches` at a
  time; waiting for a launch slot isn't a reason to refuse. Booting is
  a network slot, a jail with the kernel and a copy of the
  prepared root file system, a tap device owned by the slot's UID, jailer and
  Firecracker, and the JIT config in MMDS, with the CA certificates that came
  with it, if any ([Runner images](09-runner-images.md#the-metadata)). From
  the moment it's taken, the
  runner is in every report as `preparing`, even while it waits for a launch
  slot, so the controller always knows the agent has it. An agent boots each
  runner once per run; if the boot fails, it reports the failure and never
  retries that runner (the controller makes a new one). A runner whose stop
  time passes before it boots isn't booted, and is reported as failed.
- **Booted, runner not listening yet**: the agent reads the microVM's console
  as it writes the log, the way `smoke` reads it for the test result,
  for the line `fc-runner: listening`, which the guest's `fc-runner` prints
  once the runner is listening for jobs. The agent then clears the JIT config
  from the metadata, and its next report says the runner is listening. The
  line is part of the
  [runner contract](09-runner-images.md#what-the-guest-does), like the smoke
  test's result lines, so the host doesn't depend on the runner's own
  wording. An image whose guest never prints it never counts as listening,
  so its runners end at the boot timeout, as with a
  [broken image](07-failures.md#a-broken-image).

  Clearing the metadata is a precaution, not a boundary: `fc-runner` blocks
  the metadata address before it starts the runner, and the config stays in
  the runner's own environment for the whole job anyway
  ([Security](08-security.md#what-each-part-could-give-away)).
- **Running**: if its stop time has passed, stop it.
- **Wanted stopped, still running**: stop it: Ctrl+Alt+Del, then kill after
  10 seconds.
- **Gone**: keep it in every report until the controller's answer lists it in
  `done`, so the controller can't miss the exit.

MicroVMs that aren't in the assignments at all are stopped. That happens when
the controller gave up on a runner while this agent was unreachable.

The agent remembers every runner it took or refused in this run, so a
repeated assignment can't boot one twice, or boot one it refused. It forgets
one once the controller has listed it in `done` and it has seen the runner
`terminated` or missing from a full list, since a runner never comes back
from `terminated`.

## Images

The assignments list the images the server should have: each scale set's
current digest and, until that one is ready here, the newest earlier one this
server has ready, with the disk sizes to prepare. For each, the agent pulls the artifact by
digest (`image.Store`), and prepares a copy of the root file system
grown to each disk size. It reports every image as `pulling`, `ready` or
`failed` (with the error), and deletes images that no longer appear in the
list and that no microVM uses. A failed pull is retried with backoff: after a
minute, then two, doubling up to 30. The scheduler only uses images reported
`ready`.

- **Unprivileged preparation.** `e2fsck` and `resize2fs` parse the image's
  file system, which comes from a registry. The agent runs them, and the copy
  and `truncate`, as an unprivileged system user (`fcs-image`, which
  `host/install.sh` creates), on files that user owns. A malformed image can
  then exploit a bug in e2fsprogs only as that user, not as root.
- **Declared sizes.** Every image declares each layer's size uncompressed,
  in bytes as a decimal string, in the layer descriptor's annotation
  `vnd.pipelineorbit.firecracker.uncompressed-size`
  ([Runner images](09-runner-images.md#the-artifact)). The agent sets that
  much aside before it pulls, and stops a decompression that goes past it, so
  a bad or hostile image can't fill the disk. It won't pull an image without
  the annotation, and the controller doesn't roll one out.
- **Contract versions.** The agent only pulls images whose artifact type is a
  version of the runner contract it knows
  ([Runner images](09-runner-images.md#versions)). Any other is `failed`,
  with the version in the error, so a server whose agent is too old for a
  new image says so rather than failing its boots.
- **One disk budget.** Images and guests share the file system, minus the
  headroom. Space is counted as the blocks actually used, not file sizes: a
  prepared root file system is a sparse file far smaller on disk than its
  size. Before a pull starts, the agent sets aside what it'll need (the
  download, the decompressed image and its prepared copies), and the
  allocatable disk it reports already leaves that out, so the controller stops
  placing runners before the agent would have to refuse one. A pull that
  doesn't fit in what's left, after the disk set aside for the server's
  runners, isn't started, and the image is reported `failed` with "no space".

Registry credentials for private images are read from
`DOCKER_CONFIG` or root's `~/.docker/config.json`. The controller needs them
too, to resolve tags to digests, so they go on both. Registry tokens that
expire have to be renewed on every one of those machines.

## Firecracker

The agent installs the release the controller pins (`firecracker.version`),
but only one its own build knows the SHA-256 of. The hashes come from
[versions.env](../../versions.env) when the agent is built, so a newer agent
knows newer releases. Each build knows two: the release `versions.env`
pins, and the one pinned before it. So after an upgrade that moves to a new
release, the controller still accepts the old `firecracker.version`, and
upgraded agents can still install it, until every agent is upgraded and the
operator raises it. It downloads the release, checks it against that hash
(not against a checksum file downloaded next to it, which would only catch
corruption), and extracts only the `firecracker` and `jailer` files, in Go,
refusing links and anything else in the archive. Each version goes in
`<stateDir>/bin/firecracker-<version>/`, with the binaries under the same two
names, so cleanup finds every jail and process whatever version made them.
Old versions stay until no microVM uses them. A version string that isn't of
the form `1.18.0`, or a release the agent doesn't know, is a failed check
that names the problem: upgrade the agent, or pin a release it knows.

To install Firecracker by other means, such as a package, set
`firecracker.firecrackerBin` and `firecracker.jailerBin`. The agent then uses
those and reports their version. The first must be named `firecracker`, like
the releases the agent installs, and both must run, or the server isn't
ready.

## Stop times and clocks

The controller sets a stop time for every runner: `maxRunnerLifetime` after
it's registered, and 30 seconds after its job completed. The agent enforces
it itself, so it holds when the controller is unreachable.

Each assignment carries the time left until its stop time (`stopIn`),
worked out when the controller writes the response, and the agent adds it to
its monotonic clock when the response arrives. The agent's wall clock isn't
involved, so a wrong or corrected clock on a server can't stop microVMs
early or late. The agent keeps the earliest deadline it has worked out for a
runner, so a repeat of the same assignment can't push it back; a runner with
no stop time (`maxRunnerLifetime: 0`) has no deadline until its job
completes. The controller still warns when a server's clock is more than
five seconds off, from the time in its reports, since TLS and logs need it
right.

## Console logs

Each microVM's serial console and Firecracker's messages go to
`<stateDir>/logs/<runner>.log`, at most 32 MiB each, kept for 7 days. The
agent also keeps the last 16 KiB of each console in memory, so the tail it
sends is the real end of the output even when the file has hit its limit.
Everything that reads the console (the log file, that buffer and the line
scanner) drops output rather than block or fail, so Firecracker can never
stall on its own output.

When a microVM fails to start, or ends before its runner took a job, the
agent sends that tail with its next report, cleaned as the
[protocol](04-agent-protocol.md#status) describes, and the controller keeps it
with the runner, so the UI can show why without anyone logging in to the
server. The console carries `fc-runner`'s and the runner's own output, and
anything written to the console device, but not the steps' output, which
the runner sends to GitHub.

## When the controller is unreachable

The agent retries with backoff (1 second, doubling to 30, with jitter) and
otherwise carries on:

- Running microVMs keep running; their runners talk to GitHub directly, so
  jobs continue and finish.
- Stop times are enforced; microVMs that exit are cleaned up as usual.
- A runner already received, with its JIT config, is still booted, and its
  metadata cleared once it's listening.
- Nothing new arrives, so the server fills no further.
- When the controller is back, the next report tells it everything that
  happened.

## Restarts and shutdown

`SIGTERM` stops every microVM, busy ones included, sends a last report (it
waits up to 5 seconds for it) and exits. The next
start is a new run, with a higher run number, and kills anything left over.

For planned work on a server (an agent upgrade, a reboot):

```sh
sudo fc-scaleset ctl server drain fsn1-04 --wait --timeout 2h   # on the controller
# upgrade or reboot the server
sudo fc-scaleset ctl server uncordon fsn1-04
```

Keeping microVMs alive across agent restarts is possible later (Firecracker's
API socket and processes can be found again from their jails), but not in the
first version.

## Installing an agent

`host/install.sh agent` replaces the removed legacy setup script. It does
what the agent can't do for itself:

1. Check the CPU architecture, KVM and cgroup v2, and fail early if they're
   missing.
2. Install `nftables`, `e2fsprogs`, `iproute2`, `curl` and `ca-certificates`,
   and create the `fcs-image` system user.
3. Install the `fc-scaleset` binary, `/etc/fc-scaleset/agent.yaml` with the
   controller URL, and the join token (mode 0600), which the agent deletes
   once it has joined.
4. Install and start `fc-scaleset-agent.service`.

```sh
sudo host/install.sh agent --binary ./bin/fc-scaleset \
  --controller https://ctl.example.com:8443 --join-token-file ./token
```

`ctl join-token create` prints a fresh token; transfer it securely as a
root-owned mode-0600 file, never a command-line argument. `--ca-file ./ca.pem` supplies
an operator-provided CA when needed. The installer uses a local binary and
doesn't download Firecracker; the agent installs pinned binaries later.
Reruns preserve configuration and identity and don't restart active services.
Use `--no-start` to stage files. Drain before explicitly restarting an
upgraded agent. See [Installing](/guide/install) and
[Upgrades](/guide/operating#upgrades).

`host/install.sh all-in-one` installs an agent next to the controller without
a token to copy ([Controller](02-controller.md#installing-and-upgrading)). The unit
uses `KillMode=mixed`, so `SIGTERM` reaches only the agent,
which stops its microVMs in order; `TimeoutStopSec=90`;
`Restart=on-failure`; and a high `LimitNOFILE`. Its `RestartPreventExitStatus`
lists the exit statuses for `identity_revoked` (3) and `run_superseded`
(4), which need a person rather than a restart.

## Commands that stay

`fc-scaleset smoke` and `fc-scaleset image pull` work on a server
without a controller. Smoke uses the agent's state directory, tap prefix
and network rules, so drain and stop the agent first, then apply its rules
with `agent network apply`. Never run it beside a running agent: the rules
match one tap prefix, and applying rules for another replaces the agent's.
Pass `--firecracker` and `--jailer` pointing
to `<stateDir>/bin/firecracker-VERSION/{firecracker,jailer}`; smoke doesn't
automatically find agent-installed binaries ([smoke test](/guide/operating#smoke-test)).
Two image commands support building images
([Runner images](09-runner-images.md#the-artifact)): `image push` makes an
image from a directory and pushes it, and `image pull --dir` writes one to a
directory. Neither needs root or KVM.
