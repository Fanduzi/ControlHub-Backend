package dbdiag

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

var dangerousDiagnosticROPrivileges = map[string]struct{}{
	"ALL PRIVILEGES":           {},
	"ALL":                      {},
	"SUPER":                    {},
	"INSERT":                   {},
	"UPDATE":                   {},
	"DELETE":                   {},
	"DROP":                     {},
	"ALTER":                    {},
	"ALTER ROUTINE":            {},
	"CREATE":                   {},
	"CREATE USER":              {},
	"CREATE VIEW":              {},
	"CREATE ROUTINE":           {},
	"CREATE TABLESPACE":        {},
	"CREATE TEMPORARY TABLES":  {},
	"FILE":                     {},
	"SHUTDOWN":                 {},
	"RELOAD":                   {},
	"LOCK TABLES":              {},
	"REFERENCES":               {},
	"INDEX":                    {},
	"TRIGGER":                  {},
	"EVENT":                    {},
	"EXECUTE":                  {},
	"SYSTEM_USER":              {},
	"ROLE_ADMIN":               {},
	"SESSION_VARIABLES_ADMIN":  {},
	"CONNECTION_ADMIN":         {},
	"CONNECTION ADMIN":         {},
	"BINLOG_ADMIN":             {},
	"REPLICATION_SLAVE_ADMIN":  {},
	"SERVICE_CONNECTION_ADMIN": {},
	"GRANT OPTION":             {},
}

var dangerousRemediationPrivileges = map[string]struct{}{
	"ALL PRIVILEGES":    {},
	"ALL":               {},
	"INSERT":            {},
	"UPDATE":            {},
	"DELETE":            {},
	"DROP":              {},
	"ALTER":             {},
	"CREATE":            {},
	"CREATE USER":       {},
	"FILE":              {},
	"SHUTDOWN":          {},
	"GRANT OPTION":      {},
	"CREATE TABLESPACE": {},
}

// AnalyzeMySQLGrants inspects SHOW GRANTS output lines (compatible with MySQL
// 5.7, 8.0, 8.4 expanded global grants, and MariaDB) to flag overprivileged
// credentials without echoing any raw passwords or host secrets.
func AnalyzeMySQLGrants(grantLines []string, credKind string) (bool, []string) {
	dangerSet := dangerousDiagnosticROPrivileges
	if credKind == model.DBDiagCredKindRemediationKill {
		dangerSet = dangerousRemediationPrivileges
	}

	var warnings []string
	seenWarn := make(map[string]struct{})
	addWarn := func(msg string) {
		if _, dup := seenWarn[msg]; dup {
			return
		}
		seenWarn[msg] = struct{}{}
		warnings = append(warnings, msg)
	}

	overprivileged := false
	for _, raw := range grantLines {
		line := strings.TrimSpace(raw)
		upper := strings.ToUpper(line)
		if !strings.HasPrefix(upper, "GRANT ") {
			continue
		}
		onIdx := strings.Index(upper, " ON ")
		if onIdx < 0 {
			continue
		}
		privPart := strings.TrimSpace(upper[len("GRANT "):onIdx])
		afterOn := upper[onIdx+len(" ON "):]
		toIdx := strings.Index(afterOn, " TO ")
		scopePart := afterOn
		if toIdx >= 0 {
			scopePart = strings.TrimSpace(afterOn[:toIdx])
		}
		hasGrantOption := strings.Contains(upper, "WITH GRANT OPTION")
		if hasGrantOption {
			overprivileged = true
			addWarn("grant includes WITH GRANT OPTION")
		}

		for _, rawToken := range strings.Split(privPart, ",") {
			priv := normalizePrivilegeToken(rawToken)
			if priv == "" || priv == "USAGE" {
				continue
			}
			if _, bad := dangerSet[priv]; bad {
				overprivileged = true
				addWarn(fmt.Sprintf("dangerous privilege %s detected on %s", priv, sanitizeGrantScope(scopePart)))
				continue
			}
			if credKind == model.DBDiagCredKindDiagnosticRO && priv == "SELECT" && isGlobalGrantScope(scopePart) {
				addWarn("global SELECT ON *.* detected; prefer narrowing SELECT to performance_schema.*")
			}
		}
	}

	if warnings == nil {
		warnings = []string{}
	}
	return overprivileged, warnings
}

// ProbeMySQLCapabilities performs read-only grant inspection and per-panel
// capability probing against a live MySQL/Percona/MariaDB connection.
func ProbeMySQLCapabilities(ctx context.Context, db *sql.DB, info ServerInfo, credKind string) (ProbeResult, error) {
	caps := model.UnknownDBDiagCapabilities()
	var warnings []string
	overprivileged := false

	// Inspect CURRENT_USER() + SHOW GRANTS (read-only).
	var currentUser sql.NullString
	_ = db.QueryRowContext(ctx, `SELECT CURRENT_USER()`).Scan(&currentUser)

	if grantLines, gErr := fetchMySQLGrants(ctx, db); gErr == nil {
		overprivileged, warnings = AnalyzeMySQLGrants(grantLines, credKind)
	} else {
		warnings = append(warnings, "unable to inspect SHOW GRANTS")
	}

	// 1. sessions panel (never selects PROCESSLIST.INFO)
	caps.Sessions = probeSingleQueryCapability(ctx, db, `SELECT ID FROM information_schema.PROCESSLIST LIMIT 1`, false)

	// 2. locks panel
	if info.SupportsDataLocks() {
		psEnabled := isPerformanceSchemaEnabled(ctx, db)
		if !psEnabled {
			caps.Locks = model.DBDiagCapDisabled
		} else {
			dlCap := probeSingleQueryCapability(ctx, db, `SELECT ENGINE_LOCK_ID FROM performance_schema.data_locks LIMIT 1`, false)
			trxCap := probeSingleQueryCapability(ctx, db, `SELECT trx_id FROM information_schema.INNODB_TRX LIMIT 1`, false)
			caps.Locks = combineCapabilities(dlCap, trxCap)
		}
	} else if info.Flavor == model.DBDiagFlavorTiDB {
		caps.Locks = model.DBDiagCapUnsupported
	} else {
		trxCap := probeSingleQueryCapability(ctx, db, `SELECT trx_id FROM information_schema.INNODB_TRX LIMIT 1`, false)
		lockCap := probeSingleQueryCapability(ctx, db, `SELECT lock_id FROM information_schema.INNODB_LOCKS LIMIT 1`, false)
		caps.Locks = combineCapabilities(trxCap, lockCap)
	}

	// 3. replication panel
	if info.Flavor == model.DBDiagFlavorTiDB {
		caps.Replication = model.DBDiagCapUnsupported
	} else {
		rep := CollectMySQLReplication(ctx, db, info)
		caps.Replication = rep.Status
	}

	// 4. deadlocks panel
	if info.Flavor == model.DBDiagFlavorTiDB {
		caps.Deadlocks = model.DBDiagCapUnsupported
	} else {
		dl := CollectMySQLDeadlocks(ctx, db)
		caps.Deadlocks = dl.Status
	}

	// 5. slowDigests panel
	if info.Flavor == model.DBDiagFlavorTiDB {
		caps.SlowDigests = model.DBDiagCapUnsupported
	} else if !isPerformanceSchemaEnabled(ctx, db) {
		caps.SlowDigests = model.DBDiagCapDisabled
	} else {
		caps.SlowDigests = probeSingleQueryCapability(ctx, db, `SELECT DIGEST FROM performance_schema.events_statements_summary_by_digest LIMIT 1`, false)
	}

	// 6. galera panel
	if info.GaleraActive {
		caps.Galera = model.DBDiagCapAvailable
	} else {
		caps.Galera = model.DBDiagCapUnsupported
	}

	if warnings == nil {
		warnings = []string{}
	}
	return ProbeResult{
		Server:         info,
		Capabilities:   caps,
		Overprivileged: overprivileged,
		Warnings:       warnings,
	}, nil
}

func fetchMySQLGrants(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SHOW GRANTS`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if scanErr := rows.Scan(&line); scanErr != nil {
			return nil, scanErr
		}
		lines = append(lines, line)
	}
	return lines, rows.Err()
}

func isPerformanceSchemaEnabled(ctx context.Context, db *sql.DB) bool {
	var raw sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT @@performance_schema`).Scan(&raw); err != nil {
		// Fail open to direct probe when @@performance_schema cannot be read.
		return true
	}
	v := strings.ToLower(strings.TrimSpace(raw.String))
	return v != "0" && v != "off" && v != "false"
}

func probeSingleQueryCapability(ctx context.Context, db *sql.DB, query string, treatMissingAsUnsupported bool) string {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		if isMySQLAccessDenied(err) {
			return model.DBDiagCapDenied
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			if treatMissingAsUnsupported {
				return model.DBDiagCapUnsupported
			}
			return model.DBDiagCapUnsupported
		}
		return model.DBDiagCapUnknown
	}
	defer rows.Close()
	for rows.Next() {
		// Drain at most 1 row cleanly without touching values.
		break
	}
	return model.DBDiagCapAvailable
}

func combineCapabilities(a, b string) string {
	if a == model.DBDiagCapDenied || b == model.DBDiagCapDenied {
		return model.DBDiagCapDenied
	}
	if a == model.DBDiagCapDisabled || b == model.DBDiagCapDisabled {
		return model.DBDiagCapDisabled
	}
	if a == model.DBDiagCapUnsupported || b == model.DBDiagCapUnsupported {
		return model.DBDiagCapUnsupported
	}
	if a == model.DBDiagCapAvailable && b == model.DBDiagCapAvailable {
		return model.DBDiagCapAvailable
	}
	return model.DBDiagCapUnknown
}

func normalizePrivilegeToken(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	// Strip column-level parenthetical lists such as SELECT (id).
	joined := strings.Join(fields, " ")
	if idx := strings.IndexByte(joined, '('); idx >= 0 {
		joined = strings.TrimSpace(joined[:idx])
	}
	return joined
}

func isGlobalGrantScope(scope string) bool {
	clean := strings.ReplaceAll(strings.TrimSpace(scope), "`", "")
	return clean == "*.*"
}

func sanitizeGrantScope(scope string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(scope), "`", "")
	if clean == "" {
		return "unknown"
	}
	return sanitizeBoundedText(clean, 64)
}
