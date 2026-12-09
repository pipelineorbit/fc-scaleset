-- +goose Up
CREATE TABLE jobs_new (
  scale_set TEXT NOT NULL,
  runner_request_id INTEGER NOT NULL,
  fallback_id TEXT NOT NULL DEFAULT '',
  job_id TEXT NOT NULL DEFAULT '',
  repository TEXT NOT NULL DEFAULT '',
  workflow_ref TEXT NOT NULL DEFAULT '',
  job_display_name TEXT NOT NULL DEFAULT '',
  event_name TEXT NOT NULL DEFAULT '',
  run_url TEXT NOT NULL DEFAULT '',
  runner_name TEXT NOT NULL DEFAULT '',
  result TEXT NOT NULL DEFAULT '',
  queued_at INTEGER,
  runner_assigned_at INTEGER,
  finished_at INTEGER,
  seen_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (scale_set, runner_request_id, fallback_id)
) STRICT;

INSERT INTO jobs_new (scale_set, runner_request_id, fallback_id, job_id, repository, workflow_ref,
                      job_display_name, event_name, run_url, runner_name, result, queued_at,
                      runner_assigned_at, finished_at, seen_at)
SELECT scale_set, runner_request_id, CASE WHEN runner_request_id = 0 THEN job_id ELSE '' END,
       job_id, repository, workflow_ref, job_display_name, event_name, run_url, runner_name, result,
       queued_at, runner_assigned_at, finished_at, seen_at
FROM jobs;
DROP TABLE jobs;
ALTER TABLE jobs_new RENAME TO jobs;
CREATE INDEX jobs_runner ON jobs (runner_name);
CREATE INDEX jobs_seen ON jobs (seen_at);
CREATE INDEX jobs_scale_set_seen ON jobs (scale_set, seen_at);
CREATE INDEX jobs_repository_seen ON jobs (repository, seen_at);
CREATE INDEX jobs_web_assigned ON jobs (runner_assigned_at) WHERE runner_assigned_at IS NOT NULL;
CREATE INDEX jobs_web_finished ON jobs (finished_at) WHERE finished_at IS NOT NULL;
