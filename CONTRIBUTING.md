# Contributing

Bug reports, fixes, documentation and feedback on the design are all
welcome. This page says how to get a change in. AI coding agents also follow
[AGENTS.md](AGENTS.md).

## Before you start

- **Security problems** go through [SECURITY.md](SECURITY.md), never a
  public issue.
- **Bugs**: open an issue with the commit you built, the host's OS, kernel
  and Firecracker version, what you ran, what you expected and what
  happened, with the logs. Remove tokens, keys and JIT configs from anything
  you paste.
- **Features and larger changes**: open an issue first, so we can agree on
  the approach before you spend time on it. Small fixes can go straight to a
  pull request.
- **The design** in [docs/design](docs/design/index.md) describes the
  controller and agents implemented here. Issues and pull requests on it
  are welcome. Its [open questions](docs/design/11-migration-and-plan.md#open-questions)
  describe later work, not current features.

## Setting up

You need Go (the version in [go.mod](go.mod)),
[shellcheck](https://www.shellcheck.net) and
[actionlint](https://github.com/rhysd/actionlint), and
[sqlc](https://sqlc.dev) (the version in [versions.env](versions.env)) to change
the controller's database queries. Node.js 20 or newer is
needed to build the docs and diagrams, or to build the dashboard with
`cd web && npm ci && npm run build` before `go build -tags ui .`. The unit tests run on Linux or macOS
without KVM, root or credentials: they use fakes for GitHub, Firecracker's
API and the registry.

Booting real microVMs needs an x86_64 Linux machine with KVM, and changes
that machine: `host/install.sh agent` installs packages and a systemd unit,
and the agent installs pinned Firecracker binaries and applies firewall and
routing rules. `host/network-up` is a standalone test reference, not a
service dependency. Use a machine you can spare. CI does this on
GitHub-hosted runners.

## Checks

CI runs these on every pull request. Run them before you push:

```sh
gofmt -l .        # prints nothing when everything is formatted
go vet ./...
go test -race ./...
grep -rlE '^#!/usr/bin/env bash' --exclude-dir=.git . | xargs shellcheck
actionlint
sqlc diff && sqlc vet
```

If you change `host/network-up`, also run `sudo host/test-network-up.sh` on
Linux with nftables; if you change the agent's rules
(`internal/agent/netrules.go`), build the binary and run
`sudo host/test-network-up.sh --agent ./fc-scaleset`. Both check the guests'
isolation in network namespaces and leave the machine's own network alone.

The agent has a manual test that CI never builds: the real agent, with
KVM, Firecracker, a published image and a real runner, against the fake
controller its tests use. It needs a Linux server you can use as root, the
`fcs-image` user, and a JIT config for a runner. The JIT config is a secret:
export it in the shell and let `sudo` keep it, never put it on a command
line, where `ps` and sudo's log would show it.

```sh
GOOS=linux GOARCH=amd64 go test -c -tags manual -o agent.test ./internal/agent
# on the server:
read -rs FCS_TEST_JITCONFIG && export FCS_TEST_JITCONFIG
export FCS_TEST_IMAGE=ghcr.io/...@sha256:... \
  FCS_TEST_FIRECRACKER_SHA256=<FIRECRACKER_SHA256 from versions.env>
sudo --preserve-env=FCS_TEST_JITCONFIG,FCS_TEST_IMAGE,FCS_TEST_FIRECRACKER_SHA256 \
  ./agent.test -test.run TestServeOnARealServer -test.v
```

CI also boots the published guest image in a microVM (the `smoke` job), and
runs a real job end to end (the `e2e` job, with
[host/test-e2e.sh](host/test-e2e.sh)): a controller and an agent on one
GitHub-hosted runner, under their systemd units, take a job from a test
repository on a scale set of their own in a test organization, and stop
leaving nothing behind. Its credentials are in the `e2e` environment, so it
doesn't run on pull requests from forks; a maintainer's run covers those.

## Making a change

- Keep a pull request to one change, with its tests and docs. Don't mix in
  reformatting or refactoring of code you aren't otherwise changing.
- Add or update tests for what you change. A bug fix comes with a test that
  fails without it.
- When behavior or a documented detail changes, update
  the [guide](docs/guide/introduction.md), the [design](docs/design/index.md)
  and, if it's affected, the quickstart in [README.md](README.md), in the
  same pull request. Installation and operations live in the guide;
  README.md and host/README.md only point to it.
- **Go**: `gofmt`, the standard library where it will do, `log/slog` for
  logging, and errors wrapped with context
  (`fmt.Errorf("failed to pull %s: %w", ref, err)`). A new dependency needs a reason in
  the pull request.
- **Shell**: bash with `set -euo pipefail`, clean under shellcheck.
- **Versions** are pinned in [versions.env](versions.env), with the SHA-256
  of anything downloaded, and Renovate proposes updates. Never verify a
  download against a checksum fetched from the same place.
- **Docs** are a [VitePress](https://vitepress.dev) site in `docs/`, published
  to <https://pipelineorbit.github.io/fc-scaleset/>. Preview it with
  `cd docs && npm ci && npm run dev`; `npm run build` fails on dead links.
- **Diagrams** are drawn by code: edit `docs/diagrams/src/diagrams/<name>.mjs`,
  rebuild as [its README](docs/diagrams/src/README.md) says, and commit the
  `.mjs` and the `.svg` together.
- **Writing**: plain, direct English in short sentences, with American
  spelling. Say why, not only what.
- **Commits**: a short subject in the imperative ("Add ...", "Fix ..."), and a
  body that explains why when it isn't obvious.

### Changes that need extra care

These parts keep guests isolated and credentials safe. A change to them keeps
the existing tests passing, adds tests for what's new, and says in the pull
request what it changes for security:

- `host/network-up`, `internal/agent/netrules.go` and
  `host/test-network-up.sh`: what guests can reach.
- `internal/firecracker` and `internal/agent`: jailer, UIDs, chroots, the kernel
  command line and the metadata.
- `internal/image`: pulling and preparing images, which are untrusted input.
- Anything that handles GitHub App keys, tokens or JIT configs. Configured
  credentials stay in protected controller files; JIT configs stay in
  memory. Neither belongs in runtime state, logs, the kernel command line
  or `ps` output.
- `versions.env`, the agent's Firecracker installer and `host/install.sh`:
  what gets downloaded, how it's verified, and how services are installed.
- Backups and identity: database backups hold the CA key, and agent identity
  must survive upgrades without being cloned to another machine.

## Pull requests

Say what changed and why, and how you tested it: the commands you ran and
what they showed. Link the issue it closes. A maintainer reviews it, and CI
has to pass before it's merged.

## Releasing

Maintainers release from `main` by pushing a tag. Only they can push `v*`
tags.

1. Pick the version. A minor version (`v0.3.0`) for anything that changes
   the agent protocol, the database schema or `firecracker.version`; a patch
   (`v0.3.1`) otherwise. A controller supports agents of its own minor
   version and the one before, so don't skip one. Tags with a suffix, such
   as `v0.3.0-rc.1`, are published as pre-releases.
2. When the release bumps Firecracker, `versions.env` must already carry the
   previous release in `FIRECRACKER_PREVIOUS_VERSION` and its SHA-256.
3. Tag the commit and push the tag:

   ```sh
   git tag -a v0.3.0 -m v0.3.0
   git push origin v0.3.0
   ```

4. The release workflow builds and tests it, then waits for a maintainer's
   approval in the `release` environment. Approve it from the run's page.
   It attests the files, publishes the release, and checks what it
   published.
5. The `verify` job then gets the published release on a fresh runner the
   ways the docs show: `get.sh` with only `curl`, `get.sh` with `gh`, and
   Installing's cosign commands as written. It installs it all in one and
   boots the runner image.

Releases are immutable: a published one can't be changed or replaced. If a
release is wrong, or `verify` fails, fix it and release a new version, and
say in the broken release's notes which one replaces it.

Renovate proposes cosign updates in `versions.env`. Set the new
`COSIGN_SHA256` there, in `host/get.sh` and in Installing's cosign commands:
a test fails until all three match.

## AI-assisted contributions

You can use AI tools. You're still the author, so:

- Read, understand and test everything you submit. Don't open a pull request
  with code you can't explain, or say checks passed that you didn't run.
- Say in the pull request which tools you used, and for what.
- Make sure nothing in it comes from code under a license that doesn't allow
  it (see below), whoever or whatever wrote it.
- Check issues, reviews and security reports yourself before you post them,
  whatever tool drafted them.

Agents working in this repository follow [AGENTS.md](AGENTS.md). A pull
request that looks unreviewed, or that ignores these rules, may be closed
without a detailed review.

## License

fc-scaleset is under the [Apache License 2.0](LICENSE). As its section 5
says, anything you submit for inclusion is under the same license, with no
additional terms, and there's no contributor agreement to sign. By opening a
pull request you confirm you have the right to submit it under that license:
it's your own work, or it comes from code under a compatible license whose
notice you've kept.
