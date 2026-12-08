-- Jobs are listed and aged by when the controller first heard of them,
-- since GitHub's own times can be missing: a JobCompleted can arrive without
-- its JobAvailable. Pages go by (seen_at, scale_set, runner_request_id),
-- which is unique.

-- +goose Up
ALTER TABLE jobs ADD COLUMN seen_at INTEGER NOT NULL DEFAULT 0;
UPDATE jobs SET seen_at = coalesce(queued_at, runner_assigned_at, finished_at, 0);
DROP INDEX jobs_scale_set_queued;
DROP INDEX jobs_repository_queued;
CREATE INDEX jobs_seen ON jobs (seen_at);
CREATE INDEX jobs_scale_set_seen ON jobs (scale_set, seen_at);
CREATE INDEX jobs_repository_seen ON jobs (repository, seen_at);

-- +goose Down
DROP INDEX jobs_repository_seen;
DROP INDEX jobs_scale_set_seen;
DROP INDEX jobs_seen;
CREATE INDEX jobs_scale_set_queued ON jobs (scale_set, queued_at);
CREATE INDEX jobs_repository_queued ON jobs (repository, queued_at);
ALTER TABLE jobs DROP COLUMN seen_at;
