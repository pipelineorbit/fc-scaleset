# Status and roadmap

fc-scaleset runs a controller and agents. The completed release work follows
the [build order](/design/11-migration-and-plan#build-order), with tests and
documentation for each step. Later work stays in the design's open questions.
Progress is tracked in
[issue #5](https://github.com/pipelineorbit/fc-scaleset/issues/5).

| Step | What | Status |
|---|---|---|
| 0 | Foundations: this site, the guest's `listening` line | Done |
| 1 | Store: SQLite, sqlc, goose | Done |
| 2 | Images: the runner contract checks, `image push` | Done |
| 3 | Agent and protocol: the protocol, joining, network rules, the agent's loops, Firecracker, images and microVMs ([guide](/guide/agent)) | Done |
| 4 | Controller core, first end-to-end run: the configuration file, the agent API (TLS, join, connect, watch, status), the fleet, the scheduler, the scale set workers, the image check before a rollout, the `controller` and `ctl` commands ([guide](/guide/controller)), and a real job end to end in CI | Done |
| 5 | Failures and operations: lost servers, breakers, cordon and drain, join-token list and delete, `ctl status`, `scalesets` and `runners`, server labels and delete, `ctl runner stop`, scale set pause, resume, removal drain, delete and forget, and atomic config reload | Done |
| 6 | [Web dashboard, JSON API, stats and Prometheus metrics](web-ui.md) | Done |
| 7 | Release: local-binary installers, embedded-UI archive, backup timer and maintenance commands, guide, the single service removed | Done |
