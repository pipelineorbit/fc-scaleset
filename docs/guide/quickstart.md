# Quickstart

This page takes one Linux server from nothing to running a GitHub Actions
job in a Firecracker microVM. The controller and the agent both run on that
server. To spread runners over several servers later, see
[Installing](./install).

You need:

- **A server**: x86_64 Linux (Ubuntu 24.04 or Debian 12) with systemd,
  KVM and cgroup v2: a dedicated server, or, to try fc-scaleset cheaply, a
  VPS with nested virtualization. Give it
  room for at least one runner: 2 vCPUs, 4 GiB of memory and 20 GiB of disk
  for the guest, plus what the host needs. For a server you'll keep, read
  [Setting up servers](./servers) first: its disk layout is hard to change
  later.
- **A GitHub organization** you administer, with a private repository to
  test in.

## 1. Check the server

```sh
uname -m                     # x86_64
ls -l /dev/kvm               # exists
stat -fc %T /sys/fs/cgroup   # cgroup2fs
```

If `/dev/kvm` is missing, turn on virtualization in the firmware, or use a
server or VM type that offers nested virtualization.

## 2. Download a release

On the server, download the latest release, check it against the release's
SHA-256 checksums, and unpack it:

```sh
VERSION=$(curl -fsS -o /dev/null -w '%{redirect_url}' https://github.com/pipelineorbit/fc-scaleset/releases/latest) &&
VERSION=${VERSION##*/} &&
base=https://github.com/pipelineorbit/fc-scaleset/releases/download/$VERSION &&
curl -fLO "$base/fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
curl -fLO "$base/SHA256SUMS" &&
grep "  fc-scaleset-$VERSION-linux-amd64.tar.gz$" SHA256SUMS | sha256sum -c &&
tar -xzf "fc-scaleset-$VERSION-linux-amd64.tar.gz" &&
cd "fc-scaleset-$VERSION"
```

The first two lines find the latest release; to install another one, set
`VERSION` to it instead, such as `v0.1.0`. Each step runs only if the one
before succeeded, so nothing is unpacked if the checksum doesn't match. The
archive holds the binary with the dashboard built in, and the installer.

The checksum catches a corrupted or incomplete download. To also check that
this repository's release workflow built the archive from the release's
tag, see [Additional checks](./install#additional-checks).

## 3. Create a GitHub App

In your organization's settings, open **Developer settings > GitHub Apps >
New GitHub App** and set:

- any name and homepage URL;
- **Webhook**: clear **Active**; fc-scaleset doesn't use webhooks;
- **Organization permissions > Self-hosted runners**: Read and write.
  Repository **Metadata: Read-only** is selected for you.

Create it, then on its page:

1. Note the **Client ID** (it starts with `Iv`). fc-scaleset uses the
   client ID, not the app ID.
2. Under **Private keys**, generate a key. Your browser downloads a `.pem`
   file.
3. Under **Install App**, install it on your organization. The installation
   page's URL ends with the **installation ID**:
   `https://github.com/organizations/ORG/settings/installations/12345678`.

GitHub's [authentication guide](https://docs.github.com/en/actions/tutorials/use-actions-runner-controller/authenticate-to-the-api)
lists the permissions for repository scale sets and for tokens instead of an
app.

## 4. Install

On the server, from the release's folder:

```sh
sudo host/install.sh all-in-one
```

This installs the packages the agent needs, creates the `fc-scaleset`
system user for the controller, writes `/etc/fc-scaleset/controller.yaml`
and `/etc/fc-scaleset/agent.yaml`, and starts both services with the daily
backup timer. The agent joins the controller over `https://127.0.0.1:8443`
with a short-lived token the installer makes, then downloads the Firecracker
release the controller pins and checks it against a hash built into the
binary. Within a minute or two the server is ready. Its name is the
server's host name:

```sh
sudo fc-scaleset ctl servers
```

```text
NAME     VERSION  LAST SEEN  LABELS  STATE
server1  v0.1.0   4s ago             ready
```

If it stays `not ready`, `sudo journalctl -u fc-scaleset-agent` says which
host check failed.

## 5. Add the GitHub App's key

Copy the key to the server, then install it so only the controller's user
can read it:

```sh
sudo install -m 0600 -o fc-scaleset -g fc-scaleset ./your-app.private-key.pem /etc/fc-scaleset/app.pem
rm ./your-app.private-key.pem
```

The configuration names files that hold secrets; it never holds a secret
itself.

## 6. Add a scale set

Edit the controller's configuration:

```sh
sudoedit /etc/fc-scaleset/controller.yaml
```

Replace the empty `github: []` and `scaleSets: []` lines with your app and
a scale set. Use your own client ID, installation ID and organization:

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
    vcpus: 2
    memoryMiB: 4096
    diskGiB: 20
```

Leave the `agents` and `firecracker` sections the installer wrote. Without
`image`, the scale set uses the stock Ubuntu 24.04 image,
`ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest`. Raise the
sizes for heavier jobs, as long as the server has room.

Reload, and check that the controller took it:

```sh
sudo systemctl reload fc-scaleset-controller
sudo fc-scaleset ctl status
```

```text
Servers: 1 (1 ready, 0 not ready, 0 lost)

SCALE SET    JOBS  DESIRED  RUNNERS  STATE
firecracker  0     0        none     listening
```

`listening` means the scale set exists on GitHub and waits for jobs. It's
in the organization's **Default** runner group, under **Settings > Actions
> Runner groups**. A rejected reload keeps the old configuration, and
`ctl status` lists why under recent problems.

The agent now pulls the image, a few gigabytes, once. Follow it with
`sudo journalctl -u fc-scaleset-agent -f` until it logs `image ready`.

## 7. Run a job

In a private repository in the organization, add
`.github/workflows/firecracker.yml`:

```yaml
name: Firecracker
on: workflow_dispatch
jobs:
  hello:
    runs-on: firecracker
    steps:
      - run: |
          echo "Hello from $RUNNER_NAME"
          uname -a
          nproc
          free -m
```

`runs-on` is the scale set's name. Run the workflow from the **Actions**
tab. While it runs:

```sh
sudo fc-scaleset ctl runners
```

```text
NAME                 SCALE SET    SERVER   PHASE  AGE
fc-3f1c9a0e7b2d4e61  firecracker  server1  busy   12s
```

The controller registers one runner for the job, the agent boots a microVM
for it, and the runner takes the job. When the job ends, the microVM is
thrown away with its disk. Only its console log stays, for seven days.

Use runners only for private repositories you trust. A pull request from a
fork could otherwise run untrusted code on your server
([Security](./security)).

## 8. Optional: the dashboard

Turn on the [web UI](./web-ui) to see servers, runners and jobs in a
browser. It listens on loopback, so reach it through SSH:

```sh
ssh -N -L 127.0.0.1:8080:127.0.0.1:8080 root@server
```

## When something's wrong

| You see | Check |
|---|---|
| The server stays `not ready` | `journalctl -u fc-scaleset-agent`: a failed host check, such as KVM or cgroup v2, or Firecracker not installed yet. |
| The scale set isn't `listening` | `ctl status` and `journalctl -u fc-scaleset-controller`: the client ID, installation ID, key file permissions (0600, owned by `fc-scaleset`) or the organization URL. |
| The job waits with no runner | `ctl scalesets` for desired runners, the agent log for `image ready`, and whether the server has room for the scale set's size. |
| A runner starts but never takes the job | `runs-on` matches the scale set's name, and the repository may use the runner group. |

[Operating](./operating#troubleshooting) has more.

## Next

- [Installing](./install): more servers, joined to this one or to a
  separate controller, checking releases, building from source and what
  gets installed where.
- [Operating](./operating): upgrades, backups and restore, networking and
  sizing.
- [The controller](./controller) and [the agent](./agent): every setting,
  and what they do.
- [Runner images](./images): use your own image.
