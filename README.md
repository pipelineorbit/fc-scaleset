# fc-scaleset

Ephemeral GitHub Actions runners in [Firecracker](https://firecracker-microvm.github.io/)
microVMs, on a dedicated server you run (a Hetzner box, for example). Every job
gets a fresh microVM with its own kernel, which is thrown away afterwards, the
way GitHub-hosted runners behave.

`fc-scaleset` is a Go command that registers a
[runner scale set](https://github.com/actions/scaleset), listens for jobs and
boots one microVM per runner. It's the Firecracker counterpart of the
[scale set Docker example](https://github.com/actions/scaleset/tree/main/examples/dockerscaleset):
same flags and scaling, microVMs instead of containers.

The guest images it boots come from
[pipelineorbit/fc-runner-images](https://github.com/pipelineorbit/fc-runner-images):
Ubuntu 24.04 and 26.04, a kernel and an ext4 root file system with the runner,
Docker and the usual tools, published to GHCR as OCI artifacts. They're
independent of this repository; any image that follows the
[boot contract](https://github.com/pipelineorbit/fc-runner-images#boot-contract)
and declares its layers' sizes works with `--image`. See
[Runner images](https://pipelineorbit.github.io/fc-scaleset/guide/images) to
build and push your own.

> Status: early. It runs one scale set per process on one server, keeps its
> state in memory (plus a small journal for cleanup after a crash) and has no
> UI. Test it with private repositories first. A [design](https://pipelineorbit.github.io/fc-scaleset/design/) for a
> controller that runs many scale sets on many servers is proposed.

```mermaid
flowchart LR
  GH[GitHub Actions] <-- "long poll (outbound only)" --> S[fc-scaleset]
  S -- "JIT config" --> GH
  REG[(GHCR: kernel + rootfs)] -- "pull at startup" --> S
  S -- "jailer + Firecracker API" --> VM1["microVM: one job"]
  S --> VM2["microVM: one job"]
  VM1 -- "tap, NAT out of the uplink" --> NET[(internet)]
  S -. "JIT config via MMDS" .-> VM1
```

## How it works

1. At startup it pulls the guest image (`--image`), grows a copy of its root
   file system to `--disk-gib`, and creates or reuses the scale set.
2. It long-polls GitHub. The desired number of runners is
   `min(max-runners, min-runners + assigned jobs)`.
3. For each missing runner it asks GitHub for a just-in-time (JIT) runner
   config and boots a microVM through
   [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md):
   its own chroot, its own unprivileged UID, a copy of the root file system,
   its own tap device and /30 subnet, and the JIT config in Firecracker's
   metadata service (MMDS). Nothing secret is on the disk or the kernel
   command line.
4. In the guest, `fc-runner.service` reads the JIT config from MMDS, blocks
   the metadata address so job steps can't read it, and runs the runner once.
   When the job starts, `fc-scaleset` also clears the metadata, in
   case a job with sudo removes the block.
5. After the job the runner exits, the guest reboots, and because it runs with
   `reboot=k`, Firecracker exits. `fc-scaleset` deletes the jail and
   tap device and starts a new microVM if one is needed.

Every connection is outbound: GitHub, the registry, and the guests' NATed
traffic. The server needs no open ports.

## Requirements

- An x86_64 Linux server with KVM (`/dev/kvm`): bare metal, or a VM with nested
  virtualization. Ubuntu 24.04 or Debian 12; [host/setup.sh](host/setup.sh)
  installs the rest. See [host/README.md](host/README.md) for Hetzner.
- Go 1.27.3 or newer to build `fc-scaleset`.
- A repository, organization or enterprise registration URL and
  [suitable GitHub credentials](https://docs.github.com/en/actions/tutorials/use-actions-runner-controller/authenticate-to-the-api):
  a GitHub App (recommended) or a personal access token.
- A scale set name unique within its runner group.

## Quick start

On the server, as root:

```bash
git clone https://github.com/pipelineorbit/fc-scaleset
cd fc-scaleset
host/setup.sh                       # KVM check, firecracker + jailer, networking, systemd unit

go build -o /usr/local/bin/fc-scaleset .
fc-scaleset smoke                   # optional: boot the default image once and test it

$EDITOR /etc/fc-scaleset/env        # URL, scale set name, credentials, sizes: see host/README.md#the-env-file
systemctl enable --now fc-scaleset
journalctl -u fc-scaleset -f
```

The env file holds the command line flags in `FCS_ARGS`, one per line, and
optionally `GITHUB_TOKEN`. Its format, examples for organization,
repository and enterprise scale sets, and the permissions each needs are in
[host/README.md](host/README.md#the-env-file); the installed file is a
commented copy of [host/fc-scaleset.env.example](host/fc-scaleset.env.example).

Then target the scale set from a workflow:

```yaml
jobs:
  build:
    runs-on: firecracker
    steps:
      - run: echo "Running in an ephemeral Firecracker microVM"
```

Custom `--labels` replace the default name label. Include the name explicitly
if you still want workflows to target it. GitHub sets a scale set's labels
when it's created and ignores later changes, so to change them, stop the
service, run `delete` and start again; until then, a warning at startup lists
both sets of labels.

## Run by hand

`fc-scaleset` runs as root (jailer, tap devices and image preparation
need it). With a token in `GITHUB_TOKEN`:

```bash
sudo -E fc-scaleset \
  --url https://github.com/your-org \
  --name firecracker \
  --max-runners 4 \
  --vcpus 4 --memory-mib 16384 --disk-gib 75
```

With a GitHub App:

```bash
sudo fc-scaleset \
  --url https://github.com/your-org \
  --name firecracker \
  --app-client-id Iv23xxxxxxxxxxxxxxxx \
  --app-installation-id 12345678 \
  --app-private-key-file /etc/fc-scaleset/app.pem
```

`--token` takes precedence over `GITHUB_TOKEN`, and complete GitHub App
credentials over a token. Flag values can be visible in process arguments, so
prefer `GITHUB_TOKEN` or `--app-private-key-file`.

## Flags

Scale set and credentials:

| Flag | Default | Description |
|------|---------|-------------|
| `--url` | Required | Registration URL (repository, organization or enterprise). |
| `--name` | Required | Scale set name, unique within its runner group. |
| `--labels` | Scale set name | Workflow targeting labels; comma-separated or repeated. |
| `--runner-group` | `default` | Runner group name. |
| `--min-runners` | `0` | Idle runners kept ready in addition to the assigned jobs. |
| `--max-runners` | `2` | Upper bound on runners, and on microVMs on this server. |
| `--idle-timeout` | `10m` | Remove runners above the desired count after they've been idle this long (`0`: never). |
| `--max-runner-lifetime` | `6h` | Stop a runner's microVM after this long, busy or not (`0`: never). |
| `--app-client-id` | Unset | GitHub App client ID. |
| `--app-installation-id` | Unset | GitHub App installation ID. |
| `--app-private-key` | Unset | GitHub App private key PEM contents. |
| `--app-private-key-file` | Unset | File with the GitHub App private key. |
| `--token` | `GITHUB_TOKEN` | Personal access token, as an alternative to a GitHub App. |
| `--log-level` | `info` | `debug`, `info`, `warn` or `error`. |
| `--log-format` | `text` | `text`, `json` or `none`. |

MicroVMs and the host:

| Flag | Default | Description |
|------|---------|-------------|
| `--image` | `ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest` | Guest image: an OCI reference, or a directory with `vmlinux` and `rootfs.ext4` (as [fc-runner-images](https://github.com/pipelineorbit/fc-runner-images)' `build.sh` writes them). |
| `--vcpus` | `2` | vCPUs per microVM: 1 or an even number up to 32. |
| `--memory-mib` | `8192` | Memory per microVM. |
| `--disk-gib` | `40` | Root disk per microVM. Sparse: only written blocks use space. |
| `--state-dir` | `/var/lib/fc-scaleset` | Images, jails, console logs and runner records. |
| `--firecracker`, `--jailer` | `/usr/local/bin/...` | The binaries `host/setup.sh` installs. |
| `--subnet` | `172.16.0.0/16` | Each microVM gets a /30 of it. |
| `--tap-prefix` | `fcs` | Tap devices are `<prefix><slot>`. Must not end in a digit. |
| `--jail-uid-base` | `10000` | Each Firecracker process runs as this UID plus its slot number. |
| `--dns` | `1.1.1.1,8.8.8.8` | One or two DNS servers for the guests. |
| `--boot-args` | Unset | Extra guest kernel arguments. |

Runner counts must be nonnegative, `--min-runners` must not exceed
`--max-runners`, and `--subnet` must have room for `--max-runners` microVMs.
Invalid settings fail before anything is registered, and the host is checked
(root, `/dev/kvm`, binaries, tools) before the scale set is touched.

Other commands:

| Command | Does |
|---------|------|
| `fc-scaleset delete --url ... --name ...` | Deletes the scale set from GitHub. It fails if there's no scale set with that name in the runner group. |
| `fc-scaleset image pull [--image ...]` | Pulls the image and prepares its root file system, as the main command does at startup. With `--dir <directory>`, writes the image's `vmlinux`, `rootfs.ext4` and `image.json` there instead, and needs no root. |
| `fc-scaleset image push --image <ref:tag> --dir <directory>` | Makes an image from a directory with `vmlinux`, `rootfs.ext4` and optionally `image.json`, and pushes it. Needs no root or KVM. |
| `fc-scaleset smoke [--image ...]` | Boots one microVM that runs the image's smoke test instead of a runner, and exits non-zero if it fails. It uses the same state directory and tap devices as the service, so stop the service first or pass another `--state-dir`, `--tap-prefix` and `--subnet`. |

## Scaling, failures and shutdown

- Each runner runs one job. A microVM that ends before its runner took a job
  (a crash, a bad image) is removed from GitHub and replaced on the next
  message from GitHub, within a minute, not at once.
- Three runners in a row that fail to start or end before taking a job (no
  disk space, a broken image, no network in the guest) stop the application,
  rather than registering runners that never run anything. A runner that
  starts a job resets the count, even when the job was so short that its
  microVM ended before GitHub reported the start. Under systemd, the service
  restarts after 15 seconds.
- MicroVMs whose job has completed keep their slot until they exit, normally
  within seconds. If one is still running after 30 seconds, it's stopped.
- Surplus idle runners (after cancelled jobs, or when demand drops below
  `--min-runners` plus the assigned jobs) are removed once they've been idle
  for `--idle-timeout`. GitHub refuses to remove a runner that has just been
  given a job, so that one stays.
- `SIGINT` or `SIGTERM` kills every microVM, busy ones included, removes
  their runners and closes the message session. The scale set stays
  registered, so the next start reuses it; use `delete` to remove it.
- After a crash or power loss, the next start kills leftover Firecracker
  processes, deletes leftover jails and tap devices, and removes the runners
  recorded in `<state-dir>/runners` from GitHub.

Each microVM's serial console and Firecracker's own messages are in
`<state-dir>/logs/<runner name>.log`, up to 32 MiB each, kept for 7 days.
When a microVM ends before its job is reported as started, the warning in the
log says where its console log is.

## Logging

`--log-level debug --log-format json` logs every scale set message, as the
Docker example does: the initial message carries `scaler.initial: true` and
the session statistics, empty polls have `scaler.hasMessage: false`, and
acquisitions log the requested and acquired runner request IDs. Logs never
contain credentials or JIT configs, but repository and workflow names are in
them; protect them accordingly.

## Security notes

- Jobs have passwordless sudo in their microVM, as on GitHub-hosted runners.
  The microVM, not the user, is the boundary: Firecracker, jailer's chroot and
  seccomp filters, and a separate UID per microVM.
- A job can therefore read its own runner's credentials: the JIT config
  stays in the runner processes' environment, and the live credentials in
  `Runner.Listener`'s memory, both reachable by a job running as the same
  user or as root. That's the same as on GitHub-hosted runners. The config
  only identifies that one ephemeral runner, which is deleted after the job,
  so it gives a job nothing it doesn't already have. Blocking the metadata
  service and clearing it once the job starts keep the config out of easy
  reach (job containers, a stray `curl`), not away from a determined job.
- Guests reach the internet through NAT only. [host/network-up](host/network-up)
  blocks them from the host, each other, private and link-local ranges, and
  outbound mail (port 25), and drops anything a guest sends from an address
  other than its own.
- Don't use the scale set for public repositories: a pull request from a fork
  could run code on your server's network. Put it in a runner group limited to
  the repositories that need it.

To report a vulnerability, follow [SECURITY.md](SECURITY.md) rather than
opening a public issue.

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md) before you open a pull request. AI
coding agents follow [AGENTS.md](AGENTS.md).

```bash
go test -race ./...
go vet ./...
grep -rlE '^#!/usr/bin/env bash' --exclude-dir=.git . | xargs shellcheck
```

The Go tests use fakes for GitHub, Firecracker's API and the registry; they
don't need KVM, root or credentials. Booting a real microVM is covered by the
`smoke` job in [CI](.github/workflows/ci.yml): on a GitHub-hosted runner with
KVM, it runs `host/setup.sh` and `fc-scaleset smoke` with the published
Ubuntu 24.04 image. The `network` job runs
[host/test-network-up.sh](host/test-network-up.sh), which checks
`host/network-up`'s guest isolation, forged source addresses included, in
network namespaces, and then the rules of the coming agent
([design](docs/design/03-agent.md#network-rules)) the same way; it needs root
but leaves the machine's own network alone. The `e2e` job runs a job from a
test repository through the coming controller and agent
([host/test-e2e.sh](host/test-e2e.sh)).

| Path | Contains |
|------|----------|
| `*.go` | The command: flags, scaler, host preparation |
| [internal/firecracker](internal/firecracker) | Jailer and the Firecracker API |
| [internal/network](internal/network) | Slots, tap devices |
| [internal/image](internal/image) | Pulling OCI artifacts, preparing root file systems |
| [host](host) | Server setup, networking, systemd unit |
| [versions.env](versions.env) | The Firecracker release `host/setup.sh` installs, and its SHA-256 |
| [docs](docs/README.md) | The [documentation site](https://pipelineorbit.github.io/fc-scaleset/), with the proposed design for a controller and agents |
