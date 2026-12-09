# The controller

The controller runs once, on any machine the agents can reach. It runs a
listener for each scale set on GitHub, decides how many runners each needs,
places them on servers, asks GitHub for their JIT configs, and tells each
server's agent what to run. It never runs a microVM itself. The
[design](/design/02-controller) has the details; this page is what you'll
configure and run.

## Configuration

`/etc/fc-scaleset/controller.yaml` names everything it runs. It holds paths
to secrets, never secrets, so it can live in version control.

```yaml
agents:
  url: https://ctl.example.com:8443   # what agents dial
firecracker:
  version: 1.18.0
github:
  - name: acme
    app: {clientID: Iv23liexample, installationID: 12345678, privateKeyFile: /etc/fc-scaleset/acme.pem}
scaleSets:
  - name: firecracker
    url: https://github.com/acme
    github: acme
    maxRunners: 10
    vcpus: 4
    memoryMiB: 16384
    diskGiB: 75
```

The [design](/design/02-controller#the-config-file) lists every setting and
its default. The controller reads the file strictly and lists every problem
at once. Among other things, it refuses:

- a credential file (an App key, a token, a TLS key) that anyone but its
  owner can read: `chmod 600` it;
- a scale set `url` that isn't an organization, a repository or
  `enterprises/<name>`, or that holds a user, query or fragment;
- a `caFile` with anything but PEM certificates;
- a Firecracker version this build doesn't have the SHA-256 of.

Its errors never show what's in a credential file, YAML syntax errors don't
quote the values they're about, and URLs are shown without their user,
query or fragment, where a token pasted into the wrong place would be.
Other errors do quote the value they're about, such as a name, a label or a
listen address, so keep secrets in the credential files, never in the
configuration itself.

The controller reads the file when it starts and on `SIGHUP`:

```sh
sudo systemctl reload fc-scaleset-controller
```

Reload validates the whole file, the credential files, both listeners' TLS
certificate pairs and the stored scale set identities before applying any
change. A rejected reload keeps the old configuration, clients and TLS
certificate. The log explains why, and `ctl status` lists the failure among
recent problems. `systemctl reload` only sends the signal; check the log or
`ctl status` for the outcome.

Limits and timeouts change without closing a live message session.
`maxRunners` also changes the capacity advertised by its listener. A shorter
`maxRunnerLifetime` brings existing runners' deadlines forward, measured
from their registration; existing deadlines never move later, even when
the new limit is zero. New runners use the new limit.
Image, size, boot arguments and server label changes affect new runners;
pending runners of the old shape are cancelled as `reconfigured`. Running
ones keep their shape. Reload also resolves image tags again, applies
`scheduling.strategy` and `serverLostAfter`, and wakes agents to learn
image and Firecracker changes.

Rotating a GitHub entry, or changing the contents of its key, token or CA
file, restarts its workers with the new credentials. Other workers keep
their sessions. New registrations carry the new GitHub CA certificates.
Agent TLS files are read again, even at unchanged paths, and published only
after a successful reload. Paused sets stay paused throughout.

`agents.listen`, `agents.url`, `stateDir` and `web.listen` need a restart,
as does adding or removing `web`. The rest of the
[web settings](web-ui.md#turning-it-on) reload.

A start or reload refuses a change to `url`, `github`, `runnerGroup` or `scaleSetName`
while the scale set has runners, because cleaning them up needs the old
identity. Remove the scale set from the file and reload, wait until it
drains (`ctl runners --scale-set <name>` is empty), then add it back with
the new identity, or add the new one under another name.

A removed scale set drains with its stored configuration. Keep its
`github` entry until its runners are gone: a start or reload refuses to lose that
entry while it still needs it. If the credentials no longer work, keep
the entry long enough to start the controller and use
[`ctl scaleset forget`](#removing-a-scale-set).
An entry also stays bound to the host of its retained scale sets, even
drained ones: don't reuse it for another GitHub host until those rows have
been deleted or forgotten.

## Running it

Build the binary with the dashboard as described in the
[README](../../README.md#build-and-install), or unpack a trusted release.
On a standalone controller:

```sh
sudo host/install.sh controller --binary ./bin/fc-scaleset \
  --controller https://ctl.example.com:8443
```

The installer creates the `fc-scaleset` system user and the unit runs as
that user, with its database in
`/var/lib/fc-scaleset-controller` and its admin socket in
`/run/fc-scaleset-controller`.
The first start makes the controller's own CA, which agents trust through
their join token. The standalone agent API listens on `:8443` by default;
the required fresh-install `--controller` URL tells agents where to reach it.

`sudo host/install.sh one-server --binary ./bin/fc-scaleset` installs both
services locally, using `https://127.0.0.1:8443` and an internally generated
short-lived join token. `--no-start` stages files before configuration.
The installer only uses a local binary; its archive default is
`../fc-scaleset` relative to the script. It preserves existing configuration
and never restarts active services.

`one-server` requires either no existing configuration or both role
configuration files. A standalone controller gains an agent through an
explicit `host/install.sh agent` invocation with its URL and a join-token
file, not through `one-server`. Existing agent identity is never moved to
another controller by the installer.

See the [host guide](../../host/README.md) for controller-first upgrades,
the daily backup timer and migration from the old service.

## Adding servers

Make a join token and give it to the server's agent:

```sh
sudo fc-scaleset ctl join-token create --labels zone=fsn1 --uses 1 --ttl 1h
```

It's shown once: the controller keeps only a hash. Put it in the agent's
`joinTokenFile`, and start the agent ([The agent](/guide/agent)). Servers
that join with it get its labels; `--dedicated pool` keeps every scale set
off them that doesn't ask for `pool` in its `serverLabels`.

```sh
sudo fc-scaleset ctl servers
```

lists the servers that joined, when each last reported, their labels, and
their state: `ready`, `not ready` (no report in the last 40 seconds) or
`lost`, and whether they're cordoned or draining.

`ctl join-token list` shows the tokens that are left, with their uses and
expiry but never their secret, and `ctl join-token delete <id>` stops more
servers joining with one. Servers that joined with it stay.

## Seeing what it's doing

```sh
sudo fc-scaleset ctl status      # servers, scale sets, open breakers, recent problems
sudo fc-scaleset ctl scalesets   # jobs, desired runners and runners by phase, per scale set
sudo fc-scaleset ctl runners --scale-set linux --server fsn1-01
```

`ctl status` fits on one screen. It lists how many servers are ready, not
ready or lost, and which are cordoned or draining. For each scale set it
shows its assigned jobs, desired runners, runners by phase, and whether it's
listening. It also lists the open breakers, with each one's last failure and
when it next lets a runner through, and the warnings of the last 24 hours,
such as servers lost. Every command takes `--json`.

## Taking a server out

Before restarting an agent or rebooting its server, take the server out of
placement:

```sh
sudo fc-scaleset ctl server cordon fsn1-01    # no new runners; its runners carry on
sudo fc-scaleset ctl server drain fsn1-01 --wait --timeout 2h
sudo fc-scaleset ctl server uncordon fsn1-01  # undo either
```

`drain` cordons the server, then removes its runners that aren't busy,
through GitHub first, so one that just took a job keeps it. Busy runners
finish their jobs, and other servers get replacements. With `--wait`, it
lists the runners left as they change and returns once there are none, or
fails after `--timeout`. Restarting an agent stops every microVM it runs,
busy ones too, so drain first. Each change is logged and recorded as an
event.

To change a server's labels, or which of them it's dedicated to:

```sh
sudo fc-scaleset ctl server label fsn1-01 pool=big zone-   # set pool, remove zone
sudo fc-scaleset ctl server label fsn1-01 --dedicated pool # only scale sets asking for pool
```

New runners follow the labels; running ones aren't moved. To retire a
server, drain it, then `ctl server delete fsn1-01`. That forgets it and
revokes its token: its agent stops its microVMs and exits, and the name can
be used again. A server with runners is refused unless `--force`, which
stops them, busy ones too.

`ctl runner stop <runner>` stops one runner at once, busy or not, so a job
it's running fails; its registration is removed from GitHub, and scaling
replaces it if it's still wanted.

## Pausing a scale set

```sh
sudo fc-scaleset ctl scaleset pause linux
sudo fc-scaleset ctl scaleset resume linux
```

`pause` closes the scale set's message session, so GitHub sends it no more
jobs, and empties it the way a drain empties a server: runners waiting for
a server are dropped, and starting and idle ones are removed, through
GitHub first, because an idle runner would otherwise go on taking jobs.
Busy runners finish their jobs, and so does one that took a job just as
it was being removed. A paused scale set stays paused across restarts.
`resume` opens the session again, and scaling adds the runners it needs.
`ctl scalesets` shows which are paused, and each change is logged and
recorded as an event.

## Removing a scale set

Remove it from `scaleSets` and reload the controller. Its worker uses the
stored configuration to drain it: it opens no message session, cancels
pending runners, removes starting and idle runners through GitHub first,
and lets busy ones finish. A runner that took a job just before removal
also finishes. Registration lookups and cleanup keep running.

```sh
sudo fc-scaleset ctl scalesets
sudo fc-scaleset ctl runners --scale-set linux
# Once no runners remain:
sudo fc-scaleset ctl scaleset delete linux
```

`delete` requires the scale set to be out of the config and drained. It
looks it up on GitHub by its stored URL, runner group and name, rather than
trusting a cached ID, and deletes it there before deleting the local row.
If another local scale set shares that remote identity, deletion is
refused: forget the removed row instead. A missing remote set or runner
group counts as already deleted. Authentication failures, including a
token endpoint's 404, keep the local row, as do other GitHub failures, so
the command can be retried. Runner history stays.

For cleanup that can't finish, such as revoked credentials, use
`ctl scaleset forget linux`. It requires the scale set to be out of the
config, but doesn't contact GitHub. It stops its runners, **busy ones
too**, and drops the scale set row and its breakers. MicroVMs keep holding
their room until the agents report them gone. The scale set and remaining
registrations stay on GitHub; clean them up there. Both commands record
an event.

If a removed set's GitHub client can't start, such as with an empty token
file, its cleanup is blocked, but the admin API and unrelated sets stay
up. `ctl scalesets --json` shows the error, and an event records it. Fix
the credential file and reload to resume cleanup, or forget the set.
A configured set's client failure still refuses the start.
A failed credential reload keeps the previous workers running.

There are two tracked cleanup limitations:
[missing credential files on removed-only entries](https://github.com/pipelineorbit/fc-scaleset/issues/32)
still fail startup validation before the admin fallback, and
[malformed successful scale set lookup responses](https://github.com/pipelineorbit/fc-scaleset/issues/33)
can still be mistaken for absence during deletion. Neither is fixed by
reload. Keep removed-only credential files readable until those entries
are no longer needed.

## What happens to a job

1. GitHub tells the scale set's listener a job is waiting. The controller
   adds a runner for it.
2. The scheduler places it on a ready server that has the scale set's image
   ready and room for it.
3. The controller asks GitHub for the runner's JIT config, and the server's
   agent sees the runner on its next poll.
4. The agent boots the microVM. Once the runner is listening, GitHub gives
   it the job.
5. When the job completes, the guest exits, the agent says so, and the
   controller removes what's left of the runner.

A runner that never listens is removed after 5 minutes, through GitHub first,
so a runner that took a job meanwhile finishes it. A runner placed but not
yet registered when its scale set's listener goes down is dropped, since
only a live listener registers runners; once the listener is back, it adds
the runners its jobs need. Images are resolved and
checked before they're used: a tag pushed with something that isn't a runner
image, or whose root file system doesn't fit the scale set's disk, isn't
rolled out, and the scale set keeps the image it has.

## When a server goes away

A server reports every 10 seconds. Without a report for 40 seconds it's not
ready: nothing new is placed on it, and nothing else changes, so a blip
costs no jobs. After `serverLostAfter` more (5 minutes by default) it's
lost, and the controller logs `a server is lost` and records an event:

- runners still being registered there are dropped;
- starting and idle runners are removed from GitHub first, then end as
  `lost` and are replaced on other servers. One that took a job meanwhile
  stays, because GitHub refuses to remove it, and finishes the job;
- busy runners are left to their jobs. If the server is really gone, GitHub
  fails the job once the runner stops answering. The controller also asks
  GitHub every 15 minutes whether each one still exists, and ends it once it
  doesn't.

A controller restart gives every server a full 40 seconds to report, so a
restart doesn't make servers look lost. When a lost server comes back, its
agent stops the microVMs the controller gave up on, and nothing new is
placed on the server until it has. If its agent restarted instead, the
runners it had end as `agent-restarted`.

## When runners keep failing

Failures count against what they're probably the fault of:

| Failure | Counts against |
|---|---|
| The agent couldn't start the microVM, or it never ran within 5 minutes | The server |
| The agent refused the runner (no room, or its image wasn't ready) | The server, as a refusal |
| The microVM ran, but ended or never had its runner listening before a job | The scale set, on that server |

Three in a row open a breaker: on the server, nothing more is placed there;
on a scale set on a server, that scale set isn't placed there. While a scale
set's breakers are open on two servers, or on the only server it can use,
it's held everywhere, so a broken image stops its scale set rather than
trying every server in turn. Other scale sets carry on.

A breaker waits 30 seconds, then lets one runner through. If that runner
fails, the breaker waits twice as long, up to 10 minutes. If it gets to
`listening`, the breaker closes, on probation for 10 minutes: one failure
in that time opens it again with a longer wait. Runners placed before a
breaker opened don't count for or against it. An exit that turns out to be
a short job, when its job message arrives, counts as a success instead, and
undoes the opening it caused. The controller
logs `a breaker opened` and `a breaker closed`. Breakers live in memory, so
a restart closes them.
