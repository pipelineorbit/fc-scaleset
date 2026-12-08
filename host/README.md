# Server setup

`fc-scaleset` needs an x86_64 Linux server with KVM. This is how to
set one up, with notes for a Hetzner dedicated server; any bare-metal server
(or a VM with nested virtualization) works the same way.

## Hetzner dedicated server

1. Order a server with an AMD or Intel CPU: KVM is available on Hetzner's
   dedicated servers. Size it for your runners (see [Sizing](#sizing)).
2. From the rescue system, install **Ubuntu 24.04** (or Debian 12) with
   `installimage`. The default software RAID 1 over both NVMe drives is fine
   for the OS; see [Scratch storage](#scratch-storage) for the microVMs'
   disks.
3. Log in, clone this repository and run the setup as root:

   ```sh
   git clone https://github.com/pipelineorbit/fc-scaleset
   cd fc-scaleset
   sudo host/setup.sh
   ```

4. Build and install the binary (with Go 1.27.3 or newer, on the server or
   elsewhere with `GOOS=linux GOARCH=amd64`):

   ```sh
   go build -o fc-scaleset . && sudo install -m 0755 fc-scaleset /usr/local/bin/
   ```

5. Optionally boot the image once: `sudo fc-scaleset smoke`.
6. Put the GitHub App key in `/etc/fc-scaleset/app.pem` (mode 0600),
   fill in `/etc/fc-scaleset/env` (see [The env file](#the-env-file)),
   and start the service:

   ```sh
   sudo systemctl enable --now fc-scaleset
   journalctl -u fc-scaleset -f
   ```

Nothing needs to be reachable from the internet. If you use the
[Hetzner Robot firewall](https://docs.hetzner.com/robot/dedicated-server/firewall/),
which is stateless, allow SSH from your own addresses and keep a rule that
lets replies to outgoing connections in: the server, and the microVMs behind
its NAT, only make outgoing connections.

## The env file

`/etc/fc-scaleset/env` holds the service's settings. `setup.sh`
copies it from [fc-scaleset.env.example](fc-scaleset.env.example)
the first time it runs, and leaves your edits alone after that. That example
explains every setting; this section is the short version.

It has up to three variables:

| Variable | Holds |
|---|---|
| `FCS_ARGS` | The command line flags, as in [Flags](../README.md#flags). The service runs `fc-scaleset $FCS_ARGS`. |
| `GITHUB_TOKEN` | A personal access token, if you don't use a GitHub App. |
| `DOCKER_CONFIG` | Optional: a directory whose `config.json` has registry credentials for a private `--image`. Default: `/root/.docker`. |

systemd reads it, not a shell, so:

- Write one flag per line by ending each line with a backslash. Nothing may
  follow the backslash, not even a space, and there may be no blank or
  comment lines inside the value. Either silently ends it, and the flags
  after it are dropped.
- `#` starts a comment only at the start of a line. After a flag it becomes
  part of the arguments, and the service fails with `unknown command "#"`.
- Put a value with spaces in double quotes (`--boot-args "quiet loglevel=3"`).
  Lists such as `--labels` and `--dns` are comma-separated, without spaces.

Keep the file owned by root with mode 0600. After editing it, run
`sudo systemctl restart fc-scaleset`. A misspelled flag or an invalid
value stops the service before it registers anything, with the reason in
`journalctl -u fc-scaleset` (`unknown flag: --max-runner`,
`invalid configuration: vcpus must be 1 or an even number up to 32, not 3`).

An organization scale set with a GitHub App, four runners of 4 vCPUs and
16 GiB each:

```sh
FCS_ARGS=\
  --url https://github.com/your-org \
  --name firecracker \
  --runner-group firecracker \
  --app-client-id Iv23xxxxxxxxxxxxxxxx \
  --app-installation-id 12345678 \
  --app-private-key-file /etc/fc-scaleset/app.pem \
  --max-runners 4 \
  --vcpus 4 \
  --memory-mib 16384 \
  --disk-gib 75
```

The App needs the organization permission *Self-hosted runners: read and
write* (for a repository scale set, the repository permission
*Administration: read and write* instead) and must be installed on the
organization. `--app-installation-id` is the number at the end of the
installation's settings page URL.

A repository scale set with a token, on the Ubuntu 26.04 image, with two
labels:

```sh
FCS_ARGS=\
  --url https://github.com/your-org/your-repo \
  --name fc-ubuntu-26-04 \
  --labels fc-ubuntu-26-04,firecracker \
  --image ghcr.io/pipelineorbit/fc-runner-images/ubuntu-26.04:latest \
  --max-runners 2

GITHUB_TOKEN=github_pat_xxxxxxxxxxxxxxxxxxxxxxxx
```

The token needs *Administration: read and write* on the repository
(fine-grained), or the `repo` scope (classic). An organization scale set
needs *Self-hosted runners: read and write* and *Administration: read* on the
organization, or `admin:org`. An enterprise scale set
(`--url https://github.com/enterprises/your-enterprise`) can only use a
classic token with `manage_runners:enterprise`: GitHub Apps can't register
enterprise runners.

GitHub sets a scale set's labels when it creates it. To change `--labels` or
`--name` later, stop the service, run `fc-scaleset delete` with the
same `--url`, `--name`, `--runner-group` and credentials, then start it again.

The images on GHCR are public, so pulling them needs no login. For a private
registry, log in once as root, which writes `/root/.docker/config.json`:

```sh
echo "$REGISTRY_TOKEN" | sudo oras login ghcr.io -u your-user --password-stdin
```

Pin an image with its digest, for example
`--image ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04@sha256:...`,
to decide yourself when servers move to a new build. With a tag, the service
pulls whatever the tag points to when it starts.

## What setup.sh does

[setup.sh](setup.sh) is safe to run again; rerun it after changing
`FIRECRACKER_VERSION` and `FIRECRACKER_SHA256` in [versions.env](../versions.env).

- Checks the CPU architecture, `/dev/kvm` (loading `kvm_intel` or `kvm_amd`
  if needed) and cgroup v2.
- Installs `nftables`, `e2fsprogs`, `iproute2` and `curl`.
- Installs `firecracker` and `jailer` from the pinned
  [Firecracker release](https://github.com/firecracker-microvm/firecracker/releases)
  into `/usr/local/bin`, after checking the download against the SHA-256
  pinned in `versions.env` (not a checksum file from the same release).
- Turns on IPv4 forwarding (`/etc/sysctl.d/90-fc-scaleset.conf`).
- Installs [network-up](network-up) and `/etc/fc-scaleset/network.env`.
- Installs [fc-scaleset.service](fc-scaleset.service) and,
  the first time, `/etc/fc-scaleset/env` from
  [the example](fc-scaleset.env.example), unless you pass
  `--no-service` (for CI and smoke tests).
- Applies the network rules right away; the service applies them again at
  every start, so they survive reboots.

## Networking

Each microVM has a tap device (`fcs0`, `fcs1`, ...) and a /30 of `--subnet`:
the host side gets the first address, the guest the second. The kernel
configures the guest from its `ip=` argument, so there's no DHCP.

Hetzner, like most dedicated server providers, drops traffic from MAC
addresses it didn't assign, so microVMs can't be bridged onto the uplink.
Instead [network-up](network-up), which the service runs before every start,
masquerades guest traffic out of the uplink, so the network only sees the
server's own MAC and IP. It also:

- drops everything from guests to the host itself (Firecracker answers their
  metadata requests before those reach the tap device)
- drops packets a guest sends from any address but its own: a job has root in
  its microVM and could change the guest's address, and providers lock
  servers that send spoofed traffic. A packet from a tap device has to come
  from an address routed through that device, which is only its guest's /30
  (strict reverse path filtering, in nftables because the kernel's
  `rp_filter` can't be made strict for the tap devices alone)
- drops guest traffic to other guests, private ranges (RFC 1918, CGNAT),
  link-local and multicast addresses, and the other interfaces
- drops outgoing mail (TCP port 25), which providers watch for abuse
- adds exceptions to Docker's `DOCKER-USER` chain if Docker runs on the host,
  because Docker's `FORWARD` policy would otherwise drop guest traffic

The rules are in their own nftables table, `inet fc_scaleset`, and
don't touch other tables. Settings are in
`/etc/fc-scaleset/network.env`: `UPLINK` (detected from the default
route when empty), `TAP_MATCH` (`fcs*`) and `GUEST_RANGE` (`172.16.0.0/12`,
which contains every `--subnet` you use: guest traffic from outside it is
dropped rather than sent out without NAT). Guests have IPv4 only.
[test-network-up.sh](test-network-up.sh) checks these rules, with the
default settings, in network namespaces, so it doesn't touch the server's own
network: `sudo host/test-network-up.sh`.

Guests resolve names with the servers in `--dns` (default `1.1.1.1` and
`8.8.8.8`). Hetzner's own resolvers, `185.12.64.1` and `185.12.64.2`, are
closer: `--dns 185.12.64.1,185.12.64.2`.

## Scratch storage

Each microVM gets its own copy of the prepared root file system in
`/var/lib/fc-scaleset/jail`. On XFS (with reflinks, the default for
new XFS file systems) or btrfs, the copy is instant and shares blocks until
the guest writes. On ext4, `cp --sparse=always` copies the image's data, about
3.5 GB, and parallel copies compete for the disk.

Measured on an Azure `Standard_D8ds_v5` with nested virtualization, from
scaling decision to microVMs booting:

| State directory | 1 microVM | 3 to 4 microVMs at once |
|---|---|---|
| ext4 (local temp disk) | about 6 s | 23 to 37 s |
| XFS (loop file on the OS disk) | under 1 s | 1 to 2 s |

With XFS, jobs were running 12 seconds after the workflow was queued.

Data in the state directory is disposable, so a dedicated XFS volume is a
good fit. For example, with the second drive left out of the RAID in
`installimage`:

```sh
sudo systemctl stop fc-scaleset
sudo mkfs.xfs -f /dev/nvme1n1
echo '/dev/nvme1n1 /var/lib/fc-scaleset xfs defaults,noatime 0 0' | sudo tee -a /etc/fstab
sudo mount /var/lib/fc-scaleset
sudo systemctl start fc-scaleset   # pulls the image again
```

## Sizing

Firecracker uses a few MiB per microVM. Guest memory is only taken from the
host as the guest touches it, but a busy guest's page cache soon touches all
of it, so plan for `--max-runners` × `--memory-mib` and leave 2 to 4 GiB for
the host. vCPUs can be overcommitted, at the cost of slower jobs when all
runners are busy. Disks are sparse: plan for what jobs actually write, plus
the image (about 5 GB) and its prepared copy.

For example, a server with 16 cores, 128 GB of RAM and 2 × 1 TB NVMe runs
`--max-runners 7 --vcpus 4 --memory-mib 16384 --disk-gib 75` with room to
spare.

## More than one scale set per server

Run one service per scale set. Each needs its own `--state-dir`,
`--tap-prefix` (starting with `fcs`, so the network rules cover it, and not
ending in a digit, such as `fcsb`), `--subnet` (inside `172.16.0.0/12`, such as
`172.17.0.0/16`) and `--jail-uid-base` (two microVMs with the same UID weaken
their isolation). The process locks its state directory and tap prefix, so
two instances can't share them by mistake.

For example, a second scale set on the Ubuntu 26.04 image, as a copy of the
unit with its own env file:

```sh
sudo sed 's|/etc/fc-scaleset/env|/etc/fc-scaleset/ubuntu-26.04.env|' \
  /etc/systemd/system/fc-scaleset.service |
  sudo tee /etc/systemd/system/fc-scaleset-ubuntu-26.04.service >/dev/null
sudo install -m 0600 /etc/fc-scaleset/env /etc/fc-scaleset/ubuntu-26.04.env
```

Then, in `ubuntu-26.04.env`, give it another `--name` and `--image`, and add
these lines inside `FCS_ARGS`, anywhere above its last line (which has no
backslash):

```sh
  --state-dir /var/lib/fc-scaleset-ubuntu-26.04 \
  --tap-prefix fcsb \
  --subnet 172.17.0.0/16 \
  --jail-uid-base 20000 \
```

and start it with
`sudo systemctl daemon-reload && sudo systemctl enable --now fc-scaleset-ubuntu-26.04`.
Keep the two `--max-runners` × `--memory-mib` within the server's memory
together.

## The controller and agents (preview)

The controller and agents that replace the single service are being built
([status](https://pipelineorbit.github.io/fc-scaleset/guide/roadmap)). Their
systemd units are here: `fc-scaleset-controller.service`, which runs as its
own system user with its database in `/var/lib/fc-scaleset-controller`, and
`fc-scaleset-agent.service`, which runs as root on every server. The guide's
[controller](https://pipelineorbit.github.io/fc-scaleset/guide/controller) and
[agent](https://pipelineorbit.github.io/fc-scaleset/guide/agent) pages say how
to configure them. Nothing on this page applies to them yet.

## Troubleshooting

- `journalctl -u fc-scaleset`: scaling decisions, job events, and a
  warning with the console log's path for every microVM that ended before it
  ran a job.
- `/var/lib/fc-scaleset/logs/<runner>.log`: the guest's serial
  console (kernel, systemd warnings, `fc-runner`) and Firecracker's messages,
  up to 32 MiB per microVM. Logs older than 7 days are removed hourly.
- `sudo fc-scaleset smoke` (with the service stopped): boots the
  image and runs its smoke test, with the console in your terminal.
- `sudo nft list table inet fc_scaleset`: the guest network rules.

## Upgrading from firecracker-scaleset

The project was called `firecracker-scaleset`, with its guest images in the
same repository. Its binary, service, paths and nftables table now use
`fc-scaleset`, and the images moved to
[pipelineorbit/fc-runner-images](https://github.com/pipelineorbit/fc-runner-images)
(`ghcr.io/pipelineorbit/fc-runner-images/ubuntu-<version>`); the old image
packages no longer get updates. The scale set on GitHub is unaffected: the
new service finds it by `--name`, as before.

On a server set up with the old name, stop and remove the old service, and
move its settings and state to the new paths:

```sh
sudo systemctl disable --now firecracker-scaleset
sudo nft delete table inet firecracker_scaleset
sudo rm -rf /etc/systemd/system/firecracker-scaleset.service /etc/sysctl.d/90-firecracker-scaleset.conf \
  /usr/local/libexec/firecracker-scaleset /usr/local/bin/firecracker-scaleset
sudo mv /etc/firecracker-scaleset /etc/fc-scaleset
sudo mv /var/lib/firecracker-scaleset /var/lib/fc-scaleset
sudo sed -i -e 's|/firecracker-scaleset|/fc-scaleset|g' \
  -e 's|ghcr.io/pipelineorbit/firecrackerscaleset/|ghcr.io/pipelineorbit/fc-runner-images/|g' \
  /etc/fc-scaleset/env /etc/fc-scaleset/network.env
```

If `/var/lib/firecracker-scaleset` is a mount point (see
[Scratch storage](#scratch-storage)), change its line in `/etc/fstab` and
mount it at `/var/lib/fc-scaleset` instead of moving it. Then, from a clone of
this repository, run `sudo host/setup.sh`, install the `fc-scaleset` binary
and run `sudo systemctl enable --now fc-scaleset`.
