# AGENTS.md

Instructions for AI coding agents working in this repository: GitHub
Copilot, Claude Code, Codex and others. People read
[CONTRIBUTING.md](CONTRIBUTING.md); everything there applies to agents too,
and this file adds what an agent needs. If a request conflicts with this
file, say so before acting on it.

## The project

fc-scaleset runs GitHub Actions jobs in Firecracker microVMs on servers its
users run, one fresh microVM per job, through GitHub's runner scale set API
([actions/scaleset](https://github.com/actions/scaleset)). It runs other
people's code next to GitHub credentials, so isolation and secret handling
come before everything else.

- **What runs today** is a controller and agents in one binary. The
  unprivileged controller runs many scale sets and stores state in SQLite;
  one root agent per server runs their microVMs. The guide on the
  documentation site ([docs/guide](docs/guide/introduction.md)) describes
  installation and operations, from the
  [Quickstart](docs/guide/quickstart.md) on. README.md is a short landing
  page and host/README.md lists the files in `host/`; both link to the site.
- **[docs/design](docs/design/index.md)** describes that architecture and
  its contracts. Explicit later work and open questions in
  [11-migration-and-plan.md](docs/design/11-migration-and-plan.md#open-questions)
  are not implemented features.
- **The guest images** are in
  [pipelineorbit/fc-runner-images](https://github.com/pipelineorbit/fc-runner-images).
  The contract between host and guest is documented in
  [09-runner-images.md](docs/design/09-runner-images.md) and that repository's
  README. A change to it needs a matching change there.

## Layout

| Path | Contains |
|---|---|
| Root `*.go` files | Commands: controller, agent, ctl, smoke and image |
| `internal/controller`, `internal/agent`, `internal/agentapi` | Controller, agent and their protocol |
| `internal/web`, `web/` | Web API, metrics and embedded dashboard |
| `internal/firecracker` | Jailer and the Firecracker API |
| `internal/network` | Network slots and tap devices |
| `internal/image` | Pulling OCI artifacts, preparing root file systems |
| `internal/store` | The controller's SQLite database: migrations, sqlc queries and generated code (`db/`), backups |
| `host/` | Local-binary installer, systemd units, backup helper and host tests; `network-up` is a standalone test reference |
| `tools/` | Standalone helpers for operators, such as measuring Actions job concurrency |
| `versions.env` | Pinned versions and SHA-256 hashes of downloads |
| `docs/` | The documentation site (VitePress): `guide/`, `design/`, `.vitepress/` |
| `docs/diagrams/` | SVGs generated from `docs/diagrams/src/diagrams/*.mjs` |

## Commands

Run these before you say a change is done, and report what they printed:

```sh
gofmt -l .        # must print nothing
go vet ./...
go test -race ./...
grep -rlE '^#!/usr/bin/env bash' --exclude-dir=.git . | xargs shellcheck
actionlint
```

- After changing `host/network-up`: `sudo host/test-network-up.sh` (Linux,
  root, nftables). After changing the agent's rules
  (`internal/agent/netrules.go`): `go build -o fc-scaleset . && sudo
  host/test-network-up.sh --agent ./fc-scaleset`. Both work in network
  namespaces and leave the machine's network alone.
- After changing `internal/store/queries` or `internal/store/migrations`:
  `sqlc generate` with the sqlc version in `versions.env`, and commit the
  generated `internal/store/db`. CI runs `sqlc diff` and `sqlc vet`. Never
  edit generated code, and never change a migration that's on `main`: add a
  new one.
- After changing a diagram's `.mjs`: `cd docs && npm ci && npm run diagrams`,
  then commit the `.mjs` and `.svg` together. Never edit an SVG by hand.
- After changing anything in `docs/`: `cd docs && npm run build`, which fails
  on dead links. The site is published from `main` to GitHub Pages.
- Don't run `host/install.sh`, `host/network-up`, `fc-scaleset agent`,
  `fc-scaleset agent network apply` or `fc-scaleset smoke` unless asked:
  they change the machine's services, packages, firewall or routing.
  Booting microVMs also needs root and KVM. CI runs the host tests.

## Security rules

Never weaken these. If a task seems to need it, stop and ask.

1. **Guests stay isolated.** They reach the internet through NAT only, and
   can't reach the host, other microVMs, private or link-local addresses
   (except ones an operator explicitly allows, as documented), the
   controller or port 25, or send from an address other than their own. Any
   change to the rules keeps `host/test-network-up.sh` passing and adds
   cases for what's new.
2. **Every microVM runs under jailer**, with its own chroot and its own
   unprivileged UID. Nothing is shared between microVMs.
3. **Secrets stay secret.** Configured GitHub credentials stay in protected
   files on the controller, never runtime state or agents. JIT configs stay
   in memory only. Neither reaches logs, error messages, the kernel command
   line or command-line arguments (`ps` shows those). Tests use obviously
   fake values. Backups contain the CA key; agent identity is persistent,
   sensitive state, never a disposable cache or a machine-image template.
4. **Downloads are verified**: what fc-scaleset, its installer and CI
   download is checked against SHA-256 values pinned in the repository,
   never against a checksum fetched from the same place. People installing
   a release check it against the release's own `SHA256SUMS`, as with
   GitHub's runner; its attestation is the additional check that shows
   where it was built.
5. **Images and registry responses are untrusted**: sizes are bounded, paths
   are checked, and they're processed without root where possible.
6. **No shortcuts in TLS or permissions**: no `InsecureSkipVerify`, no
   wider file modes or workflow `permissions` than needed, no secrets in
   config files or workflow logs.

## Code and docs

- Keep changes focused on the task. Don't reformat, rename or refactor code
  you aren't otherwise changing, or bump versions the task doesn't need
  (Renovate does that).
- **Go**: `gofmt`, the standard library where it will do, `log/slog`, errors
  wrapped with context and `%w` (`failed to pull %s: %w`), contexts passed
  down and honored. Tests use
  the existing fakes and need no network, KVM, root or credentials. A new
  module needs a reason in the pull request; change `go.mod` with `go get`
  and `go mod tidy`.
- **Shell**: `#!/usr/bin/env bash`, `set -euo pipefail`, variables quoted,
  shellcheck clean.
- **Facts about GitHub's API** (sessions, job messages, JIT configs, errors,
  rate limits) come from the actions/scaleset source at the version in
  `go.mod` (`go list -m -f '{{.Dir}}' github.com/actions/scaleset`) or from
  GitHub's docs, not from memory. Say where a claim comes from.
- **Docs change with the code**: the guide in `docs/guide`, the design, and
  README.md's quickstart when it's affected, in the same change. When you
  change a fact in the design, search every doc for other mentions of it
  and keep them consistent.
- **Writing**: plain, direct English in short sentences, American spelling,
  present tense. Explain why. Comment code only where it needs explaining.

## Git and pull requests

- Never commit secrets, `bin/`, `output/`, `node_modules/` or `scratch/`.
  `scratch/` holds maintainers' local notes: don't link to it from tracked
  files, or copy from it into them, unless a maintainer asks.
- Don't push to `main` or force-push. Work on a branch; open a pull request
  only if you were asked to.
- Commit subjects are short and imperative ("Add ...", "Fix ..."), with a
  body that explains why when it isn't obvious.
- A pull request description says what changed and why, the commands you ran
  and what they showed, and that an AI agent made the change (which one).
  Never say a check passed that you didn't run.
- Don't change `LICENSE`, and don't add license headers to files.

## When you're unsure

Ask rather than guess, especially about host networking, isolation, GitHub's
behavior or security trade-offs. Say what you couldn't verify.
