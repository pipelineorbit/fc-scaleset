# Installing

An installation has one controller and an agent on each server that runs
runners. `host/install.sh` installs one of three roles:

| Role | Installs | Other servers can join |
|---|---|---|
| `all-in-one` | The controller and an agent on this machine | Only with `--controller` ([Let other servers join](#let-other-servers-join)) |
| `controller` | The controller only | Yes |
| `agent` | An agent only, joined to a controller elsewhere | Not applicable |

The [Quickstart](./quickstart) uses `all-in-one`. This page covers every way
to install, and what the installer puts where. [Operating](./operating)
covers what comes after: upgrades, backups and day-to-day work.

## Requirements

| For | Needs |
|---|---|
| **Controller** | Linux with systemd, local disk for SQLite, outbound HTTPS to GitHub and the image registries, and an address the agents can reach (port 8443 by default). It runs as an unprivileged user, without KVM. |
| **Agents** | x86_64 Linux with systemd, KVM (`/dev/kvm`) and cgroup v2, on bare metal or with nested virtualization. They need no inbound ports. |
| **The installer** | Debian or Ubuntu with `apt-get`, run as root. Ubuntu 24.04 and Debian 12 are tested. |
| **GitHub** | A repository, organization or enterprise to register scale sets in, and a GitHub App or personal access token with [suitable permissions](https://docs.github.com/en/actions/tutorials/use-actions-runner-controller/authenticate-to-the-api). Prefer an app where GitHub supports one. |
| **Building** | Go at the version in [go.mod](../../go.mod), and Node.js 20 or newer for the dashboard. |

On a Hetzner dedicated server, install Ubuntu or Debian with
`installimage`; the default RAID 1 is fine for the operating system. Prefer
a reflink-capable file system for guests' disks
([Storage and sizing](./operating#storage-and-sizing)).

## Get a release

Each [release](https://github.com/pipelineorbit/fc-scaleset/releases) has
these files:

| File | What it is |
|---|---|
| `fc-scaleset-VERSION-linux-amd64.tar.gz` | The archive: the binary with the dashboard built in, `versions.env`, the installer, the systemd units, the backup helper, both configuration examples and the READMEs, in `fc-scaleset-VERSION/`. Its files are owned by root. |
| `fc-scaleset-VERSION-linux-amd64` | The binary on its own |
| `get.sh` | A script that downloads, checks and unpacks a release |
| `fc-scaleset-VERSION.sigstore.json` | The attestation bundle, for checking with cosign |
| `SHA256SUMS` | Checksums of the other files |

### With get.sh

`get.sh` downloads a release, checks that this repository's release
workflow built it from the release's tag, and unpacks it into
`fc-scaleset-VERSION/`. It needs only `curl`, `tar` and `sha256sum`,
installs nothing and doesn't need root. To install a particular release,
set `VERSION` to it, such as `v0.1.0`, instead of the first two lines.

```sh
VERSION=$(curl -fsS -o /dev/null -w '%{redirect_url}' https://github.com/pipelineorbit/fc-scaleset/releases/latest) &&
VERSION=${VERSION##*/} &&
curl -fLO "https://github.com/pipelineorbit/fc-scaleset/releases/download/$VERSION/get.sh" &&
bash get.sh "$VERSION" &&
cd "fc-scaleset-$VERSION"
```

It checks the archive with the first of these that can:

1. `gh`, version 2.102.0 or newer and signed in, as in
   [With gh](#with-gh).
2. On Linux x86_64, the cosign release that `get.sh` pins. It downloads it
   and checks it against the SHA-256 written in the script before running
   it, then checks the archive as in
   [Check it yourself with cosign](#check-it-yourself-with-cosign).
3. Elsewhere, an installed cosign.

It unpacks nothing that failed its check. Run the installer from the folder
it makes. The installer finds the binary at `../fc-scaleset` relative to
itself, so the commands on this site don't pass `--binary`.

`get.sh` itself runs before anything has checked it. It comes over HTTPS
from a release that can't change once published, and it's short: read it
first, or check it with cosign as below. Never pipe it into a shell
(`curl ... | bash`).

### Check it yourself with cosign

The most direct check runs no script of ours: download a pinned cosign,
check it against its SHA-256, and check the release with it. Name the
version, such as `v0.1.0` (the
[releases page](https://github.com/pipelineorbit/fc-scaleset/releases)
lists them):

```sh
VERSION=v0.1.0
COSIGN_VERSION=3.1.6
COSIGN_SHA256=318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6
base=https://github.com/pipelineorbit/fc-scaleset/releases/download/$VERSION
curl -fLo cosign "https://github.com/sigstore/cosign/releases/download/v$COSIGN_VERSION/cosign-linux-amd64" &&
echo "$COSIGN_SHA256  cosign" | sha256sum -c &&
chmod +x cosign &&
curl -fLO "$base/fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
curl -fLO "$base/fc-scaleset-$VERSION.sigstore.json" &&
./cosign verify-blob-attestation --bundle "fc-scaleset-$VERSION.sigstore.json" \
  --new-bundle-format --type slsaprovenance1 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity "https://github.com/pipelineorbit/fc-scaleset/.github/workflows/release.yml@refs/tags/$VERSION" \
  "fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
tar -xzf "fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
cd "fc-scaleset-$VERSION"
```

Each step runs only if the one before succeeded. cosign's version and
SHA-256 are the ones pinned in [versions.env](../../versions.env). With
cosign installed some other way, leave out the three lines that download,
check and `chmod` it, and drop the `./`. The same bundle covers the bare
binary and `get.sh`: put either one in place of the archive in the last
cosign command to check it.

A bundle that comes with the release only carries the repository's name, so
cosign can't tell whether this is still the repository that had that name.
`gh attestation verify` without `--bundle` gets the attestation from this
repository through GitHub's API, which can. GitHub's
[offline verification guide](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/verify-attestations-offline#confirming-the-repository-in-an-offline-environment)
shows how to compare the repository's ID instead.

### With gh

The [GitHub CLI](https://cli.github.com) checks the attestation it gets
from GitHub's API for this repository. It needs version 2.102.0 or newer,
from GitHub's packages: Ubuntu 24.04 and Debian 12 ship older ones, and
versions before 2.102.0 could match `--signer-workflow` and `--source-ref`
more loosely than they're written. It also needs you to be signed in.

```sh
VERSION=$(gh release view -R pipelineorbit/fc-scaleset --json tagName --jq .tagName) &&
gh release download "$VERSION" -R pipelineorbit/fc-scaleset \
  --pattern "fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
gh attestation verify "fc-scaleset-$VERSION-linux-amd64.tar.gz" \
  --repo pipelineorbit/fc-scaleset \
  --signer-workflow pipelineorbit/fc-scaleset/.github/workflows/release.yml \
  --source-ref "refs/tags/$VERSION" --deny-self-hosted-runners &&
tar -xzf "fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
cd "fc-scaleset-$VERSION"
```

### What each check proves

| Check | What it proves | Needs |
|---|---|---|
| `cosign verify-blob-attestation` | This repository's release workflow built the file from that tag. The attestation is signed through [Sigstore](https://www.sigstore.dev) and logged publicly. | `curl` and the pinned cosign, or `get.sh` |
| `gh attestation verify` | The same, with the attestation from GitHub's API for this repository, and that a GitHub-hosted runner built it | `gh` 2.102.0 or newer, signed in |
| `gh release verify-asset "$VERSION" FILE` | The file is the one published in that release, which can't change once it's published | `gh` |
| `sha256sum -c SHA256SUMS --ignore-missing` | The download isn't corrupted. The checksums come from the same place as the files, so they don't prove where the files came from. | Nothing |

### Build from source

From a checkout you trust:

```sh
(cd web && npm ci && npm run build)
CGO_ENABLED=0 go build -trimpath -tags ui -o bin/fc-scaleset .
```

Build on Linux, or add `GOOS=linux GOARCH=amd64` to the Go command. Without
`-tags ui` the controller serves the API and metrics, but no dashboard.
Install from the same checkout, adding `--binary ./bin/fc-scaleset` to every
installer command on this site. Its version is `dev`, which the controller
and the installer don't compare with releases
([Upgrades](./operating#upgrades)).

### Trust

The installer never downloads anything: it installs the binary beside it,
or the one `--binary` names. A release's attestation proves which workflow
run built it, from which commit, but not that the code is safe to run. If
trust has to start from source, build from a reviewed checkout; release
builds aren't reproducible yet, so they can't be compared byte for byte. The
agent downloads Firecracker itself and checks it against SHA-256 hashes
pinned in [versions.env](../../versions.env) and built into the binary,
never against a checksum fetched from the same place.

## All in one

```sh
sudo host/install.sh all-in-one
```

This installs the controller and an agent. The controller's agent API
listens on `127.0.0.1:8443` only, so no other server can join, and the agent
joins it with a short-lived token the installer makes over the controller's
admin socket: there's no token to copy. Then configure your scale sets and
credential files ([The controller](./controller)).

`all-in-one` takes a fresh host, or a rerun where both `controller.yaml` and
`agent.yaml` exist. It refuses half an installation: to add an agent beside
an existing controller-only install, use `install.sh agent` with that
controller's URL and a join token. To add a controller to an agent's host,
use `install.sh controller`; the installer never moves an existing agent to
another controller or replaces its identity.

On an all-in-one server, root can read the controller's files, credentials
included. Install a separate controller where that matters
([Security](./security)).

### Let other servers join

To run runners on this server and on others too, pass the URL the other
servers dial:

```sh
sudo host/install.sh all-in-one \
  --controller https://ctl.example.com:8443
```

The controller's agent API then listens on `:8443`, and `agents.url` in
`controller.yaml` is that URL. The local agent still dials
`https://127.0.0.1:8443`, so it doesn't depend on the route to the public
name: the controller's certificate covers loopback as well as the URL's host
([Agent protocol](/design/04-agent-protocol#tls)). The installer also puts
the public name in the agent's `network.controllerHosts`, so guests can't
reach the controller through it, for example from behind a NAT or load
balancer. The agent resolves that name; if it can't, it boots no microVMs
until it can ([Network rules](/design/03-agent#network-rules)).

Other servers join as they would [a separate controller](#each-agent): make
a join token here, and install `agent` with
`--controller https://ctl.example.com:8443` there. The installer refuses a
loopback URL: without `--controller`, the server is already private.

Weigh this against a separate controller:

- **Security**: this server's jobs run next to the GitHub credentials for the
  whole fleet, and root here can read them. Guests still can't reach the host
  or the controller, and every microVM is still jailed. Use a separate
  controller where that matters ([Security](./security)).
- **Availability**: while this server is down, no server gets new runners,
  though jobs already running on other servers finish. Draining and rebooting
  it pauses placement everywhere, so move to a separate controller once the
  fleet grows.
- **Capacity**: raise `reserved.vcpus` and `reserved.memoryMiB` in this
  server's `agent.yaml` so runners leave room for the controller
  ([The agent](./agent#firecracker-and-images)).
- **Network**: let only your agents' networks reach port 8443. The
  [web UI](./web-ui) stays on loopback unless you configure it otherwise.

### Opening an existing all-in-one

The installer never rewrites configuration. To let other servers join an
all-in-one installed without `--controller`:

1. Keep guests from the public name first. Add it to
   `/etc/fc-scaleset/agent.yaml`, then drain this server, restart the
   agent, and uncordon it
   ([Changing configuration](./operating#changing-configuration)):

   ```yaml
   network:
     controllerHosts: [ctl.example.com]
   ```

2. Set the agent API's listen address and URL in
   `/etc/fc-scaleset/controller.yaml`:

   ```yaml
   agents:
     listen: ":8443"
     url: "https://ctl.example.com:8443"
   ```

3. Restart the controller. A reload refuses these two changes. Running
   microVMs keep running and their jobs finish
   ([The controller restarts](/design/07-failures#the-controller-restarts)).

   ```sh
   sudo systemctl restart fc-scaleset-controller
   ```

4. Let only your agents' networks reach port 8443.

The local agent keeps dialing `127.0.0.1`, and its identity, the CA and join
tokens don't change. Rerunning `install.sh all-in-one --controller` over the
existing configuration fails and points here.

## A separate controller

### The controller

```sh
sudo host/install.sh controller \
  --controller https://ctl.example.com:8443
```

A new controller needs `--controller`: the HTTPS URL agents dial, not a
listen address. Its agent API listens on `:8443`. Let only your agents
reach it. Expose the optional web listener only where operators need it.
The controller makes its own CA on its first start; agents learn to trust it
from their join tokens.

### Each agent

On the controller, make a join token in a file only root can read:

```sh
sudo sh -c 'umask 077; fc-scaleset ctl join-token create --uses 1 --ttl 1h > ./token'
```

Copy it privately to the new server, as a root-owned file with mode 0600,
then install there:

```sh
sudo host/install.sh agent \
  --controller https://ctl.example.com:8443 --join-token-file ./token
rm ./token
```

Add `--ca-file ./ca.pem` if the controller's agent API uses a certificate
from your own CA. The agent deletes its installed copy of the token once it
has joined. Never put a token in a command-line argument, a log or a machine
image. Join tokens can also carry labels and dedications
([Adding servers](./controller#adding-servers)).

The agent installer checks the architecture, KVM and cgroup v2, installs
`nftables`, `e2fsprogs`, `iproute2`, `curl` and `ca-certificates`, and
creates the unprivileged `fcs-image` user that prepares images. The agent
installs the Firecracker release the controller pins, under
`<stateDir>/bin/firecracker-VERSION/`.

## Staging and reruns

`--no-start` installs everything but starts nothing, so you can edit the
configuration and put credential files in place first. To finish a staged
all-in-one install, run `install.sh all-in-one` again without
`--no-start`: it starts the controller, writes a join token to the
`joinTokenFile` that `agent.yaml` names (unless the agent already has an
identity), and starts the agent.

Running the installer again installs the binary and units, keeps existing
configuration, credentials and state, and starts only services that aren't
running. It **never restarts** a running service: [upgrades](./operating#upgrades)
restart them deliberately. On a rerun, pass only the role, and `--binary`
when installing from a checkout.
Connection options are for new installations, and refused once the
configuration exists: to open an all-in-one to other servers later, see
[Opening an existing all-in-one](#opening-an-existing-all-in-one). An
existing `agent.yaml` or `controller.yaml` is checked with the new binary
before anything changes, and the installer says which version it replaces
and whether the controller's next start migrates its database
([Upgrades](./operating#upgrades)).

Before changing anything, the installer refuses:

- a symlink where it would write a file;
- an active or enabled old `fc-scaleset.service`
  ([migrate](#migrating-from-the-single-service) first);
- a missing `/dev/kvm` or cgroup v2 on an agent;
- a join-token file that isn't a nonempty regular file, owned by root with
  mode 0600;
- an existing `controller.yaml` or `agent.yaml` that doesn't validate with
  the new binary. `controller.yaml` is checked as the controller's user, so
  its credential files have to be readable as the service reads them;
- a version older than the installed one, or a controller database that a
  newer version migrated, unless you pass `--allow-downgrade`
  ([Rolling back](./operating#rolling-back)).

## What gets installed

| Path or unit | What it is |
|---|---|
| `/usr/local/bin/fc-scaleset` | The binary, for every role and command |
| `/etc/fc-scaleset/controller.yaml` | Controller: GitHub credential paths, scale sets, the agent API, the optional web UI. Written from [controller.yaml.example](../../host/controller.yaml.example) |
| `/etc/fc-scaleset/agent.yaml` | Agent: the controller's URL, storage, network and capacity. Written from [agent.yaml.example](../../host/agent.yaml.example) |
| `/var/lib/fc-scaleset-controller` | Controller state: the SQLite database with the CA key, and `backups/`. Owned by `fc-scaleset`, mode 0700 |
| `/var/lib/fc-scaleset` | Agent state: its identity, Firecracker, images, jails and logs |
| `/run/fc-scaleset-controller/controller.sock` | The admin socket that `ctl` uses |
| `fc-scaleset-controller.service` | The controller, as the `fc-scaleset` user |
| `fc-scaleset-agent.service` | The agent, as root |
| `fc-scaleset-backup.service`, `.timer` | The daily controller backup ([Backups](./operating#backups)) |

Keep GitHub keys and tokens in their own files, mode 0600 and owned by
`fc-scaleset`. The YAML holds their paths, never their values. When using
the commented examples in a new `controller.yaml`, replace the empty
`github: []` and `scaleSets: []` rather than adding second keys. For private
registries, the controller unit sets `DOCKER_CONFIG=/etc/fc-scaleset/docker`;
agents pulling private images need registry access of their own.

## Migrating from the single service

Earlier versions ran a single `fc-scaleset.service`, sometimes one per scale
set. To move to the controller and agent:

1. Let running jobs finish, then stop and disable every old service:

   ```sh
   sudo systemctl disable --now fc-scaleset.service
   ```

   A clean stop removes its runners from GitHub. Any file left in
   `/var/lib/fc-scaleset/runners` is a runner to remove in GitHub's
   settings. The controller doesn't read that old journal, so keep the files
   until you've cleaned up.
2. Install without starting anything, so the agent never runs with
   settings you haven't moved yet:

   ```sh
   sudo host/install.sh all-in-one --no-start
   ```

3. Move each old env file's settings into `controller.yaml` and
   `agent.yaml`, using the
   [migration table](/design/11-migration-and-plan#migrating-from-the-single-service),
   and put the credential files in place. Agent settings such as the state
   directory, subnet and DNS servers must be in `agent.yaml` now: a controller
   reload doesn't apply them, and the agent's identity stays in the state
   directory it first joined with. An image pinned by digest must be a build
   that meets the [runner contract](./images); older fc-runner-images builds
   don't.
4. Run the installer again without `--no-start`. It starts the controller,
   writes a join token where `agent.yaml` says, and starts the agent.
5. The controller finds each existing scale set on GitHub by name and runner
   group and reuses it. Check with `sudo fc-scaleset ctl status`.

For a separate controller and agents, follow the same order with
`install.sh controller` and `install.sh agent`, both with `--no-start`.

Several old services on one server become one agent and several
`scaleSets` entries. The old state directories, tap prefixes, subnets and
UID ranges aren't needed any more. Remove them only once no process or
registration uses them, and never remove the agent's new identity in
`/var/lib/fc-scaleset/agent/`. The old setup script, service and env file
are gone; `host/network-up` remains only as a reference that
`host/test-network-up.sh` tests.
