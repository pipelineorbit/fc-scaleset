-- The controller's state. Times are INTEGER milliseconds since the Unix
-- epoch, set from Go. JSON is TEXT that no query looks inside. IDs are made in
-- Go. See docs/design/05-storage.md.

-- +goose Up

-- The revision counter: every transaction that changes what agents see takes
-- the next value first, and stamps it on the rows it changes.
CREATE TABLE counters (
  name  TEXT PRIMARY KEY,
  value INTEGER NOT NULL
) STRICT;
INSERT INTO counters (name, value) VALUES ('revision', 0);

-- The controller's own CA, when it makes one: at most one row.
CREATE TABLE ca (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  certificate TEXT NOT NULL,
  private_key TEXT NOT NULL,
  created_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE join_tokens (
  id          TEXT PRIMARY KEY,
  secret_hash BLOB NOT NULL UNIQUE,
  labels      TEXT NOT NULL DEFAULT '{}',
  dedicated   TEXT NOT NULL DEFAULT '[]',
  uses_left   INTEGER NOT NULL CHECK (uses_left >= 0),
  created_at  INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE servers (
  id            TEXT PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  token_hash    BLOB NOT NULL UNIQUE,
  join_token_id TEXT NOT NULL,
  run_number    INTEGER NOT NULL DEFAULT 0,
  run_id        TEXT NOT NULL DEFAULT '',
  labels        TEXT NOT NULL DEFAULT '{}',
  dedicated     TEXT NOT NULL DEFAULT '[]',
  cordoned      INTEGER NOT NULL DEFAULT 0 CHECK (cordoned IN (0, 1)),
  draining      INTEGER NOT NULL DEFAULT 0 CHECK (draining IN (0, 1)),
  facts         TEXT NOT NULL DEFAULT '{}',
  capacity      TEXT NOT NULL DEFAULT '{}',
  checks        TEXT NOT NULL DEFAULT '[]',
  images        TEXT NOT NULL DEFAULT '[]',
  joined_at     INTEGER NOT NULL,
  last_seen_at  INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE scale_sets (
  name            TEXT PRIMARY KEY,
  github_id       INTEGER NOT NULL DEFAULT 0,
  config          TEXT NOT NULL,
  image_digest    TEXT NOT NULL DEFAULT '',
  recent_digests  TEXT NOT NULL DEFAULT '[]',
  rejected_digest TEXT NOT NULL DEFAULT '{}',
  paused          INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0, 1)),
  status          TEXT NOT NULL DEFAULT '{}',
  created_at      INTEGER NOT NULL,
  removed_at      INTEGER
) STRICT;

-- Every runner, from pending until its row is deleted. scale_set and
-- server_name stay as text so history outlives the scale set and the server.
CREATE TABLE runners (
  name              TEXT PRIMARY KEY,
  scale_set         TEXT NOT NULL,
  server_id         TEXT REFERENCES servers (id) ON DELETE SET NULL,
  server_name       TEXT NOT NULL DEFAULT '',
  phase             TEXT NOT NULL CHECK (phase IN ('pending', 'registering', 'starting', 'idle', 'busy', 'stopping', 'terminated')),
  registration      TEXT NOT NULL DEFAULT 'none' CHECK (registration IN ('none', 'unknown', 'registered', 'removed')),
  github_runner_id  INTEGER NOT NULL DEFAULT 0,
  image             TEXT NOT NULL DEFAULT '',
  vcpus             INTEGER NOT NULL,
  memory_mib        INTEGER NOT NULL,
  disk_gib          INTEGER NOT NULL,
  boot_args         TEXT NOT NULL DEFAULT '',
  desired           TEXT NOT NULL DEFAULT 'running' CHECK (desired IN ('running', 'stopped')),
  stop_at           INTEGER,
  assigned_revision INTEGER NOT NULL DEFAULT 0,
  vm_gone_at        INTEGER,
  end_reason        TEXT NOT NULL DEFAULT '',
  error             TEXT NOT NULL DEFAULT '',
  console_tail      TEXT NOT NULL DEFAULT '',
  next_lookup_at    INTEGER,
  lookups           INTEGER NOT NULL DEFAULT 0,
  created_at        INTEGER NOT NULL,
  registering_at    INTEGER,
  starting_at       INTEGER,
  idle_at           INTEGER,
  busy_at           INTEGER,
  stopping_at       INTEGER,
  terminated_at     INTEGER,
  revision          INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX runners_server_revision ON runners (server_id, revision);
CREATE INDEX runners_scale_set_phase ON runners (scale_set, phase);
CREATE INDEX runners_phase_created ON runners (phase, created_at);
CREATE INDEX runners_terminated ON runners (terminated_at);
CREATE INDEX runners_next_lookup ON runners (next_lookup_at) WHERE next_lookup_at IS NOT NULL;

-- One row per runner request (job) GitHub tells a scale set about.
CREATE TABLE jobs (
  scale_set          TEXT NOT NULL,
  runner_request_id  INTEGER NOT NULL,
  job_id             TEXT NOT NULL DEFAULT '',
  repository         TEXT NOT NULL DEFAULT '',
  workflow_ref       TEXT NOT NULL DEFAULT '',
  job_display_name   TEXT NOT NULL DEFAULT '',
  event_name         TEXT NOT NULL DEFAULT '',
  run_url            TEXT NOT NULL DEFAULT '',
  runner_name        TEXT NOT NULL DEFAULT '',
  result             TEXT NOT NULL DEFAULT '',
  queued_at          INTEGER,
  runner_assigned_at INTEGER,
  finished_at        INTEGER,
  -- When the controller first heard of the job, whichever message came
  -- first: lists and retention go by it, since GitHub's times may be missing.
  seen_at            INTEGER NOT NULL,
  PRIMARY KEY (scale_set, runner_request_id)
) STRICT;
CREATE INDEX jobs_seen ON jobs (seen_at);
CREATE INDEX jobs_scale_set_seen ON jobs (scale_set, seen_at);
CREATE INDEX jobs_repository_seen ON jobs (repository, seen_at);
CREATE INDEX jobs_runner ON jobs (runner_name);

-- What happened, for the UI. IDs are ULIDs, so they sort by time.
CREATE TABLE events (
  id       TEXT PRIMARY KEY,
  at       INTEGER NOT NULL,
  severity TEXT NOT NULL CHECK (severity IN ('info', 'warning', 'error')),
  kind     TEXT NOT NULL,
  object   TEXT NOT NULL DEFAULT '',
  reason   TEXT NOT NULL DEFAULT '',
  message  TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX events_at ON events (at);
CREATE INDEX events_object ON events (object, at);

CREATE TABLE server_samples (
  server_id       TEXT NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
  at              INTEGER NOT NULL,
  cpu_percent     REAL NOT NULL,
  memory_used_mib INTEGER NOT NULL,
  disk_free_gib   INTEGER NOT NULL,
  load1           REAL NOT NULL,
  microvms        INTEGER NOT NULL,
  PRIMARY KEY (server_id, at)
) STRICT;
CREATE INDEX server_samples_at ON server_samples (at);

CREATE TABLE scale_set_samples (
  scale_set     TEXT NOT NULL,
  at            INTEGER NOT NULL,
  desired       INTEGER NOT NULL,
  pending       INTEGER NOT NULL,
  starting      INTEGER NOT NULL,
  idle          INTEGER NOT NULL,
  busy          INTEGER NOT NULL,
  assigned_jobs INTEGER NOT NULL,
  PRIMARY KEY (scale_set, at)
) STRICT;
CREATE INDEX scale_set_samples_at ON scale_set_samples (at);

CREATE TABLE ui_sessions (
  id_hash          BLOB PRIMARY KEY,
  password_hash_id TEXT NOT NULL,
  created_at       INTEGER NOT NULL,
  expires_at       INTEGER NOT NULL,
  last_used_at     INTEGER NOT NULL
) STRICT;

-- +goose Down
DROP TABLE ui_sessions;
DROP TABLE scale_set_samples;
DROP TABLE server_samples;
DROP TABLE events;
DROP TABLE jobs;
DROP TABLE runners;
DROP TABLE scale_sets;
DROP TABLE servers;
DROP TABLE join_tokens;
DROP TABLE ca;
DROP TABLE counters;
