-- name: InsertJoinToken :exec
INSERT INTO join_tokens (id, secret_hash, labels, dedicated, uses_left, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetJoinTokenByHash :one
SELECT * FROM join_tokens WHERE secret_hash = ?;

-- name: ListJoinTokens :many
SELECT * FROM join_tokens ORDER BY created_at, id;

-- name: UseJoinToken :execrows
-- Takes one use of a token that hasn't expired. Zero rows: it's used up,
-- expired or gone.
UPDATE join_tokens SET uses_left = uses_left - 1
WHERE id = sqlc.arg(id) AND uses_left > 0 AND expires_at > sqlc.arg(now);

-- name: DeleteJoinToken :execrows
DELETE FROM join_tokens WHERE id = ?;

-- name: DeleteJoinTokens :exec
-- After a restore: tokens made before the backup can't be trusted.
DELETE FROM join_tokens;

-- name: DeleteExpiredJoinTokens :execrows
DELETE FROM join_tokens WHERE expires_at <= ?;
