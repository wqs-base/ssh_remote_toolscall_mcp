// Package migrations embeds the SQL migration files for the local database
// and for the remote agent task database.
package migrations

import "embed"

// FS holds all migration files. Files in the root apply to the local database;
// files under remote/ apply to the remote agent task database.
//
//go:embed *.sql remote/*.sql
var FS embed.FS
