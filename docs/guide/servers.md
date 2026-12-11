# Setting up servers

What to decide before you run the installer on a server, and why.
fc-scaleset is made for dedicated servers, and most of this page is about
them. Some of it, like the disk layout, is hard to change once the server
is running, so it's worth getting right first. A VPS is fine for trying it
([Trying it on a VPS](#trying-it-on-a-vps)). The numbers on this page come from a test
fleet: a controller on a 1 vCPU VM, and agents on dedicated servers in
Helsinki (NVMe) and Canada (SATA SSD) and on two smaller machines, running
up to 70 jobs at once.

::: tip The file system matters most: XFS made runners start up to 9 times faster
We ran the same test on the same servers before and after moving the
agents' state directory from ext4 to XFS: 70 jobs at once, each holding its
runner for 4 minutes. Nothing else changed.

| | ext4 | XFS |
|---|---|---|
| Runner start, Helsinki (NVMe): median / slowest | 90 / 180 s | **10 / 15 s** |
| Runner start, Canada (SATA SSD): median / slowest | 136 / 220 s | **17 / 18 s** |
| Highest I/O wait: Helsinki / Canada | 57 / 90% | **3 / 19%** |
| Last of the 70 jobs started, after the first | 226 s | **121 s** |

A runner's start is the time from the agent taking it to the runner
listening for its job: copying the root file system, booting the microVM,
and the runner connecting to GitHub.

On ext4 each runner's start wrote a 3.6 GB copy of the image, and a burst
of runners queued on the disk. On XFS the copy shares the image's blocks
and takes milliseconds. Put `/var/lib/fc-scaleset` on its own XFS partition
([The agent's disk](#the-agent-s-disk)).
:::

## At a glance

| For | Do this | Why |
|---|---|---|
| Agents | Put `/var/lib/fc-scaleset` on its own XFS partition | Each runner gets a copy of its image's root file system. On XFS that's instant; on ext4 it writes the whole image every time, and runners took up to 9 times as long to start. |
| Agents | Run without swap | Swap writes guests' memory, which can hold jobs' secrets, to disk. Runners don't need it. |
| Agents | Keep `reserved.memoryMiB` big enough for the host | Memory isn't overcommitted; what's reserved is all the host gets. |
| Agents | Tune `maxParallelLaunches` to the disk | It limits how many microVMs boot at once on one server. |
| The controller | Let only agents reach port 8443 | Agents need nothing else from it, and the dashboard stays on loopback. |

## Trying it on a VPS

A VPS is a cheap way to try fc-scaleset, and the
[Quickstart](./quickstart) works on one. For running jobs day to day, use
dedicated servers. On a VPS:

- **It needs nested virtualization.** Check for `/dev/kvm` before anything
  else. Many providers don't offer it; some turn it on per VM. Guests run
  more slowly nested than on bare metal.
- **Memory is tight.** With the default `reserved.memoryMiB` of 4 GiB, an
  8 GiB VPS has no room for a 4 GiB runner. Lower it to 1 GiB, or use
  smaller runners ([Memory and CPU](#memory-and-cpu)).
- **The disk is usually one ext4 file system.** That's fine for a few
  runners; each one copies the image's root file system, so they start more
  slowly ([The agent's disk](#the-agent-s-disk)).
- **Its link to the registry may be slow.** The first image download is
  725 MB; see [Downloads](#downloads).

## The agent's disk

### Why XFS

Every runner boots from its own copy of the prepared root file system,
which the agent makes with `cp --reflink=auto --sparse=always`. On a file
system with reflinks, XFS or btrfs, the copy shares the image's blocks until
the guest writes to them. On ext4 it writes every block of the image.

For the stock Ubuntu image, whose root file system takes about 3.6 GB on
disk:

| | ext4 | XFS with reflinks |
|---|---|---|
| Copying one runner's root file system | Writes about 3.6 GB | 21 ms (NVMe) and 32 ms (SATA SSD), no space used |
| Runner taken to listening, Helsinki NVMe, 12 booting at once | 90 s median, 180 s at most, 57% I/O wait | 10 s median, 15 s at most, 3% I/O wait |
| Runner taken to listening, Canada SATA SSD, 12 booting at once | 136 s median, 220 s at most, 90% I/O wait | 17 s median, 18 s at most, 19% I/O wait |

"Taken to listening" runs from the agent taking a runner to the runner
telling GitHub it's ready: the copy, starting Firecracker, booting the guest
and the runner connecting. On ext4 a burst of runners mostly waits for the
disk, and running jobs on that server wait with them. On XFS almost all of
those seconds are the guest booting and the runner connecting.

### A new server

Give `/var/lib/fc-scaleset` its own partition, formatted XFS, and leave the
rest of the system as it is. Recent `xfsprogs` turns reflinks on by default.
Keep the mirroring if the server has two disks.

With Hetzner's `installimage`, from the rescue system, a configuration like
this one installs Ubuntu 24.04 on two NVMe disks in RAID 1, with a 100 GB
root, the rest as XFS for the agent, and no swap:

```text
DRIVE1 /dev/nvme0n1
DRIVE2 /dev/nvme1n1
SWRAID 1
SWRAIDLEVEL 1
BOOTLOADER grub
HOSTNAME fsn1-01
PART /boot ext3 1024M
PART / ext4 100G
PART /var/lib/fc-scaleset xfs all
IMAGE /root/.oldroot/nfs/install/../images/Ubuntu-2404-noble-amd64-base.tar.zst
SSHKEYS_URL /root/.ssh/authorized_keys
```

Run it with `/root/.oldroot/nfs/install/installimage -a -c <file>`;
`installimage` is a shell alias in the rescue system, so a script has to
use the full path. Other providers' reinstall tools usually offer custom
partitioning: add a partition with the mount point `/var/lib/fc-scaleset`
and the type XFS.

After an install with RAID 1, the mirror resyncs for a while (about 30
minutes for 400 GB of NVMe). It uses disk bandwidth, so let it finish before
you measure anything:

```sh
cat /proc/mdstat
```

### An existing server

An ext4 root that fills the disk can't be shrunk while it's mounted, so
moving to XFS means repartitioning, which in practice means reinstalling the
server, and everything on it is lost.

The agent's state directory holds its identity, so take the server out of
the fleet first, then join it again afterwards:

```sh
sudo fc-scaleset ctl server drain fsn1-01 --wait   # on the controller
sudo fc-scaleset ctl server delete fsn1-01
```

Reinstall with the new layout, then install the agent with a new join token
([Installing](./install#each-agent)). The server keeps its name if you keep
the host name, or the `name` in `agent.yaml`.

If the server also runs the controller, as an all-in-one installation does,
the reinstall erases its database, CA, credentials and backups too. In this
order:

1. Drain and delete the server's own agent, as above. Do it before the
   backup: a backup that still has the server would come back with it, and
   the reinstalled agent couldn't join under the same name.
2. Back up the controller ([Backups](./operating#backups)), and copy the
   backup, `controller.yaml` and the credential files it names off the
   server.
3. Reinstall, then run `install.sh all-in-one --no-start`, with the same
   `--controller` if other servers join it. Put back `controller.yaml` and
   the credential files, and restore the backup before the controller's
   first start ([On a new machine](./operating#on-a-new-machine)). No server was
   deleted after the backup, so restore with `--keep-servers`.
4. Run `install.sh all-in-one` again without `--no-start`. It starts the
   controller, and the local agent joins with a new token.

### Check it

```sh
findmnt -no SOURCE,FSTYPE /var/lib/fc-scaleset    # its own device, xfs
xfs_info /var/lib/fc-scaleset | grep -o 'reflink=[01]'   # reflink=1
grep fc-scaleset /etc/fstab                           # mounted on every boot
```

Once the agent has prepared an image, you can try the copy it makes for
each runner. It should take milliseconds, and `filefrag` should list shared
extents:

```sh
f=$(ls /var/lib/fc-scaleset/images/*/rootfs-*.ext4 | head -n 1)
time sudo cp --reflink=auto --sparse=always "$f" /var/lib/fc-scaleset/copy-test
sudo filefrag -v /var/lib/fc-scaleset/copy-test | grep -c shared
sudo rm /var/lib/fc-scaleset/copy-test
```

The scheduler sets aside each runner's whole disk size, as its scale set
declares it, unless `diskOvercommit` is above 1. On XFS a runner's copy only
takes the space its guest writes, so if your jobs write little of their
disk, raise `diskOvercommit` ([The agent](./agent#firecracker-and-images)).

## No swap

Turn swap off on agents, as
[Firecracker's production host setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md#disabling-swapping-to-disk-or-enabling-secure-swap)
recommends. Under memory pressure, swap writes guests' memory to disk, and a
guest's memory is a job's memory, which can hold the secrets its workflow
uses. Runners don't need swap: their memory is never overcommitted, and a
guest whose memory is swapped out slows to a crawl anyway. If the host needs
more headroom, raise `reserved.memoryMiB` instead. If it must have swap,
encrypt it. Leave the swap partition out when you partition the server, or
check that it's off:

```sh
swapon --show    # prints nothing
```

## Memory and CPU

Each runner takes its scale set's memory plus 64 MiB on its server, for
Firecracker and the guest's page tables. The agent offers the server's
memory less `reserved.memoryMiB`, 4 GiB by default, and never more. On a
small server, lower it so a runner fits: an 8 GiB VPS with the default can't
take a 4 GiB runner at all, and with `reserved.memoryMiB: 1024` it takes
one.

vCPUs can be overcommitted with `cpuOvercommit`. The agent offers the
server's CPUs times that, less `reserved.vcpus`. Jobs that mostly wait (on
the network, on GitHub, on `sleep`) share cores well: 70 such jobs ran at
once with `cpuOvercommit: 8`. Jobs that compile or test use their vCPUs, and
overcommitting them makes every job on the server slower. Start at 1 and
raise it while watching job times.

Where guests don't trust each other, turn SMT (hyper-threading) off, so two
guests' vCPUs never share a physical core ([Security](/design/08-security#mixed-trust)).

## How many runners start at once

`maxParallelLaunches` (4 by default) is how many microVMs one server boots
at once. Booting copies the root file system, makes the jail and starts
Firecracker, and on ext4 the copies compete for the disk. The controller
also places a runner on a server only while it has fewer runners
`registering` or `starting` than twice that number, so a burst spreads over
servers instead of queueing behind one disk.

What 70 jobs that each held a runner for 4 minutes looked like across three
servers:

| File system | `maxParallelLaunches` | Most jobs running at once | Last job started after the first | Helsinki, runner taken to listening |
|---|---|---|---|---|
| ext4 | 4 | 63 | 271 s | 57 s median, 106 s at most |
| ext4 | 12 | 70 | 226 s | 90 s median, 180 s at most |
| XFS | 12 | 70 | 121 s | 10 s median, 15 s at most |

On ext4, more launches at once helped only a little: each one was slower,
because the disk was the limit. Keep the default there, and on slow disks
lower it. On XFS a launch barely touches the disk, so raise it on servers
that take many runners at once, and watch `vmstat`'s `wa` column for I/O
wait while a burst starts. With XFS, most of the 121 seconds was runners
already listening and waiting for GitHub to hand them their jobs.

## Downloads

Agents need no inbound ports. They reach out to the controller, to GitHub,
and to the image registries, and they download Firecracker once. The stock
image is a 725 MB download that unpacks to about 4.7 GB, pulled once per
server and image.

On a slow link to the registry, a pull can fail: a server in Singapore
downloading from GitHub's package CDN at about 1.4 MB/s lost the connection
about 8 minutes into each attempt, and every retry starts over
([#68](https://github.com/pipelineorbit/fc-scaleset/issues/68)). Until pulls
resume, keep servers near the registry, or push the image to a registry
close to them ([Runner images](./images)).

## The controller's server

The controller is small. With 70 runners on four servers, a controller on a
1 vCPU VM with 1 GiB of memory used 34 to 36 MiB of memory and 4% of its CPU
at most, and its database grew by about 100 KB a run. Give its server a persistent local
disk for the database, and back it up ([Backups](./operating#backups)).

Agents reach its agent API on port 8443, and nothing else needs to. With
nftables, a table of its own lets only the agents' addresses in, without
touching other tables, such as fail2ban's:

```text
# /etc/fc-scaleset/agents-firewall.nft
table inet fcs_agents_only
delete table inet fcs_agents_only
table inet fcs_agents_only {
  set agents {
    type ipv4_addr
    elements = { 192.0.2.10, 198.51.100.20 }
  }
  chain input {
    type filter hook input priority filter - 5; policy accept;
    iif lo accept
    tcp dport 8443 ip saddr @agents accept
    tcp dport 8443 drop
  }
}
```

Loopback stays open for an agent on the controller's own server, which
connects to `127.0.0.1`. A oneshot unit loads the table at boot, and the
controller requires it, so the controller doesn't start if the rules fail
to load:

```ini
# /etc/systemd/system/fc-scaleset-agents-firewall.service
[Unit]
Description=Let only fc-scaleset agents reach the controller agent API
Before=fc-scaleset-controller.service
After=network-pre.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f /etc/fc-scaleset/agents-firewall.nft
ExecStop=/usr/sbin/nft delete table inet fcs_agents_only

[Install]
WantedBy=multi-user.target
RequiredBy=fc-scaleset-controller.service
```

```sh
sudo nft -c -f /etc/fc-scaleset/agents-firewall.nft    # check it first
sudo systemctl enable --now fc-scaleset-agents-firewall
```

Add a server's address there before it joins, then load the file again with
`sudo nft -f /etc/fc-scaleset/agents-firewall.nft`. Don't restart the unit
to do that: the controller requires it, so restarting it restarts the
controller as well. On an all-in-one server that
other servers join, the same applies
([Let other servers join](./install#let-other-servers-join)). The dashboard
listens on loopback unless you configure otherwise
([Web UI and metrics](./web-ui)).
