-- name: GetCA :one
SELECT certificate, private_key, created_at FROM ca WHERE id = 1;

-- name: InsertCA :exec
-- Fails if there is a CA already: it's made once, and kept.
INSERT INTO ca (id, certificate, private_key, created_at) VALUES (1, ?, ?, ?);
