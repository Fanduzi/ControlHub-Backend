package dbdiag

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

const defaultTiDBStatusPort = 10080

type sqlQueryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// TiDBConfigInfo holds non-sensitive runtime settings parsed from TiDB's
// read-only @@tidb_config JSON system variable (no SUPER required).
type TiDBConfigInfo struct {
	GlobalKill           *bool
	LocalInstance        string
	StatusPort           int
	EnhancedSecurityMode bool
}

// InspectTiDBConfig reads SELECT @@tidb_config (supported in TiDB v7.5 LTS and
// v8.5+ without SUPER) and extracts enable-global-kill and the local node's
// CLUSTER_PROCESSLIST.INSTANCE identity (<advertise-address>:<status-port>,
// defaulting status-port to 10080 per TiDB pkg/config/config.go, or leaving
// LocalInstance empty under Enhanced Security Mode so opaque server IDs are
// resolved from CLUSTER_PROCESSLIST).
func InspectTiDBConfig(ctx context.Context, q sqlQueryRower) (TiDBConfigInfo, error) {
	var raw sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT @@tidb_config`).Scan(&raw); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return TiDBConfigInfo{}, err
		}
		return TiDBConfigInfo{}, nil
	}
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return TiDBConfigInfo{}, nil
	}
	var parsed struct {
		EnableGlobalKill *bool  `json:"enable-global-kill"`
		AdvertiseAddress string `json:"advertise-address"`
		Host             string `json:"host"`
		Port             int    `json:"port"`
		Status           struct {
			StatusHost string `json:"status-host"`
			StatusPort int    `json:"status-port"`
		} `json:"status"`
		Security struct {
			EnableSEM bool `json:"enable-sem"`
		} `json:"security"`
	}
	if err := json.Unmarshal([]byte(raw.String), &parsed); err != nil {
		return TiDBConfigInfo{}, nil
	}
	statusPort := parsed.Status.StatusPort
	if statusPort == 0 {
		statusPort = defaultTiDBStatusPort
	}
	info := TiDBConfigInfo{
		GlobalKill:           parsed.EnableGlobalKill,
		StatusPort:           statusPort,
		EnhancedSecurityMode: parsed.Security.EnableSEM,
	}
	if parsed.Security.EnableSEM {
		// Under Enhanced Security Mode, TiDB replaces IP:StatusPort with an
		// opaque server ID in CLUSTER_PROCESSLIST.INSTANCE; resolve via live
		// session lookup instead of synthesizing IP:StatusPort.
		return info, nil
	}
	addr := strings.TrimSpace(parsed.AdvertiseAddress)
	if addr == "" || addr == "0.0.0.0" || addr == "::" {
		host := strings.TrimSpace(parsed.Host)
		if host != "" && host != "0.0.0.0" && host != "::" {
			addr = host
		}
	}
	if addr != "" && statusPort > 0 && statusPort <= 65535 {
		addr = strings.TrimPrefix(strings.TrimSuffix(addr, "]"), "[")
		info.LocalInstance = net.JoinHostPort(addr, strconv.Itoa(statusPort))
	}
	return info, nil
}

// DetectTiDBGlobalKill checks enable-global-kill from TiDB's read-only
// @@tidb_config JSON system variable (default true in TiDB v6.1+, required for
// safe cross-node KILL TIDB).
func DetectTiDBGlobalKill(ctx context.Context, q sqlQueryRower) (*bool, error) {
	info, err := InspectTiDBConfig(ctx, q)
	if err != nil {
		return nil, err
	}
	return info.GlobalKill, nil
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
		warnings = append(warnings, "TiDB enable-global-kill is false in @@tidb_config; cross-node TiDB kill actions will fail closed")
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
