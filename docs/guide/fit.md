# Is it a good fit?

fc-scaleset runs GitHub Actions jobs on servers you rent and manage. That
can be much cheaper than GitHub-hosted runners, or more expensive and more
work, depending on how much CI you run, how steadily, and whether you want
to run servers at all. This page helps you decide before you rent anything.

Prices on this page were checked on 2026-12-11. They change, so each one
links to its source: check them again before you decide.

## In short

**A good fit when:**

- You run Linux x64 jobs at a sustained level: dozens at once, for most of
  every working day.
- You're comfortable running Linux servers: partitioning disks, patching,
  replacing a failed disk, watching for trouble.
- You can rent dedicated (bare metal) servers.

**Probably not, when:**

- Your usage is moderate. GitHub-hosted runners, with no servers and no
  operations, are likely cheaper all things considered.
- Your CI is bursty, or you want self-hosted prices without running
  servers. A managed service such as [Ubicloud](https://www.ubicloud.com/use-cases/github-actions)
  charges per minute at a fraction of GitHub's price, and is hard to beat.
- You can only get VMs, not bare metal.
- Your jobs need Windows, macOS, arm64, GPUs or KVM inside the job.

## Where it fits well

- **You have Linux server capacity to spare.** Servers that are already paid
  for and idle part of the day can run CI in that time.
- **You want to run your own servers**, and you're not afraid of it: their
  hardware, their location, and when they're upgraded are yours to choose.
- **You want one fleet with differently sized runners.** Each scale set has
  its own vCPUs, memory, disk and image, and all of them share the same
  servers. A 2-vCPU runner for linting and a 16-vCPU one for builds need no
  separate pools ([The controller](./controller)).
- **You're on GitHub Enterprise Server, or GitHub Enterprise Cloud with
  data residency (GHE.com)**, and want self-hosted runners that work the
  same there ([GHE.com and GHES](/design/10-github-enterprise)).
- **You don't want Actions Runner Controller (ARC) on Kubernetes.** ARC needs
  a Kubernetes cluster to run and learn. Jobs that use containers need either
  Docker-in-Docker, which
  [requires privileged mode](https://docs.github.com/en/actions/how-tos/manage-runners/use-actions-runner-controller/deploy-runner-scale-sets)
  and runs the Docker daemon as root by default, or Kubernetes mode, where
  jobs without a job container fail. In fc-scaleset each job gets its own
  microVM with root and its own Docker, as on GitHub-hosted runners
  ([Why microVMs](./introduction#why-microvms)).
- **Your CI is sustained through the working day.** Servers cost the same
  whether they're busy or idle, so steady use is what makes them cheap per
  job ([Does it pay?](#does-it-pay)).
- **You need more concurrency, or longer jobs, than GitHub-hosted runners
  allow.** GitHub-hosted standard runners allow
  [20 to 500 jobs at once](https://docs.github.com/en/actions/reference/limits),
  depending on the plan (60 on Team), and 6 hours per job. Self-hosted
  runners have no concurrency limit from GitHub, and a job can run for up to
  5 days. fc-scaleset stops every runner after its scale set's
  `maxRunnerLifetime`, 6 hours by default, even in the middle of a job, so
  raise it (or set it to `0` for no limit) for jobs that run longer. See
  [Configuration](controller.md#configuration).

## Where it doesn't fit

### The workload

- **Windows and macOS jobs.** Firecracker runs
  [Linux guests only](https://github.com/firecracker-microvm/firecracker/blob/main/FAQ.md),
  and its maintainers
  [don't plan Windows support](https://github.com/firecracker-microvm/firecracker/issues/5291).
  Keep those jobs on GitHub-hosted runners.
- **arm64 jobs**, for now: servers and guests are x86_64
  ([Overview](/design/01-overview)).
- **Jobs that need KVM inside the job**: the Android emulator, QEMU/KVM,
  Vagrant, VM-based minikube. Firecracker doesn't give its guests
  virtualization extensions, and its production guide
  [recommends turning nested virtualization off](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md)
  on hosts, to reduce the attack surface.
- **GPU jobs.** fc-scaleset doesn't pass devices through to guests.
  Firecracker's PCI passthrough is a
  [developer preview](https://github.com/firecracker-microvm/firecracker/blob/main/docs/device-passthrough.md).
- **Public repositories, or pull requests from forks you don't trust.** A
  pull request could run code on your servers' network
  ([Security](./security)).
- **Jobs that reach your private network.** Guests can't reach private
  addresses unless an operator allows specific ones
  ([The agent](./agent#configuration)).
- **Teams that need a highly available control plane.** There's one
  controller. If it's down, running jobs finish, but no new runners start
  ([The controller restarts](/design/07-failures#the-controller-restarts)).

### The servers

**You need bare metal.** A VPS or cloud VM with nested virtualization is
fine for [trying fc-scaleset](./servers#trying-it-on-a-vps), not for running
your CI on:

- Firecracker's own guide calls running Firecracker inside a VM "a setup
  Firecracker is not well tested with", and
  [recommends bare-metal hosts](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md)
  for production.
- Nested virtualization costs performance. Google Cloud says nested VMs
  [might lose 10% or more](https://cloud.google.com/compute/docs/instances/nested-virtualization/overview)
  of CPU-bound performance, and more for I/O, and AWS recommends
  [bare-metal instances](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/amazon-ec2-nested-virtualization.html)
  for performance-sensitive workloads.
- VMs are small and their disks are shared, so a server fits few runners,
  and you pay a VM's price per vCPU rather than a dedicated server's.

If you can't get bare metal, a managed service is a better choice than
fc-scaleset on VMs.

**Dedicated servers come with setup fees and terms.** Hetzner's
[AX line](https://www.hetzner.com/dedicated-rootserver/) charges a one-time
setup fee of $59 to $359, with no minimum term. OVHcloud's
[Advance and Scale lines](https://www.ovhcloud.com/en/bare-metal/prices/)
charge an installation fee equal to a month's rent, which its
[US FAQ](https://us.ovhcloud.com/bare-metal/faq/) says is waived with a 12-
or 24-month commitment.

**Cheap auction servers are for testing.** Hetzner's
[server auction](https://www.hetzner.com/sb/) has no setup fee and bills
hourly, from about €88 a month, but most of its servers are years old:
Intel Core i7-6700 and i7-7700, Ryzen 5 3600, Xeon E5, often with hard disks
or small SATA SSDs. Fine for a test fleet; slow for CI, where builds wait on
CPU and runners start from the disk ([Setting up servers](./servers#the-agent-s-disk)).

**And you run them.** Expect to spend time on operating-system updates,
fc-scaleset upgrades, backups, failed disks and the occasional
investigation ([Operating](./operating)). Count that time in the cost.

## Does it pay?

What decides it is **how many jobs run at once, and for how many hours**,
not the total minutes. A server costs the same every hour, so a runner slot
you own pays off only if it's busy enough hours a month.

### 1. Measure your usage

Look at the last 60 days or more, and only at what could move:

- **Linux x64 jobs** in **private and internal repositories**. Public
  repositories run on standard GitHub-hosted runners for free, and Windows
  and macOS jobs stay on GitHub.
- **Minutes above what your plan includes.** Included usage is already paid
  for: $18 a month on Team (3,000 standard Linux minutes) and $300 on
  Enterprise Cloud (50,000), per GitHub's
  [Actions billing](https://docs.github.com/en/billing/concepts/product-billing/github-actions).
  The billing page's metered usage, grouped by SKU, shows your minutes
  ([viewing usage](https://docs.github.com/en/billing/how-tos/products/view-productlicense-use)).
- **How many jobs run at once.** GitHub's
  [Actions metrics](https://docs.github.com/en/actions/concepts/metrics)
  show job counts and run times, but not concurrency. The repository's
  [tools/actions_concurrency.py](../../tools/actions_concurrency.py) works it
  out from your jobs' start and end times:

```sh
python3 tools/actions_concurrency.py --org acme --days 60 --tz Europe/Berlin
```

```text
Jobs matching /ubuntu|linux/, not /\barm|aarch64/ in 42 repositories, 2026-10-12 to 2026-12-11 (60 days)
  jobs:            181240, and 23 still running
  billed minutes:  1310402 (655201 per 30 days)
  most at once:    112
  working hours (Europe/Berlin 9-18, days 1-5): median 41, 95th percentile 77 at once
  hours per 30 days with at least N jobs running:
        1     512.3 h
       10     301.8 h
       20     244.6 h
       40     178.0 h
       60     101.2 h
       80      38.5 h
      100       6.1 h
```

The output above is an example, not real data. The last table is the one to
read: a runner slot at level N is busy as many hours as that line says.
The script needs Python 3.9 or newer and a token that can read Actions
(it uses `gh auth token` if you're signed in to the GitHub CLI). It counts
exactly how long each number of jobs ran at once, from start and end times.
It counts jobs with a runs-on label matching `ubuntu|linux` (`--labels`),
and skips arm64 jobs, such as `ubuntu-24.04-arm` or `Linux, ARM64`, which
fc-scaleset can't run (`--exclude`). Working hours are local to `--tz`.
It also reads runs created up to 7 days before the period (`--lookback`),
since a rerun or a job waiting for approval can start long after its run
was created. It makes one API request per workflow run, so 60 days of a
busy organization takes a while.

### 2. Price a runner slot

The examples below use runners with 2 vCPUs and 8 GiB of memory, the size of
GitHub's and Ubicloud's 2-core Linux runners, with one guest vCPU per host
thread and the agent's default 4 GiB kept for the host
([Memory and CPU](./servers#memory-and-cpu)). Prices exclude VAT.

| Server | Per month | Setup | Runners | Per runner slot, per month |
|---|---|---|---|---|
| [Hetzner AX42](https://www.hetzner.com/dedicated-rootserver/ax42/): Ryzen 7 PRO 8700GE, 8 cores / 16 threads, 64 GB, 2 × 512 GB NVMe | $119 | $59 | 7 | $17 |
| [Hetzner AX102](https://www.hetzner.com/dedicated-rootserver/ax102/): Ryzen 9 7950X3D, 16 cores / 32 threads, 128 GB, 2 × 1.92 TB NVMe | $304 | $149 | 15 | $20 |
| [OVHcloud Advance-3](https://www.ovhcloud.com/en/bare-metal/prices/): EPYC 4465P, 12 cores / 24 threads, 64 GB, 2 × 960 GB NVMe | $307 | $307 | 7 | $44 |

Memory is what limits these servers: an AX102 has threads for 16 such
runners, and memory for 15. Smaller runners pack more densely, and so does
overcommitting CPU for jobs that mostly wait. With 4 GiB runners and
`cpuOvercommit: 2`, an AX102 takes 29, at about $10 a slot.

Add a small VM for the controller, which needs little: in our tests it used
36 MiB of memory and a few percent of one vCPU with 70 runners
([The controller's server](./servers#the-controller-s-server)).

### 3. Compare

What a runner costs per hour that it's busy:

| | Per minute | Per busy hour | Source |
|---|---|---|---|
| GitHub-hosted Linux 2-core | $0.006 | $0.36 | [GitHub](https://docs.github.com/en/billing/reference/actions-runner-pricing) |
| Ubicloud standard 2 vCPU | $0.00125 | $0.075 | [Ubicloud](https://www.ubicloud.com/docs/about/pricing) |

So a slot on an AX102, at $20 a month, pays for itself once it's busy:

- **56 hours a month** against GitHub-hosted runners: about 2.5 hours every
  working day.
- **270 hours a month** against Ubicloud: about 12 hours every working day,
  more than a working day is long. Only CI that runs nearly around the
  clock, or runners packed more densely, beats it.

Read those numbers against the last table of your concurrency report: the
levels busy for more than your break-even are the runners worth owning.
Below that level, pay per minute.

### Examples

All examples use 2-vCPU, 8 GiB runners, 22 working days a month, and
GitHub-hosted prices before included usage.

| Usage | Minutes a month | GitHub-hosted | Ubicloud | fc-scaleset (AX102, before ops time) |
|---|---|---|---|---|
| **Moderate:** 20,000 minutes a month on Team | 20,000 | $102 above the included 3,000 | $25 | Not worth a server |
| **Bursty:** 60 at once for 1 hour a working day, 2 otherwise | 139,920 | $840 | $175 | $1,216: four servers sized for the burst |
| **Sustained working day:** 60 at once, 8 hours a working day | 633,600 | $3,802 | $792 | $1,216 for four servers, $912 for three with 4 GiB runners and `cpuOvercommit: 2` |
| **Around the clock:** 60 at once, 16 hours every day | 1,728,000 | $10,368 | $2,160 | $1,216 |

fc-scaleset also costs setup fees once ($596 for four AX102s), the
controller's VM, and your time. If a few hours a month of operations are
worth $100 each to you, that's several hundred dollars, which decides the
sustained-working-day case against Ubicloud.

### If GitHub charges for self-hosted runners

GitHub [announced](https://github.blog/changelog/2025-12-16-coming-soon-simpler-pricing-and-a-better-experience-for-github-actions/)
a $0.002-a-minute platform charge for self-hosted runners from March 2026,
then [postponed it](https://github.com/resources/insights/2026-pricing-changes-for-github-actions)
"to re-evaluate our approach". GitHub's prices for its own runners already
include it. If it returns, every busy minute on fc-scaleset costs $0.002
more: $1,267 a month in the sustained-working-day example, more than the
servers. Check its status before you decide.
