-- name: InsertServerSample :exec
INSERT INTO server_samples (server_id, at, cpu_percent, memory_used_mib, disk_free_gib, load1, microvms)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (server_id, at) DO NOTHING;

-- name: InsertScaleSetSample :exec
INSERT INTO scale_set_samples (scale_set, at, desired, pending, starting, idle, busy, assigned_jobs)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (scale_set, at) DO NOTHING;

-- name: ServerSamples :many
SELECT * FROM server_samples WHERE server_id = ? AND at >= ? AND at < ? ORDER BY at;

-- name: ScaleSetSamples :many
SELECT * FROM scale_set_samples WHERE scale_set = ? AND at >= ? AND at < ? ORDER BY at;

-- name: DeleteServerSamples :execrows
DELETE FROM server_samples WHERE rowid IN (SELECT s.rowid FROM server_samples s WHERE s.at < sqlc.arg(before) LIMIT sqlc.arg(batch));

-- name: DeleteScaleSetSamples :execrows
DELETE FROM scale_set_samples WHERE rowid IN (SELECT s.rowid FROM scale_set_samples s WHERE s.at < sqlc.arg(before) LIMIT sqlc.arg(batch));
