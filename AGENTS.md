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

- **What runs today** is a single service, one scale set per process: the
  root `*.go` files, `internal/` and `host/`. [README.md](README.md) and
  [host/README.md](host/README.md) describe it.
- **[docs/design](docs/design/index.md)** proposes splitting it into a controller
  and agents. It isn't implemented: never describe it as current behavior.
  Code for it follows the build order in
  [11-migration-and-plan.md](docs/design/11-migration-and-plan.md#build-order),
  one step per pull request.
- **The guest images** are in
  [pipelineorbit/fc-runner-images](https://github.com/pipelineorbit/fc-runner-images).
  The contract between host and guest is its README's "Boot contract" today,
  and [09-runner-images.md](docs/design/09-runner-images.md) in the design. A
  change to it needs a matching change there.

## Layout

| Path | Contains |
|---|---|
| `main.go`, `config.go`, `scaler.go`, `host.go`, `journal.go` | The command: flags, the scaler, host preparation, the cleanup journal |
| `internal/firecracker` | Jailer and the Firecracker API |
| `internal/network` | Network slots and tap devices |
| `internal/image` | Pulling OCI artifacts, preparing root file systems |
| `internal/store` | The controller's SQLite database: migrations, sqlc queries and generated code (`db/`), backups |
| `host/` | Server setup, the guests' firewall (`network-up`) and its test, the systemd unit |
| `versions.env` | Pinned versions and SHA-256 hashes of downloads |
| `docs/` | The documentation site (VitePress): `guide/`, `design/` (the proposed design), `.vitepress/` |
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
- Don't run `host/setup.sh`, `host/network-up`, `fc-scaleset run` or
  `fc-scaleset smoke` unless asked: they need root and KVM, and change the
  machine's packages, firewall and routing. CI runs them.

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
3. **Secrets stay secret.** GitHub App keys, tokens and JIT configs never go
   to disk, logs, error messages, the kernel command line or command-line
   arguments (`ps` shows those). Tests use obviously fake values.
4. **Downloads are verified** against SHA-256 values pinned in the
   repository, never against a checksum fetched from the same place.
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
- **Docs change with the code**: README.md, host/README.md or the design, in
  the same change. When you change a fact in the design, search every doc
  for other mentions of it and keep them consistent.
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
