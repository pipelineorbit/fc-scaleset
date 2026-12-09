-- name: UpsertScaleSet :exec
-- From the config file: a scale set added, changed, or added back before it
-- finished draining.
INSERT INTO scale_sets (name, config, created_at) VALUES (sqlc.arg(name), sqlc.arg(config), sqlc.arg(now))
ON CONFLICT (name) DO UPDATE SET config = excluded.config, removed_at = NULL;

-- name: GetScaleSet :one
SELECT * FROM scale_sets WHERE name = ?;

-- name: ListScaleSets :many
SELECT * FROM scale_sets ORDER BY name;

-- name: SetScaleSetGitHubID :exec
UPDATE scale_sets SET github_id = ? WHERE name = ?;

-- name: SetScaleSetImage :exec
-- A new digest passed the image check: it rolls out, and the previous ones
-- stay listed so each server can keep the newest it has ready.
UPDATE scale_sets SET image_digest = ?, image_rootfs_bytes = ?, recent_digests = ?, image_metadata = ?, rejected_digest = '{}' WHERE name = ?;

-- name: SetScaleSetImageMetadata :exec
UPDATE scale_sets SET image_metadata = ? WHERE name = ? AND image_digest = ?;

-- name: SetScaleSetRejectedDigest :exec
UPDATE scale_sets SET rejected_digest = ? WHERE name = ?;

-- name: SetScaleSetPaused :execrows
UPDATE scale_sets SET paused = ? WHERE name = ?;

-- name: SetScaleSetStatus :exec
UPDATE scale_sets SET status = ? WHERE name = ?;

-- name: MarkScaleSetRemoved :execrows
-- Left the config: it drains, and its row stays until it has.
UPDATE scale_sets SET removed_at = CAST(sqlc.arg(now) AS INTEGER) WHERE name = sqlc.arg(name) AND removed_at IS NULL;

-- name: DeleteScaleSet :execrows
-- Only a removed scale set's row goes, once it's drained or forgotten.
DELETE FROM scale_sets WHERE name = ? AND removed_at IS NOT NULL;
