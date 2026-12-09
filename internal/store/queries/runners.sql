-- Runners move forward through their phases only. Every change names the
-- phases it may come from; zero rows changed means the runner had already
-- moved on, and the caller re-reads it. Changes agents see stamp the
-- transaction's revision. See docs/design/02-controller.md#runner-lifecycle.

-- name: InsertRunner :exec
INSERT INTO runners (name, scale_set, phase, image, vcpus, memory_mib, disk_gib, boot_args, created_at)
VALUES (?, ?, 'pending', ?, ?, ?, ?, ?, ?);

-- name: GetRunner :one
SELECT * FROM runners WHERE name = ?;

-- name: ListRunners :many
-- Every runner of a scale set that isn't terminated, oldest first.
SELECT * FROM runners WHERE scale_set = ? AND phase != 'terminated' ORDER BY created_at, name;

-- name: ListAllRunners :many
-- Every runner that isn't terminated, oldest first.
SELECT * FROM runners WHERE phase != 'terminated' ORDER BY created_at, name;

-- name: ListServerRunners :many
SELECT * FROM runners WHERE server_id = ? AND phase != 'terminated' ORDER BY created_at, name;

-- name: CountRunnersByPhase :many
SELECT scale_set, phase, count(*) AS runners FROM runners WHERE phase != 'terminated' GROUP BY scale_set, phase;

-- name: PendingRunners :many
-- The scheduler's queue: oldest first.
SELECT * FROM runners WHERE phase = 'pending' ORDER BY created_at, name;

-- name: ServerAllocations :many
-- What each server's runners hold: from registering until their microVM is
-- gone, whatever their registration is doing.
SELECT server_id,
       count(*) AS microvms,
       CAST(coalesce(sum(vcpus), 0) AS INTEGER) AS vcpus,
       CAST(coalesce(sum(memory_mib), 0) AS INTEGER) AS memory_mib,
       CAST(coalesce(sum(disk_gib), 0) AS INTEGER) AS disk_gib,
       CAST(coalesce(sum(phase IN ('registering', 'starting')), 0) AS INTEGER) AS launching
FROM runners
WHERE server_id IS NOT NULL
  AND phase IN ('registering', 'starting', 'idle', 'busy', 'stopping')
  AND vm_gone_at IS NULL
GROUP BY server_id;

-- name: MarkRegistering :execrows
-- The scheduler placed it on a server.
UPDATE runners
SET phase = 'registering', server_id = sqlc.arg(server_id), server_name = sqlc.arg(server_name),
    image = sqlc.arg(image), registering_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase = 'pending';

-- name: MarkRegistrationRequested :execrows
-- Written before the JIT config is requested, so a crash mid-request leaves a
-- registration to look up rather than one nobody knows about.
UPDATE runners SET registration = 'unknown', next_lookup_at = CAST(sqlc.arg(next_lookup_at) AS INTEGER)
WHERE name = sqlc.arg(name) AND phase = 'registering' AND registration = 'none';

-- name: MarkStarting :execrows
-- GitHub returned a JIT config: the runner is registered and goes to its
-- server's agent.
UPDATE runners
SET phase = 'starting', registration = 'registered', github_runner_id = sqlc.arg(github_runner_id),
    next_lookup_at = NULL, stop_at = sqlc.arg(stop_at), assigned_revision = sqlc.arg(revision),
    starting_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase = 'registering';

-- name: MarkIdle :execrows
UPDATE runners SET phase = 'idle', idle_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase = 'starting';

-- name: MarkBusy :execrows
UPDATE runners SET phase = 'busy', busy_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase IN ('starting', 'idle');

-- name: CompleteRunner :execrows
-- GitHub sent JobCompleted: the runner no longer counts, GitHub has removed
-- its registration (it's ephemeral), and the guest has until its stop time,
-- 30 seconds away or sooner, to exit by itself. desired stays running, so
-- its agent doesn't stop it before then.
UPDATE runners
SET phase = 'stopping', registration = 'removed', end_reason = 'completed',
    stop_at = CASE WHEN stop_at IS NULL OR stop_at > CAST(sqlc.arg(stop_at) AS INTEGER)
                   THEN CAST(sqlc.arg(stop_at) AS INTEGER) ELSE stop_at END,
    stopping_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase IN ('starting', 'idle', 'busy');

-- name: StopRunner :execrows
-- The microVM ended, the agent restarted, an operator stopped it, or it
-- overran its stop time: its agent stops it now.
UPDATE runners
SET phase = 'stopping', desired = 'stopped', end_reason = sqlc.arg(end_reason), error = sqlc.arg(error),
    stopping_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase IN ('starting', 'idle', 'busy');

-- name: StopOverrunRunner :execrows
-- A runner whose job completed, still running well past its stop time: its
-- agent stops it now. Its end reason stays.
UPDATE runners SET desired = 'stopped', revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase = 'stopping' AND desired = 'running' AND vm_gone_at IS NULL;

-- name: StopUnbusyRunner :execrows
-- After GitHub removed its registration: only a runner that hasn't been
-- given a job can be ended this way.
UPDATE runners
SET phase = 'stopping', desired = 'stopped', registration = 'removed', end_reason = sqlc.arg(end_reason),
    stopping_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase IN ('starting', 'idle');

-- name: StopRegisteringRunner :execrows
-- The JIT config request failed, its server was lost, or the controller
-- restarted mid-request. The registration stays as it is: an unknown one is
-- looked up and removed.
UPDATE runners
SET phase = 'stopping', desired = 'stopped', end_reason = sqlc.arg(end_reason), error = sqlc.arg(error),
    vm_gone_at = CAST(sqlc.arg(now) AS INTEGER), stopping_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase = 'registering';

-- name: CancelPendingRunner :execrows
-- Fewer runners wanted: nothing exists anywhere to clean up.
UPDATE runners
SET phase = 'terminated', end_reason = sqlc.arg(end_reason), terminated_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase = 'pending';

-- name: MarkVMGone :execrows
-- The agent reported the microVM gone, or its server was lost: its room is free.
UPDATE runners SET vm_gone_at = CAST(sqlc.arg(now) AS INTEGER)
WHERE name = sqlc.arg(name) AND vm_gone_at IS NULL AND phase IN ('registering', 'starting', 'idle', 'busy', 'stopping');

-- name: RecordRegistration :execrows
-- A lookup found an unknown registration: its ID is kept, so removing it
-- needn't wait on another lookup.
UPDATE runners SET registration = 'registered', github_runner_id = sqlc.arg(github_runner_id), next_lookup_at = NULL
WHERE name = sqlc.arg(name) AND registration = 'unknown';

-- name: MarkRegistrationRemoved :execrows
-- GitHub removed the registration, or says there's none by that name.
UPDATE runners SET registration = 'removed', next_lookup_at = NULL
WHERE name = sqlc.arg(name) AND registration IN ('unknown', 'registered');

-- name: TerminateRunner :execrows
-- Its microVM is gone and no registration of it can run a job.
UPDATE runners SET phase = 'terminated', terminated_at = CAST(sqlc.arg(now) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase = 'stopping' AND vm_gone_at IS NOT NULL
  AND registration IN ('none', 'removed');

-- name: SetStopAt :execrows
-- Brings a runner's stop time forward, never back.
UPDATE runners SET stop_at = CAST(sqlc.arg(stop_at) AS INTEGER), revision = sqlc.arg(revision)
WHERE name = sqlc.arg(name) AND phase != 'terminated' AND (stop_at IS NULL OR stop_at > CAST(sqlc.arg(stop_at) AS INTEGER));

-- name: SetConsoleTail :exec
UPDATE runners SET console_tail = ? WHERE name = ?;

-- name: SetRunnerDiagnostics :execrows
-- An ended microVM's error and console tail, whenever its agent sends them,
-- whatever the runner's phase. Only the server it was placed on can set
-- them, and an empty value keeps what's there.
UPDATE runners
SET error = coalesce(nullif(CAST(sqlc.arg(error) AS TEXT), ''), error),
    console_tail = coalesce(nullif(CAST(sqlc.arg(console_tail) AS TEXT), ''), console_tail)
WHERE name = sqlc.arg(name) AND server_id = sqlc.arg(server_id);

-- name: ScheduleLookup :exec
UPDATE runners SET next_lookup_at = sqlc.narg(next_lookup_at), lookups = lookups + 1 WHERE name = sqlc.arg(name);

-- name: LookupsDue :many
-- Unknown registrations to look up by name, oldest first.
SELECT * FROM runners WHERE next_lookup_at IS NOT NULL AND next_lookup_at <= CAST(sqlc.arg(now) AS INTEGER) ORDER BY next_lookup_at;

-- name: AssignmentsSince :many
-- A server's watch: its runners from starting on, changed after the agent's
-- revision, terminated ones included so the agent hears about every end.
SELECT * FROM runners
WHERE server_id = sqlc.arg(server_id) AND revision > sqlc.arg(since)
  AND phase IN ('starting', 'idle', 'busy', 'stopping', 'terminated')
ORDER BY revision, name;

-- name: AllAssignments :many
-- A server's full list, after an agent connects or resyncs.
SELECT * FROM runners
WHERE server_id = ? AND phase IN ('starting', 'idle', 'busy', 'stopping')
ORDER BY revision, name;

-- name: DeleteTerminatedRunners :execrows
-- Retention, in batches.
DELETE FROM runners WHERE name IN (
  SELECT r.name FROM runners r WHERE r.phase = 'terminated' AND r.terminated_at < CAST(sqlc.arg(before) AS INTEGER) LIMIT sqlc.arg(batch)
);

-- name: ClearConsoleTails :execrows
UPDATE runners SET console_tail = '' WHERE console_tail != '' AND phase = 'terminated' AND terminated_at < CAST(sqlc.arg(before) AS INTEGER);

-- name: SettleExit :execrows
-- A runner whose microVM exited before any job message arrived ends with
-- the reason 'exited' until it's settled. A JobStarted or JobCompleted for
-- it within the window makes it 'completed', which takes back the failure
-- its exit counted. Only the end reason changes: the runner moves on to
-- terminated meanwhile, and keeps its phase and times.
UPDATE runners SET end_reason = 'completed'
WHERE name = sqlc.arg(name) AND end_reason = 'exited' AND stopping_at >= CAST(sqlc.arg(since) AS INTEGER);

-- name: SettleExitsOf :many
-- A paused scale set gets no job messages, so its runners' exits within the
-- window are taken as short jobs.
UPDATE runners SET end_reason = 'completed'
WHERE scale_set = sqlc.arg(scale_set) AND end_reason = 'exited' AND stopping_at >= CAST(sqlc.arg(since) AS INTEGER)
RETURNING *;

-- name: ExpireExits :many
-- Exits no job message settled within the window end as 'early-exit', which
-- the metrics count.
UPDATE runners SET end_reason = 'early-exit'
WHERE end_reason = 'exited' AND stopping_at < CAST(sqlc.arg(before) AS INTEGER)
RETURNING name, scale_set, server_id;
