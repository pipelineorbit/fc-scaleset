# Security policy

fc-scaleset runs other people's code: every GitHub Actions job gets its own
Firecracker microVM on a server you run, with GitHub credentials close by.
Ways around that isolation, and ways credentials could leak, are the
problems we most want to hear about.

## Reporting a vulnerability

Report it privately through GitHub: on the repository's **Security** tab,
choose **Report a vulnerability**, or go straight to
<https://github.com/pipelineorbit/fc-scaleset/security/advisories/new>. Only
the maintainers see the report. Please don't open a public issue, pull
request or discussion about it, or post it anywhere else, until a fix is out.

Include:

- what an attacker could do, and from where: a job in a microVM, another
  user on the server, the network, a registry;
- how to reproduce it, on a server you own, with the commit you tested and
  the host's OS, kernel and Firecracker version;
- the logs or output that show it, with tokens, keys and JIT configs removed.

If an AI tool helped you find or write up the issue, say so, and reproduce
it yourself before you send it. We can't act on findings nobody has
reproduced.

## What happens next

The maintainers work on fc-scaleset in their own time, so these are aims
rather than promises:

- We acknowledge your report within 5 working days.
- Within 30 days we tell you whether we can reproduce it and what we plan to
  do.
- We agree a disclosure date with you, 90 days after the report at the
  latest unless we agree otherwise, and keep you posted until then.
- The fix comes with a GitHub security advisory, a CVE where one is
  warranted, and credit to you unless you'd rather not be named.

## Supported versions

There are no releases yet. Fixes go to `main`, and you get them by building
from it. Once there are releases, the latest one gets security fixes.

## Scope

In scope, for example:

- A job reaching what its microVM should keep it from: the host, other
  microVMs, private or link-local addresses the server doesn't allow, or the
  network with an address other than its own
  ([host/network-up](host/network-up)).
- Escaping a microVM's jail, or gaining privileges on the host, through the
  way fc-scaleset runs jailer and Firecracker, prepares images or handles
  its state directory.
- Credentials leaking: GitHub App keys, tokens or JIT configs on disk, in
  logs, on the kernel command line, or within reach of another microVM or
  user.
- A malicious image or registry response that harms the host, for example by
  filling its disk or writing outside the image store.
- A download that isn't verified the way the docs say, such as Firecracker
  against the SHA-256 in [versions.env](versions.env).

Not vulnerabilities in fc-scaleset:

- Bugs in Firecracker, KVM, the Linux kernel, the GitHub Actions runner,
  actions/scaleset or the guests' packages. Report them to those projects.
  The guest images are in
  [pipelineorbit/fc-runner-images](https://github.com/pipelineorbit/fc-runner-images).
- What the [security guide](https://pipelineorbit.github.io/fc-scaleset/guide/security) describes as by design: a job
  has root in its own microVM, and can read its own runner's JIT config,
  which only identifies that one ephemeral runner.
- Running jobs from public repositories or forks, which the docs say not to
  do.
- Attacks that need root on the server, access to the controller's host, or
  control of the configuration.
- CPU side channels between guests that share a core. Turn SMT off, as
  [Firecracker's production host setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md)
  recommends.
- A job taking more than its share of the server's CPU, disk or network.
  There are no limits on that yet; it's a known gap.

The [proposed design](docs/design/08-security.md) for a controller and
agents describes its own security model. A weakness in the design that
doesn't affect today's code can be an ordinary issue; if it affects today's
code too, report it privately.
