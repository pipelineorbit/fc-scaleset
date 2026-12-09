# The agent

::: warning Preview
The agent is being built ([status](/guide/roadmap)). It needs a
[controller](/guide/controller), which is a preview too. Today's single
service, in the [README](https://github.com/pipelineorbit/fc-scaleset#readme),
is what runs runners now.
:::

The agent runs on every server, as root. It prepares the host, installs
Firecracker, pulls runner images, and boots and stops microVMs so that the
server matches what the controller assigns it. It never talks to GitHub. The
[design](/design/03-agent) has the details; this page is what you'll
configure and see.

![What an agent does when it starts, and the loops it runs](../diagrams/agent.svg)

## Configuration

`/etc/fc-scaleset/agent.yaml` holds only what's specific to the server.
Everything about runners comes from the controller.

```yaml
controller: https://ctl.example.com:8443
joinTokenFile: /etc/fc-scaleset/join-token   # read on the first start, then deleted
network:
  dns: [185.12.64.1, 185.12.64.2]
  allow: [10.20.0.15:443]   # private addresses guests may reach, with a port where possible
```

The [design](/design/03-agent#configuration) lists every setting and its
default. The agent reads the file strictly: a key it doesn't know is an
error, and it lists every problem at once. It refuses:

- a `network.dns` server or `network.allow` entry in a range guests can never
  reach: loopback, link-local, multicast, reserved, `0.0.0.0/8` or the
  guests' own subnet;
- an entry that opens port 25;
- a subnet outside the private ranges, or jail UIDs that would reach 60000;
- a second YAML document in the file.

## What it checks

Until every check passes and Firecracker is installed, the server isn't
ready: the agent refuses runners, with the reason, and reports it.

| Check | Passes when |
|---|---|
| `root` | The agent runs as root. |
| `x86_64` | The agent is built for x86_64. |
| `kvm` | `/dev/kvm` opens for reading and writing. |
| `cgroup2` | cgroup v2 is mounted at `/sys/fs/cgroup`. |
| `tools` | `ip`, `nft`, `cp`, `truncate`, `e2fsck` and `resize2fs` are installed. |
| `image-user` | The unprivileged `fcs-image` user exists, which prepares images. |
| `jail-uids` | No user or group has an ID in the jails' range. |
| `network` | The guests' network rules are in place. |
| `disk` | The state directory's file system can be measured; the message says how much is free. |

## Network rules

The agent applies its own nftables table, `inet fc_scaleset`, in one
transaction, and puts it back every 30 seconds and before every boot. To see
or apply the rules for a configuration:

```sh
fc-scaleset agent network print --config /etc/fc-scaleset/agent.yaml
sudo fc-scaleset agent network apply --config /etc/fc-scaleset/agent.yaml
```

[Network rules](/design/03-agent#network-rules) explains the order they're
checked in, which keeps every exception from opening the host, other
guests, link-local addresses or the controller.

## Firecracker and images

- **Firecracker**: the agent installs the release the controller pins, into
  `<stateDir>/bin/firecracker-<version>/`, but only one whose SHA-256 it was
  built with, from `versions.env`. To use binaries installed some other way,
  set `firecracker.firecrackerBin` and `firecracker.jailerBin`; the first
  must be named `firecracker`, which jails and the cleanup of leftovers go
  by, and both must run.
- **Images** are pulled by digest, checked against the
  [runner contract](/guide/images), and prepared at each disk size by the
  `fcs-image` user, never by root. A pull or preparation that wouldn't fit
  in what's free, after the headroom and what taken runners will copy,
  isn't started, and the image is `failed` with "no space". A failed image
  is retried after a minute, then two, doubling up to 30. An image no
  longer listed takes no new runners, but stays for those that have it.
- **Room**: the agent reports what runners may take: the CPUs times
  `cpuOvercommit` less `reserved.vcpus`; the memory less `reserved.memoryMiB`;
  and the disk less 10 GiB or 5% of the file system, whichever is more, less
  what images and the host's other files take, times `diskOvercommit`.

## Running it

Until `host/install.sh` does it ([status](/guide/roadmap)), prepare the
server by hand: a 64-bit x86 Linux with KVM and cgroup v2, the tools in
[What it checks](#what-it-checks), and the user that prepares images.

```sh
sudo useradd --system --no-create-home --home-dir / --shell /usr/sbin/nologin fcs-image
sudo install -m 0755 fc-scaleset /usr/local/bin/
sudo install -m 0644 host/fc-scaleset-agent.service /etc/systemd/system/
```

Write the configuration, put the join token from
`fc-scaleset ctl join-token create` in its `joinTokenFile` (mode 0600), and
start it:

```sh
sudo systemctl enable --now fc-scaleset-agent
```

To run it in the foreground instead:

```sh
sudo fc-scaleset agent --config /etc/fc-scaleset/agent.yaml
```

[host/fc-scaleset-agent.service](https://github.com/pipelineorbit/fc-scaleset/blob/main/host/fc-scaleset-agent.service)
runs it under systemd. A server has one agent, and the agent doesn't start
beside today's single service: both write the guests' nftables table. It
says which one it found. Two exit statuses need a person rather than a
restart, so the unit doesn't restart after them:

| Status | Means | Do |
|---|---|---|
| 3 | The controller deleted this server, or doesn't know it. | Join it again with a new token. |
| 4 | Another process connected as this server, maybe a copy of its state directory on another machine. | Stop the other one. |

On `SIGTERM` the agent stops every microVM, busy ones too, sends a last
report and exits.
