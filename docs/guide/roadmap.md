# Status and roadmap

fc-scaleset is moving from a single service to a controller and agents. The
work follows the [build order](/design/11-migration-and-plan#build-order), one
small pull request at a time, each with its tests and its documentation here.
Progress is tracked in
[issue #5](https://github.com/pipelineorbit/fc-scaleset/issues/5).

| Step | What | Status |
|---|---|---|
| 0 | Foundations: this site, the guest's `listening` line | Done |
| 1 | Store: SQLite, sqlc, goose | Done |
| 2 | Images: the runner contract checks, `image push` | Done |
| 3 | Agent and protocol | In progress: the protocol's types and client, the agent's configuration, joining and connecting, its network rules, its loops (watch, reconcile, report), and the agent itself: Firecracker install, images, microVMs ([preview](/guide/agent)) |
| 4 | Controller core, first end-to-end run | Planned |
| 5 | Failures and operations | Planned |
| 6 | Web UI and metrics | Planned |
| 7 | Release: installers, guide, the single service removed | Planned |
