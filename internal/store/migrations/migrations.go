// Package migrations holds the controller database's goose migrations, which
// are also sqlc's schema.
package migrations

import "embed"

// FS holds every migration.
//
//go:embed *.sql
var FS embed.FS
