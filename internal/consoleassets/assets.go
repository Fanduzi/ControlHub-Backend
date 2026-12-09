//go:build !console_embed

// Package consoleassets optionally supplies compile-time embedded static
// Console SPA assets when built with -tags console_embed.
package consoleassets

import "io/fs"

// FS returns nil unless the binary was built with -tags console_embed.
func FS() fs.FS {
	return nil
}
