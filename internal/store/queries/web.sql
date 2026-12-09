-- name: WebListRunners :many
SELECT name, scale_set, server_name, phase, image, created_at, end_reason
FROM runners
WHERE (CAST(sqlc.arg(scale_set) AS TEXT) = '' OR scale_set = sqlc.arg(scale_set))
  AND (CAST(sqlc.arg(server_name) AS TEXT) = '' OR server_name = sqlc.arg(server_name))
  AND (CAST(sqlc.arg(phase) AS TEXT) = '' OR phase = sqlc.arg(phase))
  AND (CAST(sqlc.arg(active_only) AS INTEGER) = 0 OR phase != 'terminated')
  AND (created_at, name) < (CAST(sqlc.arg(before_at) AS INTEGER), CAST(sqlc.arg(before_name) AS TEXT))
ORDER BY created_at DESC, name DESC LIMIT sqlc.arg(page_size);

-- name: WebListJobs :many
SELECT j.*, CAST(coalesce(r.server_name, '') AS TEXT) AS server_name
FROM jobs j LEFT JOIN runners r ON r.name = j.runner_name
WHERE (CAST(sqlc.arg(scale_set) AS TEXT) = '' OR j.scale_set = sqlc.arg(scale_set))
  AND (CAST(sqlc.arg(repository) AS TEXT) = '' OR j.repository = sqlc.arg(repository))
  AND (CAST(sqlc.arg(result) AS TEXT) = '' OR j.result = sqlc.arg(result))
  AND (j.seen_at, j.scale_set, j.runner_request_id, j.fallback_id) <
      (CAST(sqlc.arg(before_at) AS INTEGER), CAST(sqlc.arg(before_set) AS TEXT),
       CAST(sqlc.arg(before_id) AS INTEGER), CAST(sqlc.arg(before_fallback_id) AS TEXT))
ORDER BY j.seen_at DESC, j.scale_set DESC, j.runner_request_id DESC, j.fallback_id DESC LIMIT sqlc.arg(page_size);

-- name: WebListEvents :many
SELECT * FROM events
WHERE id < CAST(sqlc.arg(before) AS TEXT)
  AND (CAST(sqlc.arg(severity) AS TEXT) = '' OR severity = sqlc.arg(severity))
  AND (CAST(sqlc.arg(kind) AS TEXT) = '' OR kind = sqlc.arg(kind))
  AND (CAST(sqlc.arg(object) AS TEXT) = '' OR object = sqlc.arg(object))
ORDER BY id DESC LIMIT sqlc.arg(page_size);

-- name: WebLastReload :one
SELECT * FROM events
WHERE object = 'controller' AND kind IN ('configuration-reloaded', 'configuration-reload-failed')
ORDER BY at DESC, id DESC LIMIT 1;

-- name: WebLastImageRollout :one
SELECT * FROM events
WHERE object = ? AND kind = 'image-rollout'
ORDER BY at DESC, id DESC LIMIT 1;

-- name: WebOldPending :many
SELECT name FROM runners
WHERE phase = 'pending' AND created_at < CAST(sqlc.arg(before_at) AS INTEGER)
ORDER BY created_at, name LIMIT sqlc.arg(page_size);

-- name: WebFleetSamples :many
SELECT at, CAST(sum(desired) AS INTEGER) AS desired, CAST(sum(pending) AS INTEGER) AS pending,
       CAST(sum(starting) AS INTEGER) AS starting, CAST(sum(idle) AS INTEGER) AS idle,
       CAST(sum(busy) AS INTEGER) AS busy, CAST(sum(assigned_jobs) AS INTEGER) AS assigned_jobs
FROM scale_set_samples WHERE at >= sqlc.arg(from_at) AND at < sqlc.arg(to_at)
GROUP BY at ORDER BY at;

-- name: WebServerSampleSeries :many
WITH bounds AS (SELECT CAST(sqlc.arg(bucket_ms) AS INTEGER) AS bucket_ms), buckets(at) AS (
    SELECT max(sample.at) FROM server_samples sample
    CROSS JOIN bounds
    WHERE sample.server_id = sqlc.arg(server_id) AND sample.at >= sqlc.arg(from_at) AND sample.at < sqlc.arg(to_at)
    GROUP BY sample.at / bounds.bucket_ms
)
SELECT s.at, s.cpu_percent, s.memory_used_mib, s.disk_free_gib, s.load1, s.microvms
FROM server_samples s JOIN buckets b ON s.at = b.at
WHERE s.server_id = sqlc.arg(server_id)
ORDER BY s.at;

-- name: WebScaleSetSampleSeries :many
WITH bounds AS (SELECT CAST(sqlc.arg(bucket_ms) AS INTEGER) AS bucket_ms), buckets(at) AS (
    SELECT max(sample.at) FROM scale_set_samples sample
    CROSS JOIN bounds
    WHERE sample.scale_set = sqlc.arg(scale_set) AND sample.at >= sqlc.arg(from_at) AND sample.at < sqlc.arg(to_at)
    GROUP BY sample.at / bounds.bucket_ms
)
SELECT s.at, s.desired, s.pending, s.starting, s.idle, s.busy, s.assigned_jobs
FROM scale_set_samples s JOIN buckets b ON s.at = b.at
WHERE s.scale_set = sqlc.arg(scale_set)
ORDER BY s.at;

-- name: WebJobDurations :many
SELECT queued_at, runner_assigned_at, finished_at
FROM jobs
WHERE (CAST(sqlc.arg(scale_set) AS TEXT) = '' OR scale_set = sqlc.arg(scale_set))
  AND ((runner_assigned_at >= CAST(sqlc.arg(from_at) AS INTEGER) AND runner_assigned_at < CAST(sqlc.arg(to_at) AS INTEGER))
    OR (finished_at >= CAST(sqlc.arg(from_at) AS INTEGER) AND finished_at < CAST(sqlc.arg(to_at) AS INTEGER)))
  AND runner_assigned_at IS NOT NULL
LIMIT sqlc.arg(page_size);

-- name: WebJobResults :many
SELECT result, count(*) AS total FROM jobs
WHERE (CAST(sqlc.arg(scale_set) AS TEXT) = '' OR scale_set = sqlc.arg(scale_set))
  AND finished_at >= sqlc.arg(from_at) AND finished_at < sqlc.arg(to_at)
  AND result != ''
GROUP BY result;

-- name: WebRunnerBoots :many
SELECT registering_at, CAST(coalesce(idle_at, busy_at) AS INTEGER) AS listening_at FROM runners
WHERE (CAST(sqlc.arg(scale_set) AS TEXT) = '' OR scale_set = sqlc.arg(scale_set))
  AND ((idle_at >= CAST(sqlc.arg(from_at) AS INTEGER) AND idle_at < CAST(sqlc.arg(to_at) AS INTEGER))
    OR (idle_at IS NULL AND busy_at >= CAST(sqlc.arg(from_at) AS INTEGER) AND busy_at < CAST(sqlc.arg(to_at) AS INTEGER)))
  AND registering_at IS NOT NULL
LIMIT sqlc.arg(page_size);

-- name: WebRunnerEnds :many
SELECT end_reason, count(*) AS total FROM runners
WHERE (CAST(sqlc.arg(scale_set) AS TEXT) = '' OR scale_set = sqlc.arg(scale_set))
  AND terminated_at >= sqlc.arg(from_at) AND terminated_at < sqlc.arg(to_at) AND end_reason != ''
GROUP BY end_reason;

-- name: WebSampleBusyShare :one
SELECT CAST(coalesce(sum(busy), 0) AS INTEGER) AS busy,
       CAST(coalesce(sum(busy + idle + starting), 0) AS INTEGER) AS running
FROM scale_set_samples
WHERE (CAST(sqlc.arg(scale_set) AS TEXT) = '' OR scale_set = sqlc.arg(scale_set))
  AND at >= sqlc.arg(from_at) AND at < sqlc.arg(to_at);

-- name: WebSampleFleetUse :one
SELECT CAST(coalesce(sum(allocatable_vcpus), 0) AS INTEGER) AS available_vcpus,
       CAST(coalesce(sum(allocatable_memory_mib), 0) AS INTEGER) AS available_memory,
       CAST(coalesce(sum(allocated_vcpus), 0) AS INTEGER) AS used_vcpus,
       CAST(coalesce(sum(allocated_memory_mib), 0) AS INTEGER) AS used_memory
FROM server_samples WHERE at >= sqlc.arg(from_at) AND at < sqlc.arg(to_at);

-- name: WebSampleScaleSetUse :one
SELECT CAST(coalesce(sum(s.allocated_vcpus), 0) AS INTEGER) AS used_vcpus,
       CAST(coalesce(sum(s.allocated_memory_mib), 0) AS INTEGER) AS used_memory
FROM scale_set_samples s
WHERE scale_set = ? AND at >= sqlc.arg(from_at) AND at < sqlc.arg(to_at);

-- name: WebScaleSetAllocations :many
SELECT scale_set, CAST(sum(vcpus) AS INTEGER) AS vcpus,
       CAST(sum(memory_mib) AS INTEGER) AS memory_mib, count(*) AS microvms
FROM runners WHERE server_id IS NOT NULL AND phase IN ('registering', 'starting', 'idle', 'busy', 'stopping')
  AND vm_gone_at IS NULL GROUP BY scale_set;

-- name: CountUnknownRegistrationsByScaleSet :many
SELECT scale_set, count(*) AS registrations FROM runners WHERE registration = 'unknown' GROUP BY scale_set;

-- name: WebInsertServerSample :exec
INSERT INTO server_samples (server_id, at, cpu_percent, memory_used_mib, disk_free_gib, load1, microvms,
    allocatable_vcpus, allocatable_memory_mib, allocated_vcpus, allocated_memory_mib)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (server_id, at) DO NOTHING;

-- name: WebInsertScaleSetSample :exec
INSERT INTO scale_set_samples (scale_set, at, desired, pending, starting, idle, busy, assigned_jobs,
    allocated_vcpus, allocated_memory_mib)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (scale_set, at) DO NOTHING;
