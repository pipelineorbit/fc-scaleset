# Security

The controller keeps GitHub credentials off agent servers. Servers get only
what they need to run their own microVMs. The guest isolation rules are in
[Agent](03-agent.md#network-rules). This page lists where each secret
lives, what each trust boundary protects, and what an attacker gets from
each part.

![Trust boundaries and where secrets live](../diagrams/trust.svg)

## Where secrets live

| Secret | Lives | Never |
|---|---|---|
| GitHub App private keys, tokens | Files on the controller host, named in the config, readable only by the controller's user | In the config file, the database, logs, or on servers |
| JIT runner configs | The controller's memory until the runner leaves `starting`, 10 minutes at most; the agent's memory; the microVM's metadata until its runner is listening | On any disk, or in the database |
| Server tokens | Made by the agent, kept in its `identity.json` (mode 0600, root); the controller has only a SHA-256 | In logs, or ever sent by the controller |
| Join tokens | A SHA-256 of the secret in the database, until they expire or are deleted, used up or not, so a lost answer to a token's last join can be retried; on a new server, only until it has joined | In logs |
| The controller's CA key | The database, so backups carry it | On servers (they get the certificate only) |
| UI password | A bcrypt hash in a file on the controller | In the database |
| UI sessions | A hash in the database; the cookie in your browser | Readable by page scripts (`HttpOnly`) |
| Metrics token | A file on the controller | In logs |

The controller refuses to start when a file holding a secret (an App's
private key, a token, the UI password, the metrics token, a TLS key) is
readable by anyone but its owner, and its errors never quote a value that
was meant to be a path to one.

Apart from the CA key, the database holds no secret that grants access: token
and session hashes, and history. It does hold repository and workflow names,
runner names, and for 7 days the console tails of runners that failed before a
job started. Those are guest output: the runner's own messages, and anything a
guest wrote to its console. The UI shows them as plain text, and a tail is
dropped when a late job message shows the runner did run a job. Protect
backups like the controller's other secrets, since they hold its CA key.

## Boundaries

| Boundary | Protected by |
|---|---|
| Controller and GitHub | HTTPS; the scale set's GitHub App (recommended) or token, with [suitable permissions](https://docs.github.com/en/actions/tutorials/use-actions-runner-controller/authenticate-to-the-api) |
| Agents and the controller | TLS 1.3, verified against the controller's CA carried in the join token, before anything is sent, or a certificate you provide; a per-server bearer token; numbered runs, so a stale process can't act |
| Each agent and other servers' work | The token identifies one server, and every read and change is limited to that server's runners |
| A microVM and its host | Firecracker, jailer's chroot and seccomp filters, a UID per microVM, and nftables rules: guests can't reach the host, each other, private ranges other than the addresses the server allows, the controller, or port 25, and can only send from their own address |
| A guest image and its host | The image's file system is checked and grown by an unprivileged user, not root, and each part may only be as big as the image declares |
| You and the web UI | A password, rate limits, an `HttpOnly`, `SameSite=Strict` session cookie, TLS unless on loopback |
| You and `ctl` | The admin socket: mode 0600, in a directory only the controller's user can open |

## What each part could give away

**A job**, in its microVM, has root there. It can read its runner's JIT
config: `fc-runner` blocks the metadata address before it starts the runner,
and the agent clears the metadata once the runner is listening, but the
config stays in the runner's environment (`/proc/<pid>/environ`).
It only identifies that one ephemeral runner, which is already running this
job. A job can't reach
the agent (the host is blocked), other microVMs, or the controller, and it
can't send from another guest's address, or from one outside the guests'
range, which would leave without NAT. It can reach the private addresses and
ports its server allows (`network.allow`, such as a GitHub Enterprise
Server's HTTPS port), so keep that list to what jobs need, with ports, and
leave out anything that forwards traffic, such as a proxy, which opens
whatever it reaches. The server decides that list, not the controller, and
no entry can open the host, other guests, link-local addresses or the
controller: those are dropped before the list is consulted
([Agent](03-agent.md#network-rules)). Firecracker microVMs share the host's
CPU cores, so for jobs you don't trust to share hardware, see
[Mixed trust](#mixed-trust).

**A join token** that isn't used up lets whoever holds it add a server, which
then runs the jobs of every scale set that may land on it, secrets included:
the same power as a GitHub runner registration token. Tokens are good for one
join within an hour by default. Make one per server, delete the ones you
don't use, and give pools that run sensitive jobs dedicated labels, which a
server joined with another pool's token doesn't get.

**A server**, as root, has its server token, so it can:

- read the assignments of runners placed on it, JIT configs included (it runs
  those jobs anyway, as any self-hosted runner's host can read its jobs);
- report false state about itself. It can refuse every runner, but a refusal
  holds and then backs off the server, so it can't make the controller
  register and remove runners in a loop. It can keep runners past their stop
  times, but the controller ends them 5 minutes later and counts that against
  the server. It can claim more room than it has, which draws more of the
  runners that may land on it; the controller can't check that. Reports are
  capped part by part ([Agent protocol](04-agent-protocol.md#limits)), so it
  can't flood the controller's database.

It can't see other servers' assignments, get GitHub credentials, register
runners, or change its labels: those come from its join token and
`ctl server label`, so it can't claim a label to attract another scale set's
jobs. Delete it with `ctl server delete` and its token stops working at once.
The join token that brought it in is gone from its disk once it has joined,
so taking over one server doesn't let an attacker join more. The server token
is a bearer secret: keep `<stateDir>/agent/` out of machine images and
backups, since a copy is the same server
([Failures](07-failures.md#mistakes)).

**The controller host** has everything: with the GitHub credentials, an
attacker can register runners and receive any scale set's jobs and their
secrets. It doesn't give root on servers: agents only install Firecracker
releases whose hashes they were built with, prepare images unprivileged, and
run guests in jails. Nor can it open a server's private network to guests:
each server sets what its guests may reach. Protect the controller the way you'd protect the GitHub
credentials:

- The controller runs as its own unprivileged user, with systemd hardening
  (`NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, a private `/tmp`,
  `StateDirectory`, `RuntimeDirectory`). Credentials can come from files only
  that user reads, or through systemd's `LoadCredential=`.
- It needs no root, KVM or open ports beyond the agent API and, if you want,
  the web listener.
- Anything that terminates TLS in front of the agent port sees server tokens
  and JIT configs, so trust it as much as the controller
  ([Agent protocol](04-agent-protocol.md#tls)).

**A database backup** holds the CA key, besides history and hashes. With it,
and a place on the network between the agents and the controller, someone
could pose as the controller: collect the server tokens agents send, and use
them to receive those servers' runners. Keep backups as safe as the
controller host. Restoring one can't bring back a server or a join token
revoked since it was taken
([Storage](05-storage.md#backups-restores-and-losing-the-database)).

**Whoever can push to a scale set's image repository** can run code in all of
its guests, and so read its jobs' secrets, once the new build's tag is
resolved. Pin digests for pools that run sensitive jobs
([Mixed trust](#mixed-trust)). An image can't harm the host: each part may
only be as big as the image declares, the agent prepares it as an
unprivileged user, and guests run in jails.

**The UI password** shows everything in the database, read-only, for every
organization and repository the controller serves: the UI has one user. It
changes nothing in the first version.

## Mixed trust

Scale sets for groups that shouldn't share anything, such as two
organizations with different trust:

- Give each its own servers: a join token per pool, with the pool's label
  dedicated (`ctl join-token create --labels pool=a --dedicated pool`), and
  `serverLabels: {pool: a}` on that pool's scale sets. Dedicated labels keep
  scale sets that don't ask for the pool off its servers.
- Run the controller on its own host. When a server also runs the controller,
  as in the all-in-one setup, root on that server can read the GitHub
  credentials: the two are one trust domain. If other servers join that
  all-in-one, its jobs run next to the credentials for the whole fleet.
- Turn off SMT (hyper-threading) on servers whose guests don't trust each
  other, as [Firecracker's production host setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md)
  recommends, so two guests' vCPUs never share a physical core.
- Turn off swap on agents, as the same guide recommends, so guests' memory,
  and the secrets jobs hold in it, is never written to disk. Runners don't
  need swap: memory isn't overcommitted
  ([Storage and sizing](/guide/operating#storage-and-sizing)).
- Pin image digests (`image: ...@sha256:...`) for sensitive pools, so a new
  build reaches them only when you choose. A digest names exact bytes, not
  who published them.
- A server's `network.allow` holds for every guest on it. Give scale sets
  whose jobs shouldn't reach those addresses servers of their own, and keep
  the entries to the ports jobs need.

## Defaults that matter

- Agents and controller only speak TLS 1.3 to each other: both ends are
  fc-scaleset.
- The agent API answers nothing useful without a token. Joining is
  rate-limited per address, and every request has size limits
  ([Agent protocol](04-agent-protocol.md#limits)).
- Tokens are compared by hash lookups, and the metrics token in constant
  time.
- Logs never contain credentials, tokens, JIT configs or passwords. They
  contain repository and workflow names.
- Releases are built from the committed lockfiles (`go.sum`, and
  `package-lock.json` with `npm ci`) and a pinned sqlc, with `govulncheck` in
  CI. Renovate proposes updates.
- The installer uses a local binary only. It downloads no fc-scaleset or
  Firecracker files, only the distribution's packages through `apt-get`,
  which apt checks against the distribution's signing keys. People
  download a release with `curl` and check it against the release's
  `SHA256SUMS`, as with GitHub's own runner. That catches a corrupted
  download, not a changed release, since the checksums come from the same
  place. The additional check is each release's build provenance
  attestation, signed through Sigstore by the release workflow, which cosign
  or `gh attestation verify` (2.102.0 or newer, as older versions matched
  the workflow and tag more loosely) checks against this repository, the
  workflow and the release's tag
  ([Additional checks](/guide/install#additional-checks)). Only
  maintainers can push `v*` tags, the publish job waits for a maintainer's
  approval in the `release` environment and pins its actions to commits,
  and releases are immutable once published. The attestation shows where a
  release was built, not that its code is safe: build from a reviewed
  checkout when source is your trust anchor. Agents verify Firecracker
  against hashes built into the binary from `versions.env`.
- The web listener is off unless configured, on loopback by default, and
  needs TLS anywhere else.
- Don't use these runners for public repositories: a pull request
  from a fork could run code on your servers' network. Keep the scale sets in
  runner groups limited to the repositories that need them.
