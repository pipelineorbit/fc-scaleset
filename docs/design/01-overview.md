# Overview

fc-scaleset has a **controller** that runs many scale sets and places their
runners on many servers, and an **agent** on each server that runs the
microVMs. Agents connect out to the controller. Running jobs don't depend on
the controller, so it can restart, or be down for a while, without failing
them.

![The controller, the servers and GitHub](../diagrams/architecture.svg)

## Why

The former single-service architecture worked on one server, but didn't grow:

- Every extra scale set needed another systemd unit with its own state directory,
  tap prefix, subnet, UID range and env file.
  Their `--max-runners` shared the server's memory with nothing to enforce it.
- Every extra server needed another set of those units, configured by hand, with
  no way to send a scale set's jobs to whichever server has room.
- There was no shared view of what ran where, and no history beyond
  `journalctl`.

## Goals

1. One controller runs many scale sets, one goroutine each, and spreads their
   runners over many servers by the room each server has.
2. Servers only make outgoing connections: to the controller, to the image
   registry, and (from the microVMs) to GitHub.
3. Jobs keep running while the controller restarts or is unreachable.
4. Simple to run: one binary, one SQLite file, one config file for the
   controller and one for each agent.
5. Robust by construction: every step can be repeated safely, a late
   message can't undo a newer one, each side reports its full state rather
   than events, and no runner registration on GitHub can be forgotten.
6. An optional web UI that shows servers, scale sets, runners, jobs, health
   and metrics, protected by a password.
7. Any GitHub: github.com, GHE.com or GitHub Enterprise Server, decided by
   each scale set's URL.
8. Any guest image that meets the runner contract, so building your own is
   building a Linux image, with the tools and distribution you like.

## Not in the first version

- More than one controller at a time (high availability). One controller is
  enough because the microVMs don't need it while they run; see
  [Failures](07-failures.md).
- MicroVMs that survive an agent restart. Drain the server first instead.
- Managing scale sets from the UI. The config file is the source of truth;
  the UI shows state.
- arm64 servers and guests.
- Proxy settings for guests. If jobs need a proxy, build an image with it
  ([GHE.com and GHES](10-github-enterprise.md#proxies-and-closed-networks)).
- Creating or deleting servers (cloud autoscaling). You add a server by
  starting an agent on it.
- PostgreSQL. One SQLite file serves an installation of this size well, and
  PostgreSQL can be added later if people need it
  ([Storage](05-storage.md#postgresql-later)).

## The parts

| Part | Runs | Does |
|---|---|---|
| **Controller** (`fc-scaleset controller`) | One per installation, as an unprivileged user, anywhere that GitHub and the servers can reach | Reads the config file. Runs one goroutine per scale set that talks to GitHub. Decides which server boots each runner. Serves the agent API, the web UI and `/metrics`. Keeps state in the database. |
| **Agent** (`fc-scaleset agent`) | One per server, as root, needs KVM | Checks and sets up the host (Firecracker, network rules), pulls guest images, boots and stops microVMs as the controller asks, and reports what it has. Never talks to GitHub. |
| **Database** | A SQLite file on the controller's disk | Servers, scale sets, runners, jobs, events and metric samples. |
| **Guest image** | In each microVM | Any image that meets the [runner contract](09-runner-images.md): it reads its JIT config from the metadata service, prints `fc-runner: listening` on the console once the runner is listening for jobs, and reboots when the runner exits. [fc-runner-images](https://github.com/pipelineorbit/fc-runner-images) publishes Ubuntu ones. |
| **Web UI** | In the controller, on its own listener | Optional. Shows state; it doesn't change configuration. |
| **`fc-scaleset ctl`** | On the controller's host | Operator commands over a local socket: join tokens, cordon and drain servers, pause scale sets. |

Terms used throughout:

| Term | Means |
|---|---|
| Scale set | A GitHub runner scale set, defined in the controller's config file. |
| Scale set worker | The goroutine (with a helper or two) that runs one scale set. |
| Server | A machine running an agent. |
| Runner | One ephemeral GitHub runner, and the one microVM it runs in. |
| Assignment | A runner as its server's agent sees it: what to boot, and when to stop it. |
| Revision | A counter that goes up with every change. Agents use it to ask for what changed. |
| Run | One start of an agent: a number that goes up with every start, and a random ID. A newer run tells the controller that the agent restarted and its microVMs are gone; an older one is a stale process, and changes nothing. |
| Instance ID | A random ID the controller picks every time it starts. A new one tells agents to list their assignments again. |

## How a job flows

![A job from GitHub's queue to a cleaned-up microVM](../diagrams/job-flow.svg)

1. A workflow job targets the scale set's labels. GitHub sends a
   `JobAvailable` message on the scale set's long poll. The scale set worker
   acquires the job, and the statistics now count one more assigned job.
2. The worker wants `min(maxRunners, minRunners + assigned jobs)` runners and
   has one fewer, so it writes a new runner in phase `pending`. Nothing exists
   on GitHub or on any server yet.
3. The scheduler picks a server that matches the scale set, has its image
   ready and has room for its vCPUs, memory and disk, and moves the runner to
   `registering`.
4. The worker asks GitHub for a just-in-time (JIT) runner config, keeps it in
   memory, and moves the runner to `starting`. That change wakes the long poll
   of the chosen server's agent.
5. The agent receives the runner with its JIT config, and boots a microVM:
   a jail, a copy of the root file system, a tap
   device, and the JIT config in the metadata service (MMDS). The guest's
   `fc-runner` reads the config, blocks the metadata address for jobs, and
   starts the runner.
6. Inside the microVM, the runner connects to GitHub. Once it's listening for
   jobs, `fc-runner` says so on the console, and the agent clears the
   metadata and reports the runner listening: it's `idle`. GitHub gives it
   one of the scale set's jobs, not necessarily the one that set this off
   (see below).
7. GitHub sends `JobStarted`, and the runner is `busy`.
8. GitHub sends `JobCompleted`. The runner is `stopping` and no longer counts
   toward the desired number. The guest reboots, Firecracker exits, the agent
   deletes the jail and tap device and reports the exit.
9. GitHub has already removed the ephemeral runner, so the runner becomes
   `terminated`. Its row stays for the history and stats, then is deleted.

The controller places runners, not jobs. It decides how many runners each
scale set has and which server boots each one. GitHub decides which job runs
on which runner: any idle runner of a scale set can take any of its jobs, and
a JIT config names a runner, not a job, so a job can't be pinned to one. With
`minRunners: 1`, for example, a new job goes to the warm runner, and the
runner created for it becomes the next warm one. The controller learns the
pairing from `JobStarted`, which names the runner. A scale set's runners are
identical, so the pairing doesn't matter; to send jobs to particular servers,
give them their own scale set with `serverLabels`.

## Where it runs

![All in one, all in one with other servers, or a separate controller with a fleet](../diagrams/deployment.svg)

- **All in one**: the controller and an agent on the same machine, SQLite, the
  agent API and the optional web UI on `127.0.0.1` (reach the UI over SSH).
  This replaces the legacy service; see
  [Migration](11-migration-and-plan.md#migrating-from-the-single-service).
- **All in one, with other servers**: the same, with the agent API on `:8443`
  under a public URL so other servers' agents join too. The local agent still
  dials `127.0.0.1`. This server's jobs run next to the fleet's credentials,
  and losing it stops new runners everywhere.
- **A separate controller**: the controller on a small VM with its SQLite
  file. Agents connect to its agent port. The servers still need no open
  ports.

## Key decisions

| Decision | Choice | Why |
|---|---|---|
| Where scale sets are defined | A YAML file the controller reads, with paths to secrets rather than secrets | The UI is optional, so it can't be the only way in. A file can be reviewed and versioned, and no GitHub credential has to go in the database. |
| How agents get work | List and watch, like Kubernetes, carried over long-poll HTTP requests with a revision cursor | Every request is short and independent, works through any proxy, and can't leave a half-open stream. It's also the pattern the controller already uses with GitHub's message API. See [Agent protocol](04-agent-protocol.md). |
| How agents report | The full state of the server every 10 seconds, and at once when something changes, numbered | A lost or repeated report doesn't matter: the next one carries everything, and one that arrives late is ignored. |
| Who talks to GitHub | Only the controller | GitHub credentials stay on one machine. A server can't register runners. |
| JIT configs | Kept in memory: the controller's until the runner leaves `starting`, the agent's, and the microVM's MMDS until the runner is listening | Never written to disk or the database. |
| Who changes a runner | Each phase change is a conditional update that names the phases it may come from | The scale set worker, the scheduler and agent reports can't overwrite each other, without locks. Phases only move forward. |
| Ending a runner that may be running | Remove it from GitHub first, then stop its microVM | GitHub refuses to remove a runner that has just been given a job, so a job is never killed by a scale-down, a drain or a lost server. |
| Storage | SQLite (pure Go driver), one file; queries with sqlc, migrations with goose | Nothing to install or run, and a few writes a second is well within what it handles. PostgreSQL can come later if people need it. See [Storage](05-storage.md). |
| Controllers | One, enforced by a lock on its state directory | Simplest, and enough: the microVMs and their jobs don't need the controller while they run. |
| Who places runners | The controller's scheduler, which sees every server and spreads runners over them by default. Agents don't ask for work: they run what they're given, and refuse at once a runner that doesn't fit. | The fleet is used evenly, instead of by whichever agent asks first, and a server that fails fast can't take the whole queue. One writer can't double-book a server. |
| Images | The controller resolves a tag to a digest; agents pull by digest | The whole fleet runs the same build, and a new build shows up as a visible rollout. |
| Guest images | Any OCI artifact in a documented format whose guest meets a written, versioned runner contract | Images can be built with any tools on any distribution, and the host checks only what the contract says: the format and sizes before it pulls, one console line after it boots. See [Runner images](09-runner-images.md). |
| Which GitHub | Each scale set's URL: github.com, a GHE.com subdomain, or a GitHub Enterprise Server | The scaleset client works out every address from the URL, so only the credentials change with it, plus, for a GHES with a private CA or on a private network, the CA and the addresses guests may reach. See [GHE.com and GHES](10-github-enterprise.md). |
| Firecracker | The controller pins the release; agents download it and check it against hashes they're built with | One version across the fleet, no setup script to rerun on each server when it changes, and a controller can't make servers run a binary of its choosing. |
| Failures | Counted against the server, or the scale set on that server, with breakers that back off | A broken image stops its scale set, a broken server stops itself, and neither stops everything. |
| Agent restarts | Stop every microVM | Simple and safe. `ctl server drain` empties a server before maintenance. |
| Web UI | React and Vite, built into the binary, served by Chi on its own listener with a password | Nothing extra to deploy, and the UI can stay on a private address while agents reach the agent port. |
