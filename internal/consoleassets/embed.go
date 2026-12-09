//go:build console_embed

// Package consoleassets supplies compile-time embedded static Console SPA
// assets when built with -tags console_embed.
package consoleassets

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embeddedDist embed.FS

// FS returns the embedded static Console SPA filesystem rooted at dist/.
func FS() fs.FS {
	sub, err := fs.Sub(embeddedDist, "dist")
	if err != nil {
		return nil
	}
	return sub
}
