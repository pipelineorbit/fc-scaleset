-- name: InsertSession :exec
INSERT INTO ui_sessions (id_hash, password_hash_id, created_at, expires_at, last_used_at) VALUES (?, ?, ?, ?, ?);

-- name: GetSession :one
-- A session that hasn't expired, made with the current password.
SELECT * FROM ui_sessions
WHERE id_hash = sqlc.arg(id_hash) AND expires_at > sqlc.arg(now) AND password_hash_id = sqlc.arg(password_hash_id);

-- name: TouchSession :exec
UPDATE ui_sessions SET last_used_at = sqlc.arg(last_used_at)
WHERE id_hash = sqlc.arg(id_hash) AND last_used_at < sqlc.arg(last_used_at);

-- name: DeleteSession :exec
DELETE FROM ui_sessions WHERE id_hash = ?;

-- name: DeleteSessions :exec
-- A new password, or a restore, ends every session.
DELETE FROM ui_sessions;

-- name: DeleteExpiredSessions :execrows
DELETE FROM ui_sessions WHERE expires_at <= ?;

-- name: DeleteIdleSessions :exec
DELETE FROM ui_sessions WHERE last_used_at <= ?;

-- name: DeleteOtherPasswordSessions :exec
DELETE FROM ui_sessions WHERE password_hash_id <> ?;
