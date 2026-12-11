# Security

fc-scaleset runs other people's code next to GitHub credentials, so the
isolation of each job and the handling of secrets come first.

- Every microVM runs under
  [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md),
  with its own chroot and unprivileged UID.
- Jobs have root in their own microVM, as on GitHub-hosted runners: the
  microVM is the isolation boundary. A job can read its own runner's JIT
  config, which identifies only that one ephemeral runner.
- Guests reach the internet through NAT only. The agent's nftables rules
  block the host, other guests, the controller, private and link-local
  ranges, port 25 and spoofed source addresses.
- An operator can allow specific private addresses with `network.allow`.
  An allowance cannot open the host, other guests, the controller or
  link-local space. Keep allowances narrow, with ports where possible.
- GitHub credentials stay in protected files on the controller, never
  agents or runtime state. JIT configs stay in memory only. Neither goes
  in logs, errors, kernel arguments or command-line arguments.
- The agent checks Firecracker downloads against hashes pinned in
  [versions.env](../../versions.env) and built into the binary. The local
  installer does not download release binaries.
- Each release carries `SHA256SUMS`, and a signed attestation of the
  workflow run that built it. Check the attestation too where it matters
  ([Additional checks](./install#additional-checks)).
- Registry responses and images are untrusted: sizes and paths are
  checked, and the unprivileged `fcs-image` user prepares root file systems.

The controller runs as its own unprivileged system user. The agent runs as
root, but never receives the controller's GitHub credentials. On an
all-in-one installation, root on that server can still read controller
files, and if other servers join it, its jobs run next to the credentials
for the whole fleet. Use a separate controller when those trust domains must
be separate.

Database backups contain the controller's CA private key. Keep them mode
0600, protect off-host copies, and follow the restore procedure to avoid
restoring revoked server identities. Agent identity is persistent secret
state, not disposable scratch space; never clone it between hosts.

The [security design](/design/08-security) covers trust boundaries, where
each secret lives and what each compromised part could give away. Do not
use these runners for untrusted public pull requests; restrict runner
groups to the repositories that need them.

## Reporting a vulnerability

Report it privately through
[GitHub's private vulnerability reporting](https://github.com/pipelineorbit/fc-scaleset/security/advisories/new),
not in a public issue. The [security policy](../../SECURITY.md) says what to
include and what happens next.
