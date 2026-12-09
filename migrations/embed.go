// Package migrations embeds ControlHub's canonical goose SQL migration files
// for explicit operator-invoked schema management (`controlhub migrate`).
package migrations

import (
	"embed"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

// FS holds all goose SQL migration files in this directory.
//
//go:embed *.sql
var FS embed.FS

// LatestVersion parses the numeric version prefix of every embedded goose SQL
// migration and returns the highest schema version.
func LatestVersion() (int64, error) {
	entries, err := fs.ReadDir(FS, ".")
	if err != nil {
		return 0, fmt.Errorf("read embedded migrations: %w", err)
	}
	var latest int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok || prefix == "" {
			continue
		}
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse migration version %q: %w", entry.Name(), err)
		}
		if v > latest {
			latest = v
		}
	}
	if latest == 0 {
		return 0, fmt.Errorf("no embedded SQL migrations found")
	}
	return latest, nil
}
