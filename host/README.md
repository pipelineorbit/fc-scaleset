# host/

What fc-scaleset installs on servers, and the tests that check it. How to
install and run it is on the documentation site:

- [Quickstart](https://pipelineorbit.github.io/fc-scaleset/guide/quickstart):
  one server, from nothing to a job running in a microVM.
- [Installing](https://pipelineorbit.github.io/fc-scaleset/guide/install):
  every role, checking releases, what gets installed where, and migrating
  from the old single service.
- [Operating](https://pipelineorbit.github.io/fc-scaleset/guide/operating):
  upgrades, backups and restore, networking, storage, smoke tests and
  troubleshooting.

| File | What it is |
|---|---|
| `install.sh` | Installs the `controller`, `agent` or `all-in-one` role from a local binary. Run `host/install.sh --help`. |
| `get.sh` | Downloads a release, checks its attestation with `gh` or a pinned cosign, and unpacks it, without installing anything. Published with each release. |
| `controller.yaml.example`, `agent.yaml.example` | What the installer writes as new configurations |
| `fc-scaleset-controller.service`, `fc-scaleset-agent.service` | The systemd units |
| `backup`, `fc-scaleset-backup.service`, `fc-scaleset-backup.timer` | The daily controller backup, which keeps seven |
| `network-up` | A standalone reference for the guests' network rules, for tests only. Agents apply their own rules; never run it beside one. |
| `test-network-up.sh` | Tests `network-up` and the agent's rules in network namespaces |
| `test-get.sh` | Tests `get.sh` with fake `curl`, `gh`, `cosign` and `uname`, without the network |
| `test-install.sh`, `test-e2e.sh` | CI tests of the installer and of a real job end to end. They change the machine: run them only on a disposable one. |
