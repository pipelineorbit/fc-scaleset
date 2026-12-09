# Runner images

A runner image is what boots in each microVM: a kernel and an ext4 root file
system, published as an OCI artifact. fc-scaleset runs any image that meets
the runner contract on this page, whoever built it and with whatever tools:
[fc-runner-images](https://github.com/pipelineorbit/fc-runner-images)'
Ubuntu images, a fork of them with other tools, or an image built from
scratch on another distribution. The host relies only on what this page says,
and the stock images are one implementation of it. Using your own is a matter
of building it, pushing it to a registry, and setting a scale set's `image`.

![What the host and the guest each do, from boot to exit](../diagrams/runner-contract.svg)

## The contract

This is version 1: fc-runner-images' boot contract, written from the image's
side, plus the `fc-runner: listening` line and certificates to trust.

### What the host gives the guest

| | |
|---|---|
| Machine | An x86_64 Firecracker microVM, on the release the controller pins, with the scale set's vCPUs (1, or an even number up to 32) and memory. No swap. |
| Kernel | The image's `vmlinux`, booted with `console=ttyS0 reboot=k panic=1 pci=off ip=<guest>::<gateway>:<netmask>:<hostname>:eth0:off:<dns1>[:<dns2>]` followed by the scale set's `bootArgs`. The host name is the runner's name. |
| Disk | A fresh copy of the image's root file system as `/dev/vda`, read-write, already grown to the scale set's `diskGiB`. Nothing on it is kept after the microVM ends. |
| Network | One interface, `eth0`, with the IPv4 address, gateway and DNS servers from `ip=`, and no DHCP server. Outbound traffic goes through NAT to the internet; the host, other guests, private ranges other than those the server allows, the controller and port 25 are blocked ([Agent](03-agent.md#network-rules)). No IPv6. |
| Metadata | Firecracker's metadata service (MMDS) version 2 on `eth0`, at `169.254.169.254`, holding a JSON object that's there before the guest boots ([below](#the-metadata)). |
| Entropy | A virtio-rng device. |
| Console | The serial console, `ttyS0`. It goes to a log on the server, and the last 16 KiB of a runner that fails are kept in the controller's database and shown in the UI. |
| Stopping | When the host ends a guest that hasn't exited (an idle runner scaled down, a stop time), it sends Ctrl+Alt+Del and kills the microVM 10 seconds later. |

### The metadata

```json
{"runner": {"jitconfig": "<encoded JIT config>", "caCerts": "-----BEGIN CERTIFICATE-----\n..."}}
```

- `runner.jitconfig` is the runner's just-in-time config: a secret that
  registers this one ephemeral runner.
- `runner.caCerts` is only there when the scale set's GitHub has a
  certificate from a private CA, as a GitHub Enterprise Server may: PEM
  certificates, at most 16 KiB, from the `caFile` of the scale set's
  [`github` entry](10-github-enterprise.md#a-private-ca).
- Once the guest says its runner is listening, the host replaces the whole
  object with `{}`.
- `{"smoke": true}`, instead of `runner`, asks for the image's own test
  ([below](#what-the-guest-does)). Only `fc-scaleset smoke` and image CI send
  it.
- A guest ignores fields it doesn't know, so later versions can add some.

### What the guest does

1. **Boots on its own.** It takes its address, gateway, host name and DNS
   servers from the kernel's `ip=` configuration (fc-runner-images links
   `/etc/resolv.conf` to `/proc/net/pnp`, where the kernel lists the DNS
   servers), doesn't wait for DHCP, and doesn't grow its file system, which
   the host already did.
2. **Reads the metadata**, as MMDS version 2 asks: a token from
   `PUT /latest/api/token` with an `X-metadata-token-ttl-seconds` header,
   then the object from `GET /` with the token in `X-metadata-token` and
   `Accept: application/json`. It retries for at least 30 seconds.
3. **With `runner`, prepares the runner.** It trusts `caCerts`, if present,
   for the runner and the steps it runs on the guest: in the system's
   certificate store, and in `NODE_EXTRA_CA_CERTS`, because JavaScript
   actions run on Node.js, which ignores the system's store. Containers that
   jobs start (`container:` jobs, services, Docker actions) have their own
   stores, as on any self-hosted runner. It blocks the metadata address
   for jobs, with a route or a firewall rule. That's a precaution, since the
   host clears the metadata later anyway.
4. **Starts GitHub's runner** with the JIT config (`run.sh` with
   `--jitconfig`, or `ACTIONS_RUNNER_INPUT_JITCONFIG` in its environment).
   The runner runs one job and exits.
5. **Says when the runner is listening.** It prints `fc-runner: listening`
   on a line of its own on the console once the runner is listening for jobs,
   which the runner announces with `Listening for Jobs`. This is the line the
   agent waits for, and the only one it reads. A runner gets 5 minutes from
   being handed to its server, preparing the microVM included, to get there,
   or it's ended as failed.
6. **Exits after the job.** When the runner exits, the guest prints
   `fc-runner: the runner exited with status <n>` and reboots, which ends the
   microVM (`reboot=k`). A guest still up 30 seconds after GitHub reports its
   job completed is stopped.
7. **Shuts down on Ctrl+Alt+Del** within 10 seconds, as systemd does by
   default.
8. **Keeps secrets off the console.** It never prints the metadata or the
   JIT config there, because the host keeps console tails in the database
   and shows them in the UI.

With metadata it can't read, or neither `runner` nor `smoke`, the guest
prints why and reboots.

**Optional: a smoke test.** With `{"smoke": true}`, the guest runs the
image's own checks, prints `fc-runner: smoke test PASS` or
`fc-runner: smoke test FAIL`, and reboots. `fc-scaleset smoke` boots an image
this way, which tests it without GitHub. The agent never does, so an image
without a smoke test still runs jobs.

Everything else is the image's choice: the distribution and init system, the
tools, the user the runner runs as (fc-runner-images uses `runner`, with
passwordless sudo), Docker or not.

### The runner's version

The image decides which runner version runs. Scale sets turn the runner's
self-updates off, so a runner never downloads another version at
the start of a job. GitHub stops giving jobs to runners that fall too far
behind, so rebuild images as runner releases come out: fc-runner-images does
every week, and its scheduled build fails when its runner is more than 21
days behind. On GitHub Enterprise Server, use a version the server's release
supports ([GHE.com and GHES](10-github-enterprise.md#the-runner-version)).

### Versions

The artifact type carries the contract's version:
`application/vnd.pipelineorbit.firecracker.image.v1` is an image for
version 1. Additions an older image can ignore, such as a new metadata field,
keep the version. A change an older image would get wrong takes a new one,
and agents keep booting images of the previous version for at least one more
release, so images and agents can be upgraded in either order. The
controller and each agent check the version before they use an image
([below](#how-fc-scaleset-checks-an-image)).

## The artifact

One OCI image manifest, in any registry: GHCR, a GitHub Enterprise Server's
container registry, Harbor, ECR, or `registry:2` on the same machine while
developing.

| Part | Media type | Holds |
|---|---|---|
| Artifact type | `application/vnd.pipelineorbit.firecracker.image.v1` | The contract version |
| Kernel | `application/vnd.pipelineorbit.firecracker.kernel.v1+zstd` | `vmlinux`, an uncompressed x86_64 ELF kernel, compressed with zstd |
| Root file system | `application/vnd.pipelineorbit.firecracker.rootfs.ext4.v1+zstd` | `rootfs.ext4`, an ext4 file system, compressed with zstd |
| Image info | `application/vnd.pipelineorbit.firecracker.image-info.v1+json` | Optional: a JSON object about the image, kept with it on each server. fc-runner-images lists its version, commit, kernel and tool versions there. |

- The kernel and root file system layers each declare their uncompressed
  size, in bytes as a decimal string, in the annotation
  `vnd.pipelineorbit.firecracker.uncompressed-size`. The agent sets that much
  disk aside before it pulls, and stops a layer that decompresses to more
  ([Agent](03-agent.md#images)). The root file system's size is also the
  smallest `diskGiB` the image can run with.
- The manifest's `org.opencontainers.image.*` annotations are optional. The
  UI shows `version` and `source` when they're there.

`fc-scaleset image push --image <reference> --dir <directory>` makes the
artifact from a directory with `vmlinux`, `rootfs.ext4` and, optionally,
`image.json`, the layout fc-runner-images' `build.sh` writes. It checks that
the kernel is an x86_64 ELF file and the root file system is ext4,
compresses both, adds the sizes and the artifact type, and pushes with the
registry credentials pulls use, from the Docker config file. Any other tool
that makes the same artifact works too: fc-runner-images' `build.sh push`
uses oras. `fc-scaleset image pull --image <reference> --dir <directory>`
does the reverse, which is also the way to get the stock kernel for an image
of your own.

## Building an image

From least work to most:

- **Change fc-runner-images.** Fork it, change the Dockerfile and provision
  scripts (more tools or fewer, a CA certificate, the runner's version in
  `images/ubuntu/versions.env`), and build with `./build.sh image 24.04`. The
  kernel, `fc-runner` and the smoke test come with it, and its CI shows how
  to build and test on a schedule.
- **Bring your own root file system.** Any x86_64 Linux distribution that
  can do the steps above. Build it however you like (a Dockerfile turned into
  ext4 as fc-runner-images does, debootstrap, mkosi, Packer), and add the
  runner and something that does what `fc-runner` does. On a distribution
  with bash and systemd, copy `fc-runner` and its unit from fc-runner-images.
  Use the stock kernel unless you need something it lacks.
- **Bring your own kernel too.** Start from fc-runner-images' kernel config,
  which is Firecracker's guest config for the series plus the keyboard
  controller (for Ctrl+Alt+Del) and what Docker needs, and use a series the
  pinned Firecracker release supports.

Keep the root file system small, since every microVM gets a copy, and boot
straight to the runner: nothing that waits for the network or downloads at
boot, so the runner listens well within the 5 minutes, which also cover
preparing the microVM.

## Developing an image

On an x86_64 Linux machine with KVM that isn't running an agent (or drain
the server and stop its agent first):

```sh
./build.sh image 24.04                         # in a fork of fc-runner-images, or your own build
sudo fc-scaleset smoke --image output/ubuntu-24.04 \
  --firecracker /var/lib/fc-scaleset/bin/firecracker-VERSION/firecracker \
  --jailer /var/lib/fc-scaleset/bin/firecracker-VERSION/jailer
fc-scaleset image push --image registry.example.com/runners/ubuntu-24.04:dev --dir output/ubuntu-24.04
```

Replace `VERSION` with the agent-installed version and apply matching network
rules before smoke. With an agent still running, isolate state, subnet and
tap prefix too ([smoke procedure](../../host/README.md#smoke-test)).

Then try it with real jobs, on a scale set of its own in a repository kept
for the purpose:

```yaml
scaleSets:
  - name: image-dev
    url: https://github.com/acme/runner-image-tests
    github: acme
    image: registry.example.com/runners/ubuntu-24.04:dev
    maxRunners: 2
```

After each push, `systemctl reload fc-scaleset-controller` resolves the tag
again, and the next runners boot the new build. A runner that fails shows its
end reason and console tail on its page in the UI, and its server keeps the
whole console in `<stateDir>/logs/<runner>.log`. Once a build works, give the
scale sets that should run it its digest (`image: ...@sha256:...`).

On a one-server install, a registry on the same machine is enough:
`docker run -d -p 127.0.0.1:5000:5000 registry:2`, and images named
`localhost:5000/...`. fc-scaleset uses plain HTTP for `localhost` and
`127.0.0.1` only. To run one job without fc-scaleset at all, fc-runner-images'
`run.sh` boots an image with a JIT config made with `gh api`.

## How fc-scaleset checks an image

| When | Who | Checks | If a check fails |
|---|---|---|---|
| A tag resolves to a new digest, or a digest is first configured | Controller | The manifest: a contract version it knows, the kernel and root file system layers, their declared sizes, and a root file system that fits in the scale set's `diskGiB` | The digest isn't rolled out. The scale set keeps the one it has, an event and the UI say why, and a scale set with no usable digest yet gets no runners. |
| Pulling | Agent | The same against the versions the agent knows, then each layer's digest, and its size as it decompresses | The image is `failed` on that server, with the reason, and the scheduler places nothing there that needs it. |
| Preparing | Agent, as the unprivileged `fcs-image` user | `e2fsck`, then `resize2fs` to each disk size | The same. |
| Booting | Agent | `fc-runner: listening` within 5 minutes of the runner reaching its server | The runner fails; three in a row stop the scale set on that server ([Failures](07-failures.md#a-broken-image)). |

Nothing from an image runs on the host: the agent only copies its file
system, checks it and grows it, as an unprivileged user
([Security](08-security.md#what-each-part-could-give-away)).
