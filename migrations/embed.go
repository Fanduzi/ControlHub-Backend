// Package migrations embeds ControlHub's canonical goose SQL migration files
// for explicit operator-invoked schema management (`controlhub migrate`).
package migrations

import "embed"

// FS holds all goose SQL migration files in this directory.
//
//go:embed *.sql
var FS embed.FS
