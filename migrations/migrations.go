// Package migrations embeds the SQL migrations into the binary, so the
// static image needs no migration files next to it. internal/db applies them
// at startup.
//
// Files are named NNNN_name.sql (for example 0001_initial_schema.sql) and are
// applied in number order, each in its own transaction. A migration that has
// shipped is never edited: a change is a new file.
package migrations

import "embed"

// Files holds every file in this directory. The pattern is "*" and not
// "*.sql" because go:embed fails to compile when a pattern matches nothing,
// and the first SQL file only arrives with the data model (issue #3). The
// runner reads the .sql files and ignores the rest.
//
//go:embed *
var Files embed.FS
