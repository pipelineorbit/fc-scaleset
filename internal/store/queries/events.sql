-- name: InsertEvent :exec
INSERT INTO events (id, at, severity, kind, object, reason, message) VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: ListEvents :many
-- Newest first, a page at a time, before an event ID (a ULID, so it sorts by
-- time); an empty object means every one.
SELECT * FROM events
WHERE id < sqlc.arg(before) AND (CAST(sqlc.arg(object) AS TEXT) = '' OR object = sqlc.arg(object))
ORDER BY id DESC LIMIT sqlc.arg(page_size);

-- name: DeleteEvents :execrows
DELETE FROM events WHERE id IN (SELECT e.id FROM events e WHERE e.at < sqlc.arg(before) LIMIT sqlc.arg(batch));
