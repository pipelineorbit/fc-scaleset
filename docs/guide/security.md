# Security

fc-scaleset runs other people's code next to GitHub credentials, so the
isolation of each job and the handling of secrets come first.

- Every microVM runs under [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md),
  with its own chroot and unprivileged UID.
- Guests reach the internet through NAT only, and can't reach the host, other
  microVMs, private or link-local addresses (except ones you allow), the
  controller or port 25, or send from another address.
- GitHub App keys, tokens and JIT configs never go to disk, logs or the
  kernel command line.
- Downloads are checked against SHA-256 values pinned in the repository.

The [security design](/design/08-security) covers trust boundaries, where each
secret lives and what each part could give away.

## Reporting a vulnerability

Report it privately through
[GitHub's private vulnerability reporting](https://github.com/pipelineorbit/fc-scaleset/security/advisories/new),
not in a public issue. The [security policy](../../SECURITY.md) says what to
include and what happens next.
