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

// HasProcessPrivilege reports whether SHOW GRANTS lines include global PROCESS
// (or ALL PRIVILEGES) required for instance-wide information_schema.PROCESSLIST
// visibility across all accounts.
func HasProcessPrivilege(grantLines []string) bool {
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
		if !isGlobalGrantScope(scopePart) {
			continue
		}
		for _, rawToken := range strings.Split(privPart, ",") {
			priv := normalizePrivilegeToken(rawToken)
			if priv == "PROCESS" || priv == "ALL PRIVILEGES" || priv == "ALL" {
				return true
			}
		}
	}
	return false
}

// ProbeMySQLCapabilities performs read-only grant inspection and per-panel
// capability probing against a live MySQL/Percona/MariaDB connection.
func ProbeMySQLCapabilities(ctx context.Context, db *sql.DB, info ServerInfo, credKind string) (ProbeResult, error) {
	caps := model.UnknownDBDiagCapabilities()
	var warnings []string
	overprivileged := false

	// Inspect CURRENT_USER() + SHOW GRANTS (read-only).
	var currentUser sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT CURRENT_USER()`).Scan(&currentUser); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return ProbeResult{}, err
		}
	}

	grantLines, gErr := fetchMySQLGrants(ctx, db)
	if gErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(gErr)) {
		return ProbeResult{}, gErr
	}
	hasProcess := false
	if gErr == nil {
		overprivileged, warnings = AnalyzeMySQLGrants(grantLines, credKind)
		hasProcess = HasProcessPrivilege(grantLines)
	} else {
		warnings = append(warnings, "unable to inspect SHOW GRANTS")
	}

	// 1. sessions panel (never selects PROCESSLIST.INFO; requires verified PROCESS visibility)
	if gErr != nil {
		if isMySQLAccessDenied(gErr) {
			caps.Sessions = model.DBDiagCapDenied
		} else {
			caps.Sessions = model.DBDiagCapUnknown
		}
	} else if !hasProcess {
		caps.Sessions = model.DBDiagCapDenied
		warnings = append(warnings, "missing global PROCESS privilege; session list would be limited to collector account")
	} else {
		sc, sErr := probeSingleQueryCapability(ctx, db, `SELECT ID FROM information_schema.PROCESSLIST LIMIT 1`)
		if sErr != nil {
			return ProbeResult{}, sErr
		}
		caps.Sessions = sc
	}

	// 2. locks panel — probe ALL table dependencies of the actual overview projection.
	if info.SupportsDataLocks() {
		psEnabled, psErr := isPerformanceSchemaEnabled(ctx, db)
		if psErr != nil {
			return ProbeResult{}, psErr
		}
		if !psEnabled {
			caps.Locks = model.DBDiagCapDisabled
		} else {
			dlCap, err := probeSingleQueryCapability(ctx, db, `SELECT ENGINE_LOCK_ID FROM performance_schema.data_locks LIMIT 1`)
			if err != nil {
				return ProbeResult{}, err
			}
			dlwCap, err := probeSingleQueryCapability(ctx, db, `SELECT REQUESTING_ENGINE_LOCK_ID FROM performance_schema.data_lock_waits LIMIT 1`)
			if err != nil {
				return ProbeResult{}, err
			}
			thCap, err := probeSingleQueryCapability(ctx, db, `SELECT THREAD_ID FROM performance_schema.threads LIMIT 1`)
			if err != nil {
				return ProbeResult{}, err
			}
			trxCap, err := probeSingleQueryCapability(ctx, db, `SELECT trx_id FROM information_schema.INNODB_TRX LIMIT 1`)
			if err != nil {
				return ProbeResult{}, err
			}
			caps.Locks = combineAllCapabilities(dlCap, dlwCap, thCap, trxCap)
		}
	} else if info.Flavor == model.DBDiagFlavorTiDB {
		caps.Locks = model.DBDiagCapUnsupported
	} else {
		trxCap, err := probeSingleQueryCapability(ctx, db, `SELECT trx_id FROM information_schema.INNODB_TRX LIMIT 1`)
		if err != nil {
			return ProbeResult{}, err
		}
		lockCap, err := probeSingleQueryCapability(ctx, db, `SELECT lock_id FROM information_schema.INNODB_LOCKS LIMIT 1`)
		if err != nil {
			return ProbeResult{}, err
		}
		waitCap, err := probeSingleQueryCapability(ctx, db, `SELECT requesting_trx_id FROM information_schema.INNODB_LOCK_WAITS LIMIT 1`)
		if err != nil {
			return ProbeResult{}, err
		}
		caps.Locks = combineAllCapabilities(trxCap, lockCap, waitCap)
	}

	// 3. replication & 6. galera panels
	if info.Flavor == model.DBDiagFlavorTiDB {
		caps.Replication = model.DBDiagCapUnsupported
		caps.Galera = model.DBDiagCapUnsupported
	} else {
		rep, galeraCap, repErr := CollectMySQLReplication(ctx, db, info)
		if repErr != nil {
			return ProbeResult{}, repErr
		}
		caps.Replication = rep.Status
		caps.Galera = galeraCap
	}

	// 4. deadlocks panel
	if info.Flavor == model.DBDiagFlavorTiDB {
		caps.Deadlocks = model.DBDiagCapUnsupported
	} else {
		dl, dlErr := CollectMySQLDeadlocks(ctx, db, info)
		if dlErr != nil {
			return ProbeResult{}, dlErr
		}
		caps.Deadlocks = dl.Status
	}

	// 5. slowDigests panel
	if info.Flavor == model.DBDiagFlavorTiDB {
		caps.SlowDigests = model.DBDiagCapUnsupported
	} else {
		psEnabled, psErr := isPerformanceSchemaEnabled(ctx, db)
		if psErr != nil {
			return ProbeResult{}, psErr
		}
		if !psEnabled {
			caps.SlowDigests = model.DBDiagCapDisabled
		} else {
			sdCap, err := probeSingleQueryCapability(ctx, db, `SELECT DIGEST FROM performance_schema.events_statements_summary_by_digest LIMIT 1`)
			if err != nil {
				return ProbeResult{}, err
			}
			caps.SlowDigests = sdCap
		}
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

// enforceMySQLProductionLeastPrivilege verifies SHOW GRANTS on live
// production MySQL/TiDB diagnostic connections and fails closed on
// overprivileged or unverifiable grants, matching PGCollector.
// Returns the fetched grant lines so callers (e.g. CollectOverview) can reuse
// them without issuing a second SHOW GRANTS round-trip.
func enforceMySQLProductionLeastPrivilege(
	ctx context.Context,
	db *sql.DB,
	policy DSNPolicy,
) ([]string, error) {
	if !policy.IsProduction {
		return nil, nil
	}
	grantLines, err := fetchMySQLGrants(ctx, db)
	if ctx.Err() != nil || (err != nil && isMySQLTransportOrTimeoutError(err)) {
		return nil, ErrTargetUnreachable
	}
	if err != nil || len(grantLines) == 0 {
		return nil, ErrCredentialOverprivileged
	}
	overprivileged, _ := AnalyzeMySQLGrants(grantLines, model.DBDiagCredKindDiagnosticRO)
	if overprivileged {
		return nil, ErrCredentialOverprivileged
	}
	return grantLines, nil
}

func isPerformanceSchemaEnabled(ctx context.Context, db *sql.DB) (bool, error) {
	var raw sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT @@performance_schema`).Scan(&raw); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return false, err
		}
		// Fail open to direct probe when @@performance_schema variable is absent.
		return true, nil
	}
	v := strings.ToLower(strings.TrimSpace(raw.String))
	return v != "0" && v != "off" && v != "false", nil
}

func probeSingleQueryCapability(ctx context.Context, db *sql.DB, query string) (string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return model.DBDiagCapUnknown, err
		}
		if isMySQLAccessDenied(err) {
			return model.DBDiagCapDenied, nil
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			return model.DBDiagCapUnsupported, nil
		}
		return model.DBDiagCapUnknown, nil
	}
	defer rows.Close()
	for rows.Next() {
		// Drain the at-most-1 row so rows.Err() surfaces any stream error.
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return model.DBDiagCapUnknown, err
		}
		if isMySQLAccessDenied(err) {
			return model.DBDiagCapDenied, nil
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			return model.DBDiagCapUnsupported, nil
		}
		return model.DBDiagCapUnknown, nil
	}
	return model.DBDiagCapAvailable, nil
}

func combineAllCapabilities(caps ...string) string {
	if len(caps) == 0 {
		return model.DBDiagCapUnknown
	}
	cur := caps[0]
	for _, next := range caps[1:] {
		cur = combineCapabilities(cur, next)
	}
	return cur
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
