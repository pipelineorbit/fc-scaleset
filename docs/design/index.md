# Architecture: one controller, many servers

These documents describe the controller and agent architecture implemented
in this repository. For installation and routine operations, start with the
[Quickstart](/guide/quickstart), [Installing](/guide/install) and
[Operating](/guide/operating). Explicit
later work and [open questions](./11-migration-and-plan.md#open-questions)
remain outside the implemented release.

fc-scaleset ships two services in one binary. A **controller** runs every
scale set, each in its own goroutine, and decides which server boots each
runner. An **agent** on every server sets the host up, pulls the guest images
and runs the microVMs. Agents connect out to the controller and watch it for
work, the way a Kubernetes kubelet watches the API server. State lives in one
SQLite file next to the controller. An optional web UI in the controller shows
the servers, scale sets, runners, jobs and the cluster's health.

Read the documents in order. Each starts with a short summary.

| Document | Covers |
|---|---|
| [Overview](./01-overview.md) | Goals, the parts, how a job flows through them, key decisions |
| [Controller](./02-controller.md) | Config file, scale set workers, runner lifecycle, scheduling, servers |
| [Agent](./03-agent.md) | Host setup, images, microVMs, what an agent does on its own |
| [Agent protocol](./04-agent-protocol.md) | Join, watch over long polls, status reports, TLS |
| [Storage](./05-storage.md) | SQLite, schema, sqlc and goose, backups |
| [Web UI and metrics](./06-web-ui.md) | Password login, JSON API, the React app, stats, Prometheus |
| [Failures](./07-failures.md) | What happens when each part breaks, and how it recovers |
| [Security](./08-security.md) | Trust boundaries, where secrets live, tokens |
| [Runner images](./09-runner-images.md) | The runner contract any image meets, the artifact, building and testing your own |
| [GHE.com and GHES](./10-github-enterprise.md) | Scale sets on GHE.com and GitHub Enterprise Server: URLs, credentials, private CAs and networks |
| [Migration and plan](./11-migration-and-plan.md) | Moving from the single service, build order, open questions |

The diagrams are SVGs generated from code in
[docs/diagrams/src](../diagrams/src/README.md), whose README explains how to
change them.
