# Concepts

::: warning Proposed
This page describes the controller and agents that fc-scaleset is being
rebuilt into ([roadmap](./roadmap)). Today's single service runs one scale set
on one server, as the [README](../../README.md) describes.
:::

## The parts

| Part | Runs | Does |
|---|---|---|
| **Controller** | One per installation, as an unprivileged user, anywhere that GitHub and your servers can reach | Runs every scale set, decides which server boots each runner, keeps state in SQLite, and serves the agents, the web UI and `/metrics`. |
| **Agent** | One per server, as root, with KVM | Sets the server up, pulls guest images, boots and stops microVMs as the controller asks, and reports what it has. Never talks to GitHub. |
| **Guest image** | In each microVM | A kernel and root file system with GitHub's runner, which runs one job and exits. |

Agents connect out to the controller, so servers need no open ports. Running
jobs don't need the controller: it can restart, or be down for a while,
without failing them.

## Terms

| Term | Means |
|---|---|
| Scale set | A [runner scale set](https://docs.github.com/en/actions/concepts/runners/runner-scale-sets) on GitHub: a group of runners with a name and labels that workflows target with `runs-on`. |
| Runner | One ephemeral GitHub runner, and the one microVM it runs in. It runs one job, then it's gone. |
| Server | A machine running an agent. |
| Assignment | A runner as its server's agent sees it: what to boot, and when to stop it. |
| JIT config | The just-in-time configuration GitHub gives for one runner. It's a secret, kept in memory only. |

## How a job flows

![A job from GitHub's queue to a cleaned-up microVM](../diagrams/job-flow.svg)

1. A workflow job targets a scale set's labels. GitHub tells the controller.
2. The controller wants one more runner, and picks a server with room and the
   image ready.
3. It asks GitHub for a JIT config and hands the runner to that server's
   agent.
4. The agent boots a microVM with the JIT config in its metadata. The runner
   inside connects to GitHub, says it's listening, and GitHub gives it a job.
5. When the job is done, the guest reboots, the microVM ends, and the agent
   cleans up.

The [overview](/design/01-overview) has the details.

## Where it runs

![One server, or a controller with a fleet](../diagrams/deployment.svg)

- **One server**: the controller and an agent on the same machine.
- **A fleet**: the controller on a small VM, and an agent on each server.
