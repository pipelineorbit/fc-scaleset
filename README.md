# fc-scaleset

**GitHub Actions runners in [Firecracker](https://firecracker-microvm.github.io/)
microVMs, on servers you run.** Every job gets a fresh microVM with its own
kernel and disk, thrown away when the job is done, the way GitHub-hosted
runners behave.

![The fc-scaleset dashboard: fleet health, capacity, runner activity and the latest events](docs/guide/web-overview.png)

- **A fresh microVM per job.** Each runner boots under jailer, with its own
  root file system copy, unprivileged UID and network slot. Jobs get root and
  Docker inside the guest, never on the host.
- **One controller, many servers.** The controller runs every
  [runner scale set](https://github.com/actions/scaleset) and places runners
  where there's room. An agent on each server boots the microVMs. Agents dial
  out, so servers need no open ports, and never see GitHub credentials.
- **Isolation first.** Guests reach the internet through NAT only: never the
  host, each other, the controller or your private network, unless you allow
  a specific address.
- **Any GitHub, any image.** github.com, GHE.com or GitHub Enterprise Server,
  with a GitHub App or a token. Boot the stock Ubuntu images or your own.
- **See what runs where.** An optional dashboard and Prometheus metrics show
  servers, scale sets, runners and jobs.

## Quickstart

On an x86_64 Linux server with KVM, download the latest release, check it
against the release's checksums, and install it:

```sh
VERSION=$(curl -fsS -o /dev/null -w '%{redirect_url}' https://github.com/pipelineorbit/fc-scaleset/releases/latest) &&
VERSION=${VERSION##*/} &&
base=https://github.com/pipelineorbit/fc-scaleset/releases/download/$VERSION &&
curl -fLO "$base/fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
curl -fLO "$base/SHA256SUMS" &&
grep "  fc-scaleset-$VERSION-linux-amd64.tar.gz$" SHA256SUMS | sha256sum -c &&
tar -xzf "fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
cd "fc-scaleset-$VERSION" &&
sudo host/install.sh all-in-one
```

To also check where the release was built, see
[Additional checks](https://pipelineorbit.github.io/fc-scaleset/guide/install#additional-checks).

Add a GitHub App's key and a scale set to `/etc/fc-scaleset/controller.yaml`:

```yaml
github:
  - name: main
    app:
      clientID: Iv23liexample
      installationID: 12345678
      privateKeyFile: /etc/fc-scaleset/app.pem
scaleSets:
  - name: firecracker
    url: https://github.com/your-org
    github: main
    maxRunners: 2
```

Reload, then target it from a workflow with `runs-on: firecracker`:

```sh
sudo systemctl reload fc-scaleset-controller
sudo fc-scaleset ctl status
```

The [Quickstart](https://pipelineorbit.github.io/fc-scaleset/guide/quickstart)
walks through every step, including creating the GitHub App.

## Documentation

Everything is on the [documentation site](https://pipelineorbit.github.io/fc-scaleset/):

- [Is it a good fit?](https://pipelineorbit.github.io/fc-scaleset/guide/fit):
  which workloads it suits, and when it costs less than GitHub-hosted runners
  or a managed service. Read this first.
- [Installing](https://pipelineorbit.github.io/fc-scaleset/guide/install):
  all in one, a separate controller and a fleet, checking releases, building
  from source, what goes where.
- [Operating](https://pipelineorbit.github.io/fc-scaleset/guide/operating):
  upgrades, backups and restore, networking, sizing, troubleshooting.
- [The controller](https://pipelineorbit.github.io/fc-scaleset/guide/controller)
  and [the agent](https://pipelineorbit.github.io/fc-scaleset/guide/agent):
  every setting, and day-to-day commands.
- [Runner images](https://pipelineorbit.github.io/fc-scaleset/guide/images)
  and the [web UI](https://pipelineorbit.github.io/fc-scaleset/guide/web-ui).
- [Security](https://pipelineorbit.github.io/fc-scaleset/guide/security) and
  the [architecture](https://pipelineorbit.github.io/fc-scaleset/design/): how it
  works, its trust boundaries and what's still open.

Use runners only for private repositories you trust: a pull request from a
fork could otherwise run untrusted code on your servers. Report
vulnerabilities privately as [SECURITY.md](SECURITY.md) describes.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Coding agents follow
[AGENTS.md](AGENTS.md). Released under the [Apache License 2.0](LICENSE).
