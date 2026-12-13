package dbdiag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// RemediationInput carries the pinned session identity and action kind to
// verify live on the target database before issuing a governed cancel/kill.
type RemediationInput struct {
	Engine           string
	ActionKind       string
	TargetSessionRef string
	Fingerprint      model.DBRemediationFingerprint
}

// RemediationOutcome carries the sanitized result of Phase 2 target signaling.
type RemediationOutcome struct {
	Status         string
	OutcomeCode    string
	OutcomeSummary string
}

// ExecuteMySQLRemediation opens a dedicated direct connection using the
// remediation_kill credential, verifies live session identity (and active
// performance_schema statement event on MySQL 8.x for kill_query), and issues
// integer-validated KILL QUERY <id> or KILL <id>.
//
// Any transport or timeout error after KILL dispatch is classified strictly as
// status="unknown" and NEVER auto-retried.
func ExecuteMySQLRemediation(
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
			OutcomeSummary: "target database unreachable before remediation dispatch",
		}, err
	}
	defer func() { _ = db.Close() }()
	return executeMySQLRemediationOnDB(ctx, db, in)
}

func executeMySQLRemediationOnDB(ctx context.Context, db *sql.DB, in RemediationInput) (RemediationOutcome, error) {
	sessionID, err := strconv.ParseUint(strings.TrimSpace(in.TargetSessionRef), 10, 64)
	if err != nil || sessionID == 0 {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "invalid MySQL session identifier",
		}, nil
	}

	var selfID uint64
	if err := db.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&selfID); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_diag_unreachable",
				OutcomeSummary: "connection lost before remediation verification",
			}, ErrTargetUnreachable
		}
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "failed to read remediation connection identity",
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
		liveID                  uint64
		liveUser, liveCmd, live string
	)
	err = db.QueryRowContext(ctx, `
		SELECT ID, COALESCE(USER, ''), COALESCE(COMMAND, ''), COALESCE(STATE, '')
		FROM information_schema.PROCESSLIST
		WHERE ID = ?
	`, sessionID).Scan(&liveID, &liveUser, &liveCmd, &live)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RemediationOutcome{
				Status:         model.DBRemStatusNotFound,
				OutcomeCode:    "db_remediation_not_found",
				OutcomeSummary: "target session already ended before remediation dispatch",
			}, nil
		}
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_diag_unreachable",
				OutcomeSummary: "connection lost during pre-signal verification",
			}, ErrTargetUnreachable
		}
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "failed to verify target session in PROCESSLIST",
		}, nil
	}

	if !isMySQLSessionActionable(liveID, liveUser, liveCmd) {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "refused to signal protected system or replication session",
		}, nil
	}
	if in.Fingerprint.DBUser != "" && !strings.EqualFold(strings.TrimSpace(liveUser), strings.TrimSpace(in.Fingerprint.DBUser)) {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "session owner changed since observation handle was issued",
		}, nil
	}

	residualRaceNote := ""
	if in.ActionKind == model.DBRemActionMySQLKillQuery {
		if in.Fingerprint.ThreadID != nil && in.Fingerprint.EventID != nil {
			var matched int
			psErr := db.QueryRowContext(ctx, `
				SELECT 1
				FROM performance_schema.threads t
				JOIN performance_schema.events_statements_current esc
				  ON esc.THREAD_ID = t.THREAD_ID
				WHERE t.PROCESSLIST_ID = ?
				  AND t.THREAD_ID = ?
				  AND esc.EVENT_ID = ?
				  AND esc.END_EVENT_ID IS NULL
				LIMIT 1
			`, sessionID, *in.Fingerprint.ThreadID, *in.Fingerprint.EventID).Scan(&matched)
			if psErr != nil {
				if errors.Is(psErr, sql.ErrNoRows) {
					return RemediationOutcome{
						Status:         model.DBRemStatusRejectedStale,
						OutcomeCode:    "db_session_changed",
						OutcomeSummary: "observed statement already completed or changed before KILL QUERY",
					}, nil
				}
				if ctx.Err() != nil || isMySQLTransportOrTimeoutError(psErr) {
					return RemediationOutcome{
						Status:         model.DBRemStatusFailed,
						OutcomeCode:    "db_diag_unreachable",
						OutcomeSummary: "connection lost during statement-event verification",
					}, ErrTargetUnreachable
				}
				// Fallback when performance_schema statement instrumentation is denied/unsupported.
				if strings.EqualFold(strings.TrimSpace(liveCmd), "sleep") {
					return RemediationOutcome{
						Status:         model.DBRemStatusRejectedStale,
						OutcomeCode:    "db_session_changed",
						OutcomeSummary: "target session is idle (Sleep); refused KILL QUERY",
					}, nil
				}
				residualRaceNote = " (verified without performance_schema statement event)"
			}
		} else {
			if strings.EqualFold(strings.TrimSpace(liveCmd), "sleep") {
				return RemediationOutcome{
					Status:         model.DBRemStatusRejectedStale,
					OutcomeCode:    "db_session_changed",
					OutcomeSummary: "target session is idle (Sleep); refused KILL QUERY",
				}, nil
			}
			residualRaceNote = " (verified via PROCESSLIST without statement-event instrumentation)"
		}
	}

	// Execute strictly integer-validated KILL command (never raw string interpolation).
	var killSQL string
	switch in.ActionKind {
	case model.DBRemActionMySQLKillQuery:
		killSQL = fmt.Sprintf("KILL QUERY %d", sessionID)
	case model.DBRemActionMySQLKillConnection:
		killSQL = fmt.Sprintf("KILL %d", sessionID)
	default:
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "unsupported MySQL remediation action kind",
		}, nil
	}

	if _, execErr := db.ExecContext(ctx, killSQL); execErr != nil {
		if isMySQLUnknownThreadError(execErr) {
			return RemediationOutcome{
				Status:         model.DBRemStatusNotFound,
				OutcomeCode:    "db_remediation_not_found",
				OutcomeSummary: "target session exited just before KILL delivery",
			}, nil
		}
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(execErr) {
			// Transport/timeout AFTER dispatch started: transition ledger to unknown (NEVER retry!).
			return RemediationOutcome{
				Status:         model.DBRemStatusUnknown,
				OutcomeCode:    "db_remediation_outcome_unknown",
				OutcomeSummary: "transport or timeout error occurred after KILL dispatch; outcome unknown, do not retry automatically",
			}, nil
		}
		if isMySQLAccessDenied(execErr) || isMySQLNotOwnerError(execErr) {
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_remediation_denied",
				OutcomeSummary: "remediation credential lacks privilege to signal target session",
			}, nil
		}
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "target database rejected KILL statement",
		}, nil
	}

	// Best-effort post-signal check to distinguish observed_ended vs delivered.
	ended := false
	var postCmd string
	postErr := db.QueryRowContext(ctx, `SELECT COALESCE(COMMAND, '') FROM information_schema.PROCESSLIST WHERE ID = ?`, sessionID).Scan(&postCmd)
	if errors.Is(postErr, sql.ErrNoRows) {
		ended = true
	} else if postErr == nil && in.ActionKind == model.DBRemActionMySQLKillQuery && strings.EqualFold(strings.TrimSpace(postCmd), "sleep") {
		ended = true
	}

	if ended {
		return RemediationOutcome{
			Status:         model.DBRemStatusObservedEnded,
			OutcomeCode:    "observed_ended",
			OutcomeSummary: "remediation signal delivered and target session/statement observed ended" + residualRaceNote,
		}, nil
	}
	return RemediationOutcome{
		Status:         model.DBRemStatusDelivered,
		OutcomeCode:    "delivered",
		OutcomeSummary: "remediation signal delivered to target MySQL session" + residualRaceNote,
	}, nil
}

func isMySQLUnknownThreadError(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1094
}

func isMySQLNotOwnerError(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1095
}
