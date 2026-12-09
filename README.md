# fc-scaleset

Ephemeral GitHub Actions runners in [Firecracker](https://firecracker-microvm.github.io/)
microVMs, on servers you run. Every job gets a fresh microVM with its own
kernel and disk, thrown away afterwards.

One **controller** runs many [runner scale sets](https://github.com/actions/scaleset),
keeps state in SQLite, and places runners across your servers. One **agent**
per server pulls images and runs the microVMs. Agents connect out to the
controller over TLS; they never receive GitHub App keys or personal access
tokens. Both commands ship in one binary, with an optional embedded web
dashboard and Prometheus metrics.

The [guide](https://pipelineorbit.github.io/fc-scaleset/guide/introduction)
explains configuration and operations. The
[design](https://pipelineorbit.github.io/fc-scaleset/design/) describes the
architecture and its boundaries; its open questions are not implemented
features. Test with private repositories first.

## How it works

1. The controller listens for jobs on GitHub and resolves each scale set's
   image. Agents pull and prepare the images they need.
2. The controller places a runner on a server with room, asks GitHub for its
   just-in-time (JIT) config, and sends the assignment to that agent.
3. The agent boots a microVM through jailer: its own chroot, unprivileged
   UID, root file system copy, tap device and /30 subnet. The JIT config
   travels in memory through Firecracker's metadata service (MMDS), never
   through disk or command-line arguments.
4. The guest blocks metadata before running its runner. The agent clears
   the metadata when the runner is listening.
5. After one job, the guest exits and the agent removes its jail and tap.
   The controller handles the runner's registration and history.

The controller needs an agent API reachable by your agents (port 8443 by
default), and optionally a web listener. Agent servers need no inbound
ports. Guests reach the internet through NAT only.

## Requirements

- **Controller**: Linux with systemd, local disk for SQLite, and outbound
  access to GitHub and image registries. No root or KVM is needed by the
  controller process; the installer runs as root.
- **Agents**: x86_64 Linux with systemd, KVM (`/dev/kvm`) and cgroup v2.
  Ubuntu 24.04 or Debian 12 works on bare metal or with nested virtualization.
  The installer installs the host tools; the agent installs Firecracker
  using SHA-256 hashes built into the binary.
- **GitHub**: a repository, organization or enterprise registration URL and
  [suitable credentials](https://docs.github.com/en/actions/tutorials/use-actions-runner-controller/authenticate-to-the-api).
  Prefer a GitHub App where supported. Credential files live only on the
  controller.
- **Source builds**: Go at the version in [go.mod](go.mod), and Node.js 20
  or newer for the dashboard.

## Build and install

Build from a checkout you trust:

```sh
git clone https://github.com/pipelineorbit/fc-scaleset
cd fc-scaleset
(cd web && npm ci && npm run build)
CGO_ENABLED=0 go build -trimpath -tags ui -o bin/fc-scaleset .
```

For cross-compilation, also set `GOOS=linux GOARCH=amd64` on the Go command.
Without `-tags ui`, the controller has no embedded dashboard.

On a Linux server, install a controller and agent together:

```sh
sudo host/install.sh one-server --binary ./bin/fc-scaleset
sudoedit /etc/fc-scaleset/controller.yaml
sudo systemctl reload fc-scaleset-controller
sudo fc-scaleset ctl status
```

The one-server installer uses `https://127.0.0.1:8443`, creates a short-lived
join token internally and starts both services. Add your GitHub credential
files and scale sets to the controller configuration before expecting jobs.
Use `one-server` for a fresh host or a rerun with both configuration files
already present. It refuses a partial controller-only or agent-only install;
use the explicit role installer to add the missing role without changing
the existing configuration.

For separate machines, install the controller first:

```sh
sudo host/install.sh controller --binary ./bin/fc-scaleset \
  --controller https://ctl.example.com:8443
```

Create a join token on the controller, save it securely in a root-owned mode-0600 file,
and transfer it privately to the agent server. Never pass the token itself
as an argument:

```sh
sudo fc-scaleset ctl join-token create --uses 1 --ttl 1h
# On the agent server:
sudo host/install.sh agent --binary ./bin/fc-scaleset \
  --controller https://ctl.example.com:8443 --join-token-file ./token
```

Use `--ca-file ./ca.pem` when the agent needs an operator-provided CA.
See [host/README.md](host/README.md) for staging, configuration, backups,
upgrades, migration and troubleshooting.

### Release archives and trust

The release workflow builds and tests on pull requests, tag pushes and manual
runs. Only tags matching `v*` publish a GitHub release. The Linux amd64 archive,
`fc-scaleset-linux-amd64.tar.gz`, contains `fc-scaleset` with the UI embedded,
`versions.env`, `host/install.sh`, systemd units, the backup
helper, `host/controller.yaml.example`, `host/agent.yaml.example`, and the
root and host READMEs. Other runs upload the archive as a workflow artifact
without publishing a release. From an extracted archive,
`sudo host/install.sh one-server` finds the binary at `../fc-scaleset`
relative to the installer.

The installer only installs a local binary; it does not download releases.
The accompanying `SHA256SUMS` is not an independent trust anchor.
Build from a reviewed checkout when you need to establish trust from source.
Firecracker downloads made by the agent are checked against hashes pinned
in this repository and built into the binary.

## Configure and run jobs

The controller reads `/etc/fc-scaleset/controller.yaml`. It holds paths to
credential files, not secret values:

```yaml
agents:
  url: https://ctl.example.com:8443
github:
  - name: main
    app:
      clientID: Iv23example
      installationID: 12345678
      privateKeyFile: /etc/fc-scaleset/app.pem
scaleSets:
  - name: firecracker
    url: https://github.com/your-org
    github: main
    image: ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest
    maxRunners: 4
    vcpus: 4
    memoryMiB: 16384
    diskGiB: 75
```

Keep the installer's loopback `agents.url` for a one-server deployment.
Credential files must be mode 0600 and readable by the `fc-scaleset`
controller user. Reload after editing and check the outcome:

```sh
sudo systemctl reload fc-scaleset-controller
sudo fc-scaleset ctl status
sudo journalctl -u fc-scaleset-controller -f
```

Then target the scale set in a workflow:

```yaml
jobs:
  build:
    runs-on: firecracker
    steps:
      - run: echo "Running in an ephemeral Firecracker microVM"
```

One agent serves many scale sets; do not install a service per scale set.
See the [controller guide](https://pipelineorbit.github.io/fc-scaleset/guide/controller)
for labels, sizing, credentials, reload and scale set removal, and the
[agent guide](https://pipelineorbit.github.io/fc-scaleset/guide/agent)
for host configuration and network exceptions.

## Operations

```sh
sudo fc-scaleset ctl servers
sudo fc-scaleset ctl scalesets
sudo fc-scaleset ctl runners
sudo fc-scaleset ctl server drain <server> --wait --timeout 2h
sudo fc-scaleset ctl server uncordon <server>
```

Drain before stopping or upgrading an agent: an agent restart stops its
microVMs, including busy jobs. Upgrade the controller first, then agents one
at a time. Rerunning the installer preserves configuration, credentials and
state, but does **not** restart an active service. Back up the controller
database and copy backups off the host; they include its CA private key.
Agent identity is persistent, sensitive state, not a disposable cache.

Guest images come from
[pipelineorbit/fc-runner-images](https://github.com/pipelineorbit/fc-runner-images)
or your own OCI artifact meeting the
[runner contract](https://pipelineorbit.github.io/fc-scaleset/guide/images).
`fc-scaleset image pull --dir ./image` and `image push --image <ref> --dir ./image`
need no KVM. The standalone `smoke` command needs explicit Firecracker and
jailer paths after an agent install; see [Smoke test](host/README.md#smoke-test).

## Security

- Every microVM runs under jailer with its own chroot and unprivileged UID.
  Jobs have root in the guest; the microVM is the isolation boundary.
- The agent's nftables rules block the host, other guests, the controller,
  private and link-local ranges, spoofed source addresses, and port 25.
  Operator-controlled `network.allow` entries can open specific private
  destinations, but never the host, guests, controller or link-local space.
- GitHub credentials stay in protected files on the controller. JIT configs
  stay in memory, never disk, logs, the kernel command line or arguments.
- Images and registry responses are untrusted: paths and sizes are checked,
  and root file systems are prepared by the unprivileged `fcs-image` user.
- Keep runner groups limited to trusted private repositories. A fork's pull
  request can otherwise run untrusted code on your servers.

Read the [security guide](https://pipelineorbit.github.io/fc-scaleset/guide/security).
Report vulnerabilities through [SECURITY.md](SECURITY.md), not a public issue.

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md). Coding agents follow [AGENTS.md](AGENTS.md).
