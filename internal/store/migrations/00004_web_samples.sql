-- +goose Up
ALTER TABLE server_samples ADD COLUMN allocatable_vcpus INTEGER;
ALTER TABLE server_samples ADD COLUMN allocatable_memory_mib INTEGER;
ALTER TABLE server_samples ADD COLUMN allocated_vcpus INTEGER;
ALTER TABLE server_samples ADD COLUMN allocated_memory_mib INTEGER;
ALTER TABLE scale_set_samples ADD COLUMN allocated_vcpus INTEGER;
ALTER TABLE scale_set_samples ADD COLUMN allocated_memory_mib INTEGER;
ALTER TABLE scale_sets ADD COLUMN image_metadata TEXT NOT NULL DEFAULT '';

CREATE INDEX runners_web_created ON runners (created_at DESC, name DESC);
CREATE INDEX runners_web_idle ON runners (idle_at) WHERE idle_at IS NOT NULL;
CREATE INDEX runners_web_busy ON runners (busy_at) WHERE idle_at IS NULL AND busy_at IS NOT NULL;
CREATE INDEX jobs_web_assigned ON jobs (runner_assigned_at) WHERE runner_assigned_at IS NOT NULL;
CREATE INDEX jobs_web_finished ON jobs (finished_at) WHERE finished_at IS NOT NULL;

-- +goose Down
DROP INDEX runners_web_created;
DROP INDEX runners_web_idle;
DROP INDEX runners_web_busy;
DROP INDEX jobs_web_assigned;
DROP INDEX jobs_web_finished;
ALTER TABLE scale_sets DROP COLUMN image_metadata;
ALTER TABLE scale_set_samples DROP COLUMN allocated_memory_mib;
ALTER TABLE scale_set_samples DROP COLUMN allocated_vcpus;
ALTER TABLE server_samples DROP COLUMN allocated_memory_mib;
ALTER TABLE server_samples DROP COLUMN allocated_vcpus;
ALTER TABLE server_samples DROP COLUMN allocatable_memory_mib;
ALTER TABLE server_samples DROP COLUMN allocatable_vcpus;
