package dbdiag

import (
	"context"
	"database/sql"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// DetectTiDBGlobalKill checks whether @@global.tidb_enable_global_kill is enabled
// (default true in TiDB v6.1+, required for safe cross-node KILL TIDB).
func DetectTiDBGlobalKill(ctx context.Context, db *sql.DB) (*bool, error) {
	var raw sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT @@global.tidb_enable_global_kill`).Scan(&raw); err == nil {
		v := parseMySQLBoolString(raw.String)
		return &v, nil
	} else if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
		return nil, err
	}

	var name, val sql.NullString
	if err := db.QueryRowContext(ctx, `SHOW VARIABLES LIKE 'tidb_enable_global_kill'`).Scan(&name, &val); err == nil {
		v := parseMySQLBoolString(val.String)
		return &v, nil
	} else if err != sql.ErrNoRows && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(err)) {
		return nil, err
	}
	return nil, nil
}

func parseMySQLBoolString(s string) bool {
	v := strings.ToLower(strings.TrimSpace(s))
	return v == "1" || v == "on" || v == "true"
}

// ProbeTiDBCapabilities inspects least-privilege grants (never requiring SUPER
// for diagnostic_ro!) and independently probes CLUSTER_PROCESSLIST,
// DATA_LOCK_WAITS, CLUSTER_TIDB_TRX, CLUSTER_DEADLOCKS,
// CLUSTER_STATEMENTS_SUMMARY / STATEMENTS_SUMMARY, and optional read-only
// DDL_JOBS.
func ProbeTiDBCapabilities(ctx context.Context, db *sql.DB, info ServerInfo, credKind string) (ProbeResult, error) {
	caps := model.UnknownDBDiagCapabilities()
	caps.Galera = model.DBDiagCapUnsupported
	caps.Replication = model.DBDiagCapUnsupported
	caps.DDLJobs = model.DBDiagCapUnknown

	globalKill, gkErr := DetectTiDBGlobalKill(ctx, db)
	if gkErr != nil {
		return ProbeResult{}, gkErr
	}
	info.GlobalKill = globalKill
	caps.GlobalKill = globalKill

	var warnings []string
	overprivileged := false

	grantLines, gErr := fetchMySQLGrants(ctx, db)
	if gErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(gErr)) {
		return ProbeResult{}, gErr
	}
	hasProcess := false
	if gErr == nil {
		overprivileged, warnings = AnalyzeMySQLGrants(grantLines, credKind)
		hasProcess = HasProcessPrivilege(grantLines)
	} else {
		warnings = append(warnings, "unable to inspect SHOW GRANTS on TiDB")
	}

	// 1. Sessions: CLUSTER_PROCESSLIST (never selects INFO).
	if gErr != nil {
		if isMySQLAccessDenied(gErr) {
			caps.Sessions = model.DBDiagCapDenied
		}
	} else if !hasProcess {
		caps.Sessions = model.DBDiagCapDenied
		warnings = append(warnings, "missing global PROCESS privilege; TiDB cluster processlist requires PROCESS")
	} else {
		sc, err := probeSingleQueryCapability(ctx, db, `SELECT ID FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST LIMIT 1`)
		if err != nil {
			return ProbeResult{}, err
		}
		if sc == model.DBDiagCapUnsupported {
			sc, err = probeSingleQueryCapability(ctx, db, `SELECT ID FROM INFORMATION_SCHEMA.PROCESSLIST LIMIT 1`)
			if err != nil {
				return ProbeResult{}, err
			}
		}
		caps.Sessions = sc
	}

	// 2. Locks: DATA_LOCK_WAITS + CLUSTER_TIDB_TRX (never KEY/KEY_INFO/ALL_SQL_DIGESTS).
	dlwCap, err := probeSingleQueryCapability(ctx, db, `SELECT TRX_ID FROM INFORMATION_SCHEMA.DATA_LOCK_WAITS LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	trxCap, err := probeSingleQueryCapability(ctx, db, `SELECT ID FROM INFORMATION_SCHEMA.CLUSTER_TIDB_TRX LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	caps.Locks = combineCapabilities(dlwCap, trxCap)

	// 3. Deadlocks: CLUSTER_DEADLOCKS (never KEY_INFO).
	dlCap, err := probeSingleQueryCapability(ctx, db, `SELECT DEADLOCK_ID FROM INFORMATION_SCHEMA.CLUSTER_DEADLOCKS LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	caps.Deadlocks = dlCap

	// 4. Slow digests: CLUSTER_STATEMENTS_SUMMARY (fallback STATEMENTS_SUMMARY).
	sdCap, err := probeSingleQueryCapability(ctx, db, `SELECT DIGEST FROM INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	if sdCap == model.DBDiagCapUnsupported {
		sdCap, err = probeSingleQueryCapability(ctx, db, `SELECT DIGEST FROM INFORMATION_SCHEMA.STATEMENTS_SUMMARY LIMIT 1`)
		if err != nil {
			return ProbeResult{}, err
		}
		if sdCap == model.DBDiagCapAvailable {
			warnings = append(warnings, "CLUSTER_STATEMENTS_SUMMARY unsupported; falling back to single-node STATEMENTS_SUMMARY")
		}
	}
	caps.SlowDigests = sdCap

	// 5. Optional read-only DDL_JOBS (never requires SUPER, never selects QUERY).
	ddlCap, err := probeSingleQueryCapability(ctx, db, `SELECT JOB_ID FROM INFORMATION_SCHEMA.DDL_JOBS LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	caps.DDLJobs = ddlCap

	if globalKill != nil && !*globalKill {
		warnings = append(warnings, "tidb_enable_global_kill is OFF; cross-node TiDB kill actions will fail closed")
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
