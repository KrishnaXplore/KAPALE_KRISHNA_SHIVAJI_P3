// Package migrations embeds the ordered SQL migrations that
// internal/postgres.Migrate applies (NNNN_name.sql, applied in name order).
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
