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
// remediation_kill credential, checks @@global.tidb_enable_global_kill,
// verifies live session identity in INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
// (refusing cross-node kills fail-closed when Global Kill is OFF), and executes
// integer-validated KILL TIDB QUERY <uint64> or KILL TIDB <uint64>.
func ExecuteTiDBRemediation(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	in RemediationInput,
) (RemediationOutcome, error) {
	db, err := openHardenedMySQLDB(ctx, rawDSN, policy, &pin)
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
	sessionID, err := strconv.ParseUint(strings.TrimSpace(in.TargetSessionRef), 10, 64)
	if err != nil || sessionID == 0 {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "invalid TiDB 64-bit unsigned session identifier",
		}, nil
	}

	globalKill, gkErr := DetectTiDBGlobalKill(ctx, db)
	if gkErr != nil {
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_diag_unreachable",
			OutcomeSummary: "connection lost while checking tidb_enable_global_kill",
		}, ErrTargetUnreachable
	}

	var selfID uint64
	if err := db.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&selfID); err != nil {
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
	if sessionID == selfID {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "refused to target the remediation connection itself",
		}, nil
	}

	var (
		liveIDStr, liveUser, liveCmd, liveInst, liveTxnStart string
	)
	err = db.QueryRowContext(ctx, `
		SELECT CAST(ID AS CHAR), COALESCE(USER, ''), COALESCE(COMMAND, ''),
		       COALESCE(INSTANCE, ''), COALESCE(TXNSTART, '')
		FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
		WHERE ID = ?
		LIMIT 1
	`, sessionID).Scan(&liveIDStr, &liveUser, &liveCmd, &liveInst, &liveTxnStart)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RemediationOutcome{
				Status:         model.DBRemStatusNotFound,
				OutcomeCode:    "db_remediation_not_found",
				OutcomeSummary: "target TiDB session already ended before remediation dispatch",
			}, nil
		}
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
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
	if in.Fingerprint.Instance != "" && !strings.EqualFold(strings.TrimSpace(liveInst), strings.TrimSpace(in.Fingerprint.Instance)) {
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

	// When tidb_enable_global_kill is OFF (or unknown), verify that the direct
	// connection landed on the exact originating TiDB node instance; otherwise
	// fail closed to avoid signaling a colliding local session ID on another node!
	if globalKill == nil || !*globalKill {
		var selfInst string
		sErr := db.QueryRowContext(ctx, `
			SELECT COALESCE(INSTANCE, '')
			FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
			WHERE ID = CONNECTION_ID()
			LIMIT 1
		`).Scan(&selfInst)
		if sErr != nil || strings.TrimSpace(selfInst) == "" || !strings.EqualFold(strings.TrimSpace(selfInst), strings.TrimSpace(liveInst)) {
			return RemediationOutcome{
				Status:         model.DBRemStatusRejectedStale,
				OutcomeCode:    "db_session_changed",
				OutcomeSummary: "tidb_enable_global_kill is off and remediation connection is not on the originating TiDB instance",
			}, nil
		}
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

	if _, execErr := db.ExecContext(ctx, killSQL); execErr != nil {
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

	ended := false
	var postCmd string
	postErr := db.QueryRowContext(ctx, `SELECT COALESCE(COMMAND, '') FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST WHERE ID = ? LIMIT 1`, sessionID).Scan(&postCmd)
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
