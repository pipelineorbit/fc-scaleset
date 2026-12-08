-- name: NextRevision :one
-- Takes the next revision. The first statement of every transaction that
-- changes what agents see.
UPDATE counters SET value = value + 1 WHERE name = 'revision' RETURNING value;

-- name: CurrentRevision :one
SELECT value FROM counters WHERE name = 'revision';
