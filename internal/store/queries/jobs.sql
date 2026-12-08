-- name: UpsertJob :exec
-- One row per runner request, whatever order its messages arrive in: each
-- message fills in what it knows, and never blanks what an earlier one set.
INSERT INTO jobs (scale_set, runner_request_id, job_id, repository, workflow_ref, job_display_name, event_name,
                  run_url, runner_name, result, queued_at, runner_assigned_at, finished_at, seen_at)
VALUES (sqlc.arg(scale_set), sqlc.arg(runner_request_id), sqlc.arg(job_id), sqlc.arg(repository),
        sqlc.arg(workflow_ref), sqlc.arg(job_display_name), sqlc.arg(event_name), sqlc.arg(run_url),
        sqlc.arg(runner_name), sqlc.arg(result), sqlc.narg(queued_at), sqlc.narg(runner_assigned_at),
        sqlc.narg(finished_at), sqlc.arg(now))
ON CONFLICT (scale_set, runner_request_id) DO UPDATE SET
  job_id             = CASE WHEN excluded.job_id != '' THEN excluded.job_id ELSE jobs.job_id END,
  repository         = CASE WHEN excluded.repository != '' THEN excluded.repository ELSE jobs.repository END,
  workflow_ref       = CASE WHEN excluded.workflow_ref != '' THEN excluded.workflow_ref ELSE jobs.workflow_ref END,
  job_display_name   = CASE WHEN excluded.job_display_name != '' THEN excluded.job_display_name ELSE jobs.job_display_name END,
  event_name         = CASE WHEN excluded.event_name != '' THEN excluded.event_name ELSE jobs.event_name END,
  run_url            = CASE WHEN excluded.run_url != '' THEN excluded.run_url ELSE jobs.run_url END,
  runner_name        = CASE WHEN excluded.runner_name != '' THEN excluded.runner_name ELSE jobs.runner_name END,
  result             = CASE WHEN excluded.result != '' THEN excluded.result ELSE jobs.result END,
  queued_at          = coalesce(excluded.queued_at, jobs.queued_at),
  runner_assigned_at = coalesce(excluded.runner_assigned_at, jobs.runner_assigned_at),
  finished_at        = coalesce(excluded.finished_at, jobs.finished_at);

-- name: GetJob :one
SELECT * FROM jobs WHERE scale_set = ? AND runner_request_id = ?;

-- name: GetJobByRunner :one
SELECT * FROM jobs WHERE runner_name = ? ORDER BY seen_at DESC LIMIT 1;

-- name: ListJobs :many
-- Newest first, a page at a time; an empty scale set means every one. The
-- cursor is the last row's (seen_at, scale_set, runner_request_id), which is
-- unique, so a page that ends among jobs seen in the same millisecond loses
-- none of them. The first page starts after the largest values.
SELECT * FROM jobs
WHERE (CAST(sqlc.arg(scale_set) AS TEXT) = '' OR scale_set = sqlc.arg(scale_set))
  AND (seen_at < CAST(sqlc.arg(after_seen_at) AS INTEGER)
       OR (seen_at = CAST(sqlc.arg(after_seen_at) AS INTEGER)
           AND (scale_set < CAST(sqlc.arg(after_scale_set) AS TEXT)
                OR (scale_set = CAST(sqlc.arg(after_scale_set) AS TEXT)
                    AND runner_request_id < CAST(sqlc.arg(after_request_id) AS INTEGER)))))
ORDER BY seen_at DESC, scale_set DESC, runner_request_id DESC LIMIT sqlc.arg(page_size);

-- name: DeleteJobs :execrows
DELETE FROM jobs WHERE rowid IN (SELECT j.rowid FROM jobs j WHERE j.seen_at < CAST(sqlc.arg(before) AS INTEGER) LIMIT sqlc.arg(batch));
