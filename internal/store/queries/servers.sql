-- name: InsertServer :exec
INSERT INTO servers (id, name, token_hash, join_token_id, labels, dedicated, joined_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetServer :one
SELECT * FROM servers WHERE id = ?;

-- name: GetServerByName :one
SELECT * FROM servers WHERE name = ?;

-- name: GetServerByTokenHash :one
SELECT * FROM servers WHERE token_hash = ?;

-- name: ListServers :many
SELECT * FROM servers ORDER BY name;

-- name: ConnectServer :execrows
-- A newer run of the agent: a lower run number, or the same number with
-- another run ID, changes nothing.
UPDATE servers SET run_number = sqlc.arg(run_number), run_id = sqlc.arg(run_id), last_seen_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND run_number < sqlc.arg(run_number);

-- name: UpdateServerReport :exec
-- Facts, capacity, checks and images replace the previous ones; the caller
-- only writes when they changed.
UPDATE servers SET facts = ?, capacity = ?, checks = ?, images = ? WHERE id = ?;

-- name: TouchServer :exec
UPDATE servers SET last_seen_at = ? WHERE id = ?;

-- name: SetServerCordoned :execrows
UPDATE servers SET cordoned = ? WHERE name = ?;

-- name: SetServerDraining :execrows
-- Draining cordons too; uncordoning ends both.
UPDATE servers SET draining = sqlc.arg(draining), cordoned = CASE WHEN sqlc.arg(draining) THEN 1 ELSE cordoned END
WHERE name = sqlc.arg(name);

-- name: UncordonServer :execrows
UPDATE servers SET cordoned = 0, draining = 0 WHERE name = ?;

-- name: SetServerLabels :execrows
UPDATE servers SET labels = ?, dedicated = ? WHERE name = ?;

-- name: DeleteServer :execrows
DELETE FROM servers WHERE id = ?;
