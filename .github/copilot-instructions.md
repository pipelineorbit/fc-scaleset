# Copilot instructions

The full instructions for coding agents are in [AGENTS.md](../AGENTS.md) at
the repository root. This file is a short version of them for the Copilot
features that read only this file. Keep the two consistent.

fc-scaleset runs GitHub Actions jobs in Firecracker microVMs, one fresh
microVM per job, next to GitHub credentials. One unprivileged controller
runs many scale sets and stores state in SQLite; one root agent per server
runs their microVMs. `docs/design/` describes this architecture. Its
explicit later work and open questions are not implemented features.

## Rules that are never weakened

- Guests reach the internet through NAT only, and can't reach the host,
  other microVMs, private or link-local addresses (except ones an operator
  explicitly allows), the controller or port 25, or send from another
  address. `host/test-network-up.sh` must keep passing.
- Every microVM runs under jailer, with its own chroot and UID.
- GitHub credentials stay in protected controller files, never runtime
  state or agents. JIT configs stay in memory only. Neither reaches logs,
  error messages, the kernel command line or command-line arguments.
- Backups contain the CA key. Agent identity is persistent sensitive state,
  not a disposable cache or a machine-image template.
- What fc-scaleset, its installer and CI download is verified against
  SHA-256 values pinned in the repository, never against a checksum fetched
  from the same place. People installing a release check it against the
  release's `SHA256SUMS`, and optionally its attestation.
- Images and registry responses are untrusted input.
- No `InsecureSkipVerify`, and no wider file modes or workflow permissions
  than needed.

## Checks

`gofmt -l .` prints nothing, `go vet ./...`, `go test -race ./...`,
shellcheck on every bash script, and actionlint. Diagrams are generated from
`docs/diagrams/src/diagrams/*.mjs`; never edit an SVG by hand.

## When reviewing

Flag changes that weaken any rule above, add a download without a pinned
hash, add a dependency without a reason, change behavior without tests, or
change behavior or a documented fact without updating the guide in
`docs/guide`, the design docs, or README.md's quickstart. Flag claims about
GitHub's API that don't match the actions/scaleset version in `go.mod`.
