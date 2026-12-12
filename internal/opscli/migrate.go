package opscli

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"
)

// MigrateAction enumerates the explicit schema migration subcommands.
type MigrateAction string

const (
	MigrateUp      MigrateAction = "up"
	MigrateStatus  MigrateAction = "status"
	MigrateDownOne MigrateAction = "down-one"
)

// ParseMigrateAction strictly validates the single subcommand passed to
// `controlhub migrate <action>`. Empty, extra, or misspelled arguments fail
// closed.
func ParseMigrateAction(args []string) (MigrateAction, error) {
	if len(args) != 1 {
		return "", errors.New("usage: controlhub migrate <up|status|down-one>")
	}
	switch MigrateAction(args[0]) {
	case MigrateUp, MigrateStatus, MigrateDownOne:
		return MigrateAction(args[0]), nil
	default:
		return "", fmt.Errorf("unknown migrate action %q (expected up, status, or down-one)", args[0])
	}
}

// NormalizeMySQLDSNForMigrations parses DATABASE_DSN without echoing raw DSN
// secrets on error and ensures ParseTime=true so goose_db_version timestamps
// scan cleanly with go-sql-driver/mysql.
func NormalizeMySQLDSNForMigrations(rawDSN string) (string, error) {
	trimmed := strings.TrimSpace(rawDSN)
	if trimmed == "" {
		return "", errors.New("DATABASE_DSN is not set (set it in .env or export it)")
	}
	cfg, err := gomysql.ParseDSN(trimmed)
	if err != nil {
		return "", errors.New("DATABASE_DSN is not a valid MySQL DSN")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	if strings.TrimSpace(cfg.Params["time_zone"]) == "" {
		cfg.Params["time_zone"] = "'+00:00'"
	}
	return cfg.FormatDSN(), nil
}

// RunMigrate executes one explicit goose migration action against db using an
// isolated goose.Provider (never mutating package-global goose state).
func RunMigrate(ctx context.Context, db *sql.DB, fsys fs.FS, action MigrateAction, out io.Writer) error {
	provider, err := goose.NewProvider(goose.DialectMySQL, db, fsys)
	if err != nil {
		return fmt.Errorf("initialize migration provider: %w", err)
	}
	switch action {
	case MigrateUp:
		results, err := provider.Up(ctx)
		if err != nil {
			return fmt.Errorf("migrate up: %w", err)
		}
		if len(results) == 0 {
			fmt.Fprintln(out, "migrate up: database is already up to date")
			return nil
		}
		for _, r := range results {
			fmt.Fprintf(out, "OK   %s (%s)\n", r.Source.Path, r.Duration.Round(time.Millisecond))
		}
		fmt.Fprintf(out, "migrate up: applied %d migration(s)\n", len(results))
		return nil

	case MigrateStatus:
		statuses, err := provider.Status(ctx)
		if err != nil {
			return fmt.Errorf("migrate status: %w", err)
		}
		slices.SortFunc(statuses, func(a, b *goose.MigrationStatus) int {
			return cmp.Compare(a.Source.Version, b.Source.Version)
		})
		fmt.Fprintln(out, "Applied At                  Migration")
		fmt.Fprintln(out, "=======================================")
		for _, s := range statuses {
			appliedAt := "Pending"
			if s.State == goose.StateApplied {
				appliedAt = s.AppliedAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(out, "%-27s %s\n", appliedAt, s.Source.Path)
		}
		return nil

	case MigrateDownOne:
		res, err := provider.Down(ctx)
		if err != nil {
			return fmt.Errorf("migrate down-one: %w", err)
		}
		if res == nil {
			fmt.Fprintln(out, "migrate down-one: no applied migrations to roll back")
			return nil
		}
		fmt.Fprintf(out, "OK   rolled back %s (%s)\n", res.Source.Path, res.Duration.Round(time.Millisecond))
		return nil

	default:
		return fmt.Errorf("unsupported migrate action %q", action)
	}
}
