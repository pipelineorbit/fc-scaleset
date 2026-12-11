# Introduction

fc-scaleset runs GitHub Actions jobs on your own servers, each job in a fresh
[Firecracker](https://firecracker-microvm.github.io/) microVM that's thrown
away afterwards, the way GitHub-hosted runners behave. It talks to GitHub
through the [runner scale set API](https://github.com/actions/scaleset): it
listens for jobs, registers one ephemeral runner per job, and boots a microVM
for each.

It's made for dedicated servers, rented or your own: bare metal gives
microVMs KVM directly, and a few large servers run many jobs each. A VPS
that offers nested virtualization is a cheap way to try it
([Trying it on a VPS](./servers#trying-it-on-a-vps)). Whether it's worth
running depends on your workload and how steady your CI is:
[Is it a good fit?](./fit) helps you decide, with the costs worked out.

![The controller, the servers and GitHub](../diagrams/architecture.svg)

## Why microVMs

Self-hosted runners usually run jobs on a long-lived machine or in containers
that share the host's kernel. A job can then leave things behind for the
next one, or reach the host. A microVM gives each job:

- **Its own kernel**, so a job with root (jobs get passwordless `sudo`, as on
  GitHub-hosted runners) is still contained.
- **A clean disk**: a copy of the image's root file system, deleted with the
  microVM.
- **Its own network slot**, behind firewall rules that keep it away from the
  host, other jobs and your private network.
- **Docker inside the guest**, so container actions and `services:` work as on
  GitHub-hosted runners, without a shared Docker daemon.

Firecracker boots a microVM in well under a second, so the cost is mostly the
copy of the root file system and the runner's own start-up.

## Where the project is

fc-scaleset has a **controller** that runs many scale sets and **agents**
that run microVMs on your servers. Run both on one machine or keep the
controller separate from the fleet. The [Quickstart](./quickstart) gets one
server running a job; [Installing](./install) and [Operating](./operating)
cover a fleet, upgrades and backups. The [architecture](/design/) pages describe how it works;
the [roadmap](./roadmap) records the completed build and later work.

## Read on

- [Quickstart](./quickstart): one server running a job in a microVM.
- [Concepts](./concepts): scale sets, runners, servers, the controller and
  agents, and how a job flows through them.
- [Architecture](/design/): the controller, agents, protocol, storage, UI,
  failures and security in detail.
- [Runner images](/design/09-runner-images): the contract any guest image
  meets.
