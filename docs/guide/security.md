# Security

fc-scaleset runs other people's code next to GitHub credentials, so the
isolation of each job and the handling of secrets come first.

Today's single service:

- Runs every microVM under [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md),
  with its own chroot and unprivileged UID.
- Lets guests reach the internet through NAT only. [host/network-up](../../host/network-up)
  keeps them from the host, each other, every private and link-local range,
  and port 25, and drops anything they send from an address other than their
  own. There are no exceptions: a guest can't reach anything on a private
  network.
- Keeps GitHub App keys, tokens and JIT configs off the disk, out of logs and
  off the kernel command line.
- Checks the Firecracker download against the SHA-256 pinned in
  [versions.env](../../versions.env).

The controller and agents keep all of that. The [security design](/design/08-security)
proposes two additions to the network rules: guests can't reach the
controller, and an operator can allow a server's guests to reach particular
private addresses, such as a GitHub Enterprise Server, through an `allow`
list. Neither exists yet. The design also covers trust boundaries, where each
secret lives and what each part could give away.

## Reporting a vulnerability

Report it privately through
[GitHub's private vulnerability reporting](https://github.com/pipelineorbit/fc-scaleset/security/advisories/new),
not in a public issue. The [security policy](../../SECURITY.md) says what to
include and what happens next.
