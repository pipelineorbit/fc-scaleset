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
| 3 | Agent and protocol: the protocol, joining, network rules, the agent's loops, Firecracker, images and microVMs ([preview](/guide/agent)) | Done |
| 4 | Controller core, first end-to-end run | In progress: the configuration file, the agent API's TLS, the agent API server (join, connect, watch, status), the fleet (runner changes from agents' reports), the scheduler, the scale set workers (listener, scaling, registrations on GitHub), the image check before a rollout, and the `controller` and `ctl` commands ([preview](/guide/controller)) |
| 5 | Failures and operations | Planned |
| 6 | Web UI and metrics | Planned |
| 7 | Release: installers, guide, the single service removed | Planned |
