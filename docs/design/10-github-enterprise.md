# GHE.com and GitHub Enterprise Server

A scale set's `url` says which GitHub it's on: github.com, an enterprise's
subdomain of GHE.com (GitHub Enterprise Cloud with data residency), or a
GitHub Enterprise Server (GHES). The scaleset client works out every address
it calls from that URL, so a scale set moves between them by changing its URL
and its credentials. A GHES whose certificate comes from a private CA, or
that sits on a private network, needs a setting or two more.

## Pointing a scale set at another GitHub

| GitHub | Scale set `url`: an organization, repository or enterprise | API, worked out from it |
|---|---|---|
| github.com | `https://github.com/acme`, `https://github.com/acme/app`, `https://github.com/enterprises/acme` | `https://api.github.com` |
| GHE.com | `https://octocorp.ghe.com/acme`, `https://octocorp.ghe.com/acme/app`, `https://octocorp.ghe.com/enterprises/acme` | `https://api.octocorp.ghe.com` |
| GitHub Enterprise Server | `https://github.example.com/acme`, `https://github.example.com/acme/app`, `https://github.example.com/enterprises/acme` | `https://github.example.com/api/v3` |

Any host other than github.com and the subdomains of ghe.com is taken for a
GHES. That's actions/scaleset's rule, and ARC's.

Credentials belong to one GitHub: an App or a token made on github.com means
nothing to GHE.com or a GHES, and the other way round. So a `github` entry
serves scale sets on one GitHub. The controller checks that every scale set
naming an entry has the same scheme and host, and refuses a config that mixes
them. The rest works the same on all three: Apps (recommended) or tokens with
the same permissions, runner groups, labels, and enterprise scale sets with a
classic token.

```yaml
github:
  - name: ghes
    app:
      clientID: Iv1.0123456789abcdef
      installationID: 4
      privateKeyFile: /etc/fc-scaleset/ghes.pem
    caFile: /etc/fc-scaleset/ghes-ca.pem   # only for a certificate from a private CA
  - name: octocorp
    tokenFile: /etc/fc-scaleset/octocorp.token

scaleSets:
  - name: linux
    url: https://github.example.com/platform
    github: ghes
  - name: linux-eu
    url: https://octocorp.ghe.com/acme
    github: octocorp
```

On GHES releases before 3.18, a GitHub App's tokens need its numeric App
ID where the config says `clientID` (quote it: `clientID: "4"`), because
those releases accept only the App ID in the token the controller signs.
From 3.18 on, either ID works.

The UI links each job to its run on the GitHub it ran on.

## GitHub Enterprise Server

GHES 3.9 or later: runner scale sets came with that release, and ARC needs it
too. On an older one the worker can't create the scale set, and its status
shows GitHub's answer.

### A private CA

If the server's certificate comes from a CA that machines don't trust out of
the box, set `caFile` on the entry: the PEM certificates of that CA, and of
any intermediate CA the server doesn't send. The file may hold only
certificates, at most 16 KiB of them, so a private key or a whole system
bundle given by mistake is refused, and the certificates fit in a guest's
metadata next to its JIT config. There's no setting that turns
verification off.

- The controller trusts these certificates, as well as the system's, in the
  clients of that entry's scale sets. Nothing changes on the controller's
  machine.
- Runners need them too, and get them without a custom image: the controller
  sends them with the JIT config, the agent puts them in the guest's
  metadata, and the guest trusts them before it starts the runner, in the
  system's store and for Node.js
  ([Runner images](09-runner-images.md#the-metadata)). An image that doesn't
  do that has to carry the CA itself.
- A changed file takes effect on reload: the workers that use it restart, and
  runners booted from then on get the new certificates.
- Containers that jobs start (`container:` jobs, services, Docker actions)
  have their own certificate stores, and so do tools such as Python's
  `certifi` and Java's keystore. They need the CA set in the workflow or
  built into their images, as on any self-hosted runner.
- Registries with a certificate from the same CA, such as the GHES's own
  container registry, aren't covered by `caFile`, which is only for GitHub:
  add the CA to the system's store on the controller and on every server,
  since that's what the registry client trusts.

### A private network

Guests can't reach private addresses ([Agent](03-agent.md#network-rules)),
which is where a GHES often is. Tell each agent what its guests may reach, in
`/etc/fc-scaleset/agent.yaml`:

```yaml
network:
  dns: [10.0.0.2, 10.0.0.3]   # resolvers that know the GHES's name
  allow:                      # private addresses guests may reach, with a port where possible
    - 10.20.0.15:443          # the GHES, HTTPS only
    - 10.20.0.40:9000         # its Actions storage, if guests use it directly
```

- **`dns`**: private resolvers are allowed on port 53, so guests resolve
  internal names with them.
- **`allow`**: guests may reach these entries through whichever interface
  the host routes them to (a private VLAN, a VPN), with NAT there as on the
  uplink. List what runners and jobs need on the private network: the GHES,
  its Actions storage if guests use it directly (a MinIO on port 9000, say),
  a package mirror. Give ports: the GHES's `:443`, and `:22` if jobs use Git
  over SSH, keep its management console and administrative SSH (8443 and
  122) out of jobs' reach; an entry without a port opens every port but 25.
  Don't list a proxy, a router or a whole range unless jobs should reach
  everything behind it. No entry can open the host, other guests,
  link-local addresses (where cloud metadata services live) or the
  controller: those are dropped before the entries are consulted
  ([Agent](03-agent.md#network-rules)).
- `systemctl reload fc-scaleset-agent` is meant to apply changes to either
  without stopping microVMs, but isn't implemented yet
  ([issue 41](https://github.com/pipelineorbit/fc-scaleset/issues/41)):
  until then, drain and restart the agent. Each server's page in the UI
  shows both, so a server set up differently from the rest is easy to spot.
- The entries hold for every guest on the server. Keep scale sets whose jobs
  shouldn't reach those addresses on other servers
  ([Security](08-security.md#mixed-trust)).
- Addresses in the guests' own subnet (`network.subnet`, 172.16.0.0/16 by
  default) can't be allowed: give the agent a subnet that doesn't overlap
  them. Inside the guest, Docker's default networks (172.17.0.0/16, and more
  from 172.16.0.0/12 and 192.168.0.0/16 as jobs create them) would capture
  traffic to addresses in them, so an image for such a network moves them
  with `bip` and `default-address-pools` in `/etc/docker/daemon.json`.

### The runner version

A GHES release is tested with the runner version it offers on its own New
runner page. The stock images follow the newest runner, which github.com and
GHE.com need. If your GHES needs an older one, build an image with that
version: in a fork of fc-runner-images it's `RUNNER_VERSION` in
`images/ubuntu/versions.env`
([Runner images](09-runner-images.md#building-an-image)). Runners never update
themselves here, so the image's version is the one that runs.

## GHE.com

Nothing beyond the URL, and credentials made on GHE.com. Guests reach it over
the internet as they reach github.com. If outbound traffic from your servers
or the controller is filtered, allow the hostnames and the addresses for your
enterprise's region that
[Network details for GHE.com](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency/network-details-for-ghecom)
lists.

## Proxies and closed networks

- The controller and agents use `HTTPS_PROXY` and `NO_PROXY` from their
  environment, set in a systemd drop-in, for GitHub, registries and the
  Firecracker download: the scaleset client and the registry client both
  follow Go's proxy settings.
- Guests don't get proxy settings from fc-scaleset in the first version. If
  jobs need a proxy, build an image with it, and list the proxy in `allow`
  if it's private.
- Images can come from the GHES's container registry, or any other private
  one: the controller and agents use the credentials in their Docker config
  files ([Agent](03-agent.md#images)).
- Without internet access, nothing needs github.com when the scale sets are
  on a GHES, except where the defaults point there. Copy the stock images to
  your own registry (`fc-scaleset image pull --dir`, then `image push`, or
  `oras copy`) and set `image`. Install Firecracker on the servers yourself
  and set `firecracker.firecrackerBin` and `jailerBin`
  ([Agent](03-agent.md#firecracker)).

## When it doesn't work

| What you see | Likely cause |
|---|---|
| The scale set's status shows `x509: certificate signed by unknown authority` | No `caFile`, or not the CA that signed the server's certificate |
| The scale set's status shows `401` or `404` as it starts | Credentials from another GitHub, an App not installed where the URL points, or a GHES older than 3.9 |
| Runners never listen, and the console tail on a runner's page has the runner failing to resolve or connect to the GHES | Guests can't get there: a missing `allow` entry, `dns` that can't resolve the name, or an image that doesn't trust the CA |
| Jobs fail uploading or downloading artifacts or caches | Something else jobs reach, such as the Actions storage, isn't reachable from guests |

Problems with guests' network show up per server: the scale set's breakers
open on servers whose guests can't get there, and it keeps running on the
others ([Failures](07-failures.md#mistakes)).
