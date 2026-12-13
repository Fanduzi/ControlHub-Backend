package dbdiag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// ExecuteTiDBRemediation opens a dedicated direct connection using the
// remediation_kill credential, pins a single *sql.Conn across all checks and
// dispatch, reads enable-global-kill from @@tidb_config (no SUPER required),
// verifies live (INSTANCE, ID) session identity (using local PROCESSLIST and
// refusing ambiguous/cross-node matches when Global Kill is OFF or unknown),
// executes integer-validated KILL TIDB [QUERY] <uint64>, and immediately reads
// SHOW WARNINGS on the same connection before reporting delivery.
func ExecuteTiDBRemediation(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	in RemediationInput,
) (RemediationOutcome, error) {
	db, err := openHardenedTiDB(ctx, rawDSN, policy, &pin)
	if err != nil {
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_diag_unreachable",
			OutcomeSummary: "target TiDB cluster unreachable before remediation dispatch",
		}, err
	}
	defer func() { _ = db.Close() }()
	return executeTiDBRemediationOnDB(ctx, db, in)
}

func executeTiDBRemediationOnDB(ctx context.Context, db *sql.DB, in RemediationInput) (RemediationOutcome, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_diag_unreachable",
			OutcomeSummary: "target TiDB connection unavailable before remediation verification",
		}, ErrTargetUnreachable
	}
	defer func() { _ = conn.Close() }()
	return executeTiDBRemediationOnConn(ctx, conn, in)
}

func executeTiDBRemediationOnConn(ctx context.Context, conn *sql.Conn, in RemediationInput) (RemediationOutcome, error) {
	sessionID, err := strconv.ParseUint(strings.TrimSpace(in.TargetSessionRef), 10, 64)
	if err != nil || sessionID == 0 {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "invalid TiDB 64-bit unsigned session identifier",
		}, nil
	}

	cfgInfo, gkErr := InspectTiDBConfig(ctx, conn)
	if gkErr != nil {
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_diag_unreachable",
			OutcomeSummary: "connection lost while reading @@tidb_config",
		}, ErrTargetUnreachable
	}
	globalKill := cfgInfo.GlobalKill != nil && *cfgInfo.GlobalKill

	var selfID uint64
	if err := conn.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&selfID); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_diag_unreachable",
				OutcomeSummary: "connection lost before TiDB remediation verification",
			}, ErrTargetUnreachable
		}
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "failed to read TiDB remediation connection identity",
		}, nil
	}

	targetInst := strings.TrimSpace(in.Fingerprint.Instance)
	var (
		liveUser, liveCmd, liveInst, liveTxnStart string
	)

	if globalKill {
		if sessionID == selfID {
			return RemediationOutcome{
				Status:         model.DBRemStatusRejectedStale,
				OutcomeCode:    "db_session_changed",
				OutcomeSummary: "refused to target the remediation connection itself",
			}, nil
		}
		if targetInst == "" {
			return RemediationOutcome{
				Status:         model.DBRemStatusRejectedStale,
				OutcomeCode:    "db_session_changed",
				OutcomeSummary: "observation handle lacks TiDB instance identity; refused ambiguous KILL TIDB",
			}, nil
		}
		rows, qErr := conn.QueryContext(ctx, `
			SELECT COALESCE(USER, ''), COALESCE(COMMAND, ''),
			       COALESCE(INSTANCE, ''), COALESCE(TXNSTART, '')
			FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
			WHERE ID = ? AND INSTANCE = ?
			LIMIT 2
		`, sessionID, targetInst)
		if qErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(qErr) {
				return RemediationOutcome{
					Status:         model.DBRemStatusFailed,
					OutcomeCode:    "db_diag_unreachable",
					OutcomeSummary: "connection lost while verifying TiDB CLUSTER_PROCESSLIST",
				}, ErrTargetUnreachable
			}
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_remediation_failed",
				OutcomeSummary: "failed to verify target session in TiDB CLUSTER_PROCESSLIST",
			}, nil
		}
		type clusterRow struct{ user, cmd, inst, txn string }
		var matched []clusterRow
		for rows.Next() {
			var cr clusterRow
			if sErr := rows.Scan(&cr.user, &cr.cmd, &cr.inst, &cr.txn); sErr != nil {
				_ = rows.Close()
				return RemediationOutcome{
					Status:         model.DBRemStatusFailed,
					OutcomeCode:    "db_remediation_failed",
					OutcomeSummary: "failed to scan TiDB CLUSTER_PROCESSLIST row",
				}, nil
			}
			matched = append(matched, cr)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rowsErr) {
				return RemediationOutcome{
					Status:         model.DBRemStatusFailed,
					OutcomeCode:    "db_diag_unreachable",
					OutcomeSummary: "connection lost while scanning TiDB CLUSTER_PROCESSLIST",
				}, ErrTargetUnreachable
			}
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_remediation_failed",
				OutcomeSummary: "failed reading TiDB CLUSTER_PROCESSLIST verification rows",
			}, nil
		}
		if len(matched) == 0 {
			return RemediationOutcome{
				Status:         model.DBRemStatusNotFound,
				OutcomeCode:    "db_remediation_not_found",
				OutcomeSummary: "target TiDB session already ended before remediation dispatch",
			}, nil
		}
		if len(matched) > 1 {
			return RemediationOutcome{
				Status:         model.DBRemStatusRejectedStale,
				OutcomeCode:    "db_session_changed",
				OutcomeSummary: "ambiguous TiDB session identity match across cluster",
			}, nil
		}
		liveUser, liveCmd, liveInst, liveTxnStart = matched[0].user, matched[0].cmd, matched[0].inst, matched[0].txn
	} else {
		// Global Kill is OFF or unknown: require strictly local node identity
		// proof and local INFORMATION_SCHEMA.PROCESSLIST verification on this
		// pinned connection; refuse ambiguous or cross-node targets fail-closed.
		if targetInst == "" {
			return RemediationOutcome{
				Status:         model.DBRemStatusRejectedStale,
				OutcomeCode:    "db_session_changed",
				OutcomeSummary: "enable-global-kill is off or unknown and observation handle lacks TiDB instance identity",
			}, nil
		}
		localInst, ambig, lErr := resolveLocalTiDBInstance(ctx, conn, cfgInfo, selfID)
		if lErr != nil {
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_diag_unreachable",
				OutcomeSummary: "connection lost while verifying local TiDB node identity",
			}, ErrTargetUnreachable
		}
		if ambig || localInst == "" || !strings.EqualFold(localInst, targetInst) {
			return RemediationOutcome{
				Status:         model.DBRemStatusRejectedStale,
				OutcomeCode:    "db_session_changed",
				OutcomeSummary: "enable-global-kill is off or unknown and remediation connection could not be verified on the originating TiDB node",
			}, nil
		}
		if sessionID == selfID {
			return RemediationOutcome{
				Status:         model.DBRemStatusRejectedStale,
				OutcomeCode:    "db_session_changed",
				OutcomeSummary: "refused to target the remediation connection itself",
			}, nil
		}
		liveInst = localInst
		qErr := conn.QueryRowContext(ctx, `
			SELECT COALESCE(USER, ''), COALESCE(COMMAND, ''), COALESCE(TXNSTART, '')
			FROM INFORMATION_SCHEMA.PROCESSLIST
			WHERE ID = ?
		`, sessionID).Scan(&liveUser, &liveCmd, &liveTxnStart)
		if qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return RemediationOutcome{
					Status:         model.DBRemStatusNotFound,
					OutcomeCode:    "db_remediation_not_found",
					OutcomeSummary: "target TiDB session already ended on local node before remediation dispatch",
				}, nil
			}
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(qErr) {
				return RemediationOutcome{
					Status:         model.DBRemStatusFailed,
					OutcomeCode:    "db_diag_unreachable",
					OutcomeSummary: "connection lost while verifying local TiDB PROCESSLIST",
				}, ErrTargetUnreachable
			}
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_remediation_failed",
				OutcomeSummary: "failed to verify target session in local TiDB PROCESSLIST",
			}, nil
		}
	}

	if !isMySQLSessionActionable(sessionID, liveUser, liveCmd) {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "refused to signal protected TiDB internal session",
		}, nil
	}
	if in.Fingerprint.DBUser != "" && !strings.EqualFold(strings.TrimSpace(liveUser), strings.TrimSpace(in.Fingerprint.DBUser)) {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "TiDB session owner changed since observation",
		}, nil
	}
	if targetInst != "" && !strings.EqualFold(strings.TrimSpace(liveInst), targetInst) {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "TiDB session instance changed since observation",
		}, nil
	}
	if in.Fingerprint.TxnStart != "" && strings.TrimSpace(liveTxnStart) != strings.TrimSpace(in.Fingerprint.TxnStart) {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "TiDB transaction start timestamp changed since observation",
		}, nil
	}
	if in.ActionKind == model.DBRemActionTiDBKillQuery && strings.EqualFold(strings.TrimSpace(liveCmd), "sleep") {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "target TiDB session is idle (Sleep); refused KILL TIDB QUERY",
		}, nil
	}

	var killSQL string
	switch in.ActionKind {
	case model.DBRemActionTiDBKillQuery:
		killSQL = fmt.Sprintf("KILL TIDB QUERY %d", sessionID)
	case model.DBRemActionTiDBKillConnection:
		killSQL = fmt.Sprintf("KILL TIDB %d", sessionID)
	default:
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "unsupported TiDB remediation action kind",
		}, nil
	}

	if _, execErr := conn.ExecContext(ctx, killSQL); execErr != nil {
		if isMySQLUnknownThreadError(execErr) {
			return RemediationOutcome{
				Status:         model.DBRemStatusNotFound,
				OutcomeCode:    "db_remediation_not_found",
				OutcomeSummary: "target TiDB session exited before KILL TIDB delivery",
			}, nil
		}
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(execErr) {
			return RemediationOutcome{
				Status:         model.DBRemStatusUnknown,
				OutcomeCode:    "db_remediation_outcome_unknown",
				OutcomeSummary: "transport or timeout error occurred after KILL TIDB dispatch; outcome unknown, do not retry automatically",
			}, nil
		}
		if isMySQLAccessDenied(execErr) || isMySQLNotOwnerError(execErr) {
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_remediation_denied",
				OutcomeSummary: "remediation credential lacks privilege to signal target TiDB session",
			}, nil
		}
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "TiDB rejected KILL TIDB statement",
		}, nil
	}

	// Immediately inspect SHOW WARNINGS on the exact same pinned *sql.Conn
	// before any other query clears TiDB's per-statement warning buffer.
	// TiDB reports remote Global Kill forwarding failures as warnings with an
	// otherwise successful SQL response.
	if warnOutcome, hasWarn := inspectTiDBKillWarnings(ctx, conn); hasWarn {
		return warnOutcome, nil
	}

	ended := false
	var postCmd string
	var postErr error
	if globalKill {
		postErr = conn.QueryRowContext(ctx, `
			SELECT COALESCE(COMMAND, '')
			FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
			WHERE ID = ? AND INSTANCE = ?
			LIMIT 1
		`, sessionID, liveInst).Scan(&postCmd)
	} else {
		postErr = conn.QueryRowContext(ctx, `
			SELECT COALESCE(COMMAND, '')
			FROM INFORMATION_SCHEMA.PROCESSLIST
			WHERE ID = ?
		`, sessionID).Scan(&postCmd)
	}
	if errors.Is(postErr, sql.ErrNoRows) {
		ended = true
	} else if postErr == nil && in.ActionKind == model.DBRemActionTiDBKillQuery && strings.EqualFold(strings.TrimSpace(postCmd), "sleep") {
		ended = true
	}
	if ended {
		return RemediationOutcome{
			Status:         model.DBRemStatusObservedEnded,
			OutcomeCode:    "observed_ended",
			OutcomeSummary: "TiDB remediation signal delivered and target session/statement observed ended",
		}, nil
	}
	return RemediationOutcome{
		Status:         model.DBRemStatusDelivered,
		OutcomeCode:    "delivered",
		OutcomeSummary: "TiDB remediation signal delivered to target session",
	}, nil
}

func resolveLocalTiDBInstance(ctx context.Context, conn *sql.Conn, cfgInfo TiDBConfigInfo, selfID uint64) (instance string, ambiguous bool, err error) {
	if inst := strings.TrimSpace(cfgInfo.LocalInstance); inst != "" {
		return inst, false, nil
	}
	rows, qErr := conn.QueryContext(ctx, `
		SELECT COALESCE(INSTANCE, '')
		FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
		WHERE ID = ?
		LIMIT 2
	`, selfID)
	if qErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(qErr) {
			return "", false, qErr
		}
		return "", true, nil
	}
	var found []string
	for rows.Next() {
		var inst string
		if sErr := rows.Scan(&inst); sErr != nil {
			_ = rows.Close()
			return "", true, nil
		}
		if trimmed := strings.TrimSpace(inst); trimmed != "" {
			found = append(found, trimmed)
		}
	}
	rErr := rows.Err()
	_ = rows.Close()
	if rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return "", false, rErr
		}
		return "", true, nil
	}
	if len(found) == 1 {
		return found[0], false, nil
	}
	if len(found) == 0 {
		return "", true, nil
	}
	// Multiple nodes share this local CONNECTION_ID() (e.g., under Enhanced
	// Security Mode opaque server IDs). Disambiguate using our exact local
	// (USER, HOST) from local INFORMATION_SCHEMA.PROCESSLIST on this pinned conn.
	var selfUser, selfHost string
	if lErr := conn.QueryRowContext(ctx, `
		SELECT COALESCE(USER, ''), COALESCE(HOST, '')
		FROM INFORMATION_SCHEMA.PROCESSLIST
		WHERE ID = ?
	`, selfID).Scan(&selfUser, &selfHost); lErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(lErr) {
			return "", false, lErr
		}
		return "", true, nil
	}
	if strings.TrimSpace(selfUser) == "" || strings.TrimSpace(selfHost) == "" {
		return "", true, nil
	}
	nRows, nErr := conn.QueryContext(ctx, `
		SELECT COALESCE(INSTANCE, '')
		FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
		WHERE ID = ? AND COALESCE(USER, '') = ? AND COALESCE(HOST, '') = ?
		LIMIT 2
	`, selfID, selfUser, selfHost)
	if nErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(nErr) {
			return "", false, nErr
		}
		return "", true, nil
	}
	var narrowed []string
	for nRows.Next() {
		var inst string
		if sErr := nRows.Scan(&inst); sErr != nil {
			_ = nRows.Close()
			return "", true, nil
		}
		if trimmed := strings.TrimSpace(inst); trimmed != "" {
			narrowed = append(narrowed, trimmed)
		}
	}
	nrErr := nRows.Err()
	_ = nRows.Close()
	if nrErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(nrErr) {
			return "", false, nrErr
		}
		return "", true, nil
	}
	if len(narrowed) != 1 {
		return "", true, nil
	}
	return narrowed[0], false, nil
}

func inspectTiDBKillWarnings(ctx context.Context, conn *sql.Conn) (RemediationOutcome, bool) {
	rows, err := conn.QueryContext(ctx, `SHOW WARNINGS`)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return RemediationOutcome{
				Status:         model.DBRemStatusUnknown,
				OutcomeCode:    "db_remediation_outcome_unknown",
				OutcomeSummary: "connection lost while verifying TiDB KILL delivery warnings; outcome unknown",
			}, true
		}
		return RemediationOutcome{
			Status:         model.DBRemStatusUnknown,
			OutcomeCode:    "db_remediation_outcome_unknown",
			OutcomeSummary: "could not verify TiDB KILL delivery warnings; outcome unknown",
		}, true
	}
	defer rows.Close()

	hasWarning := false
	hasNotFound := false
	hasDenied := false
	count := 0
	for rows.Next() && count < 16 {
		count++
		var (
			level, msg string
			code       int
		)
		if scanErr := rows.Scan(&level, &code, &msg); scanErr != nil {
			return RemediationOutcome{
				Status:         model.DBRemStatusUnknown,
				OutcomeCode:    "db_remediation_outcome_unknown",
				OutcomeSummary: "failed reading TiDB KILL delivery warnings; outcome unknown",
			}, true
		}
		lvl := strings.ToLower(strings.TrimSpace(level))
		if lvl != "warning" && lvl != "error" {
			continue
		}
		hasWarning = true
		switch code {
		case 1094:
			hasNotFound = true
		case 1095, 1227:
			hasDenied = true
		}
	}
	if rErr := rows.Err(); rErr != nil {
		return RemediationOutcome{
			Status:         model.DBRemStatusUnknown,
			OutcomeCode:    "db_remediation_outcome_unknown",
			OutcomeSummary: "failed completing TiDB KILL delivery warnings read; outcome unknown",
		}, true
	}
	if !hasWarning {
		return RemediationOutcome{}, false
	}
	if hasNotFound {
		return RemediationOutcome{
			Status:         model.DBRemStatusNotFound,
			OutcomeCode:    "db_remediation_not_found",
			OutcomeSummary: "TiDB reported target session was not found during remote KILL delivery",
		}, true
	}
	if hasDenied {
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_denied",
			OutcomeSummary: "TiDB reported permission warning during KILL TIDB delivery",
		}, true
	}
	return RemediationOutcome{
		Status:         model.DBRemStatusUnknown,
		OutcomeCode:    "db_remediation_outcome_unknown",
		OutcomeSummary: "TiDB reported a delivery warning after KILL TIDB; remote signal delivery could not be confirmed",
	}, true
}
