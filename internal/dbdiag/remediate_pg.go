package dbdiag

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// ExecutePGRemediation opens a dedicated direct connection using the
// remediation_kill credential and executes a SINGLE atomic conditional SQL
// statement verifying all pg_stat_activity identity fields (pid, datid,
// usesysid, client backend, not self, not superuser, backend_start, xact_start,
// query_start, and state='active' for cancel) before calling
// pg_catalog.pg_cancel_backend(pid) or pg_catalog.pg_terminate_backend(pid).
func ExecutePGRemediation(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	in RemediationInput,
) (RemediationOutcome, error) {
	conn, err := openHardenedPGConn(ctx, rawDSN, policy, &pin, false)
	if err != nil {
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_diag_unreachable",
			OutcomeSummary: "target PostgreSQL database unreachable before remediation dispatch",
		}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	return executePGRemediationOnConn(ctx, conn, in)
}

func executePGRemediationOnConn(ctx context.Context, conn *pgx.Conn, in RemediationInput) (RemediationOutcome, error) {
	pid64, err := strconv.ParseInt(strings.TrimSpace(in.TargetSessionRef), 10, 32)
	if err != nil || pid64 <= 0 {
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "invalid PostgreSQL backend PID",
		}, nil
	}
	pid := int32(pid64)

	var signalFn string
	requireActive := false
	switch in.ActionKind {
	case model.DBRemActionPGCancelBackend:
		signalFn = "pg_catalog.pg_cancel_backend(pid)"
		requireActive = true
	case model.DBRemActionPGTerminateBackend:
		signalFn = "pg_catalog.pg_terminate_backend(pid)"
		requireActive = false
	default:
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "unsupported PostgreSQL remediation action kind",
		}, nil
	}

	var datID uint32
	if in.Fingerprint.DatID != nil {
		datID = *in.Fingerprint.DatID
	}
	var useSysID uint32
	if in.Fingerprint.UseSysID != nil {
		useSysID = *in.Fingerprint.UseSysID
	}

	// Single atomic conditional statement verifying live pg_stat_activity identity
	// before invoking pg_cancel_backend / pg_terminate_backend.
	// Note: xact_start and query_start are checked with IS NOT DISTINCT FROM so
	// both non-null timestamp equality and null-vs-non-null transitions catch drift.
	query := `
		WITH matched AS (
			SELECT a.pid,
			       CASE
			           WHEN a.pid = pg_backend_pid() THEN 'self'
			           WHEN a.backend_type <> 'client backend' THEN 'non_client'
			           WHEN COALESCE(r.rolsuper, false) THEN 'superuser'
			           WHEN $2::oid <> 0 AND a.datid IS DISTINCT FROM $2::oid THEN 'stale'
			           WHEN $3::oid <> 0 AND a.usesysid IS DISTINCT FROM $3::oid THEN 'stale'
			           WHEN $4::timestamptz IS NOT NULL AND a.backend_start IS DISTINCT FROM $4::timestamptz THEN 'stale'
			           WHEN $5::boolean AND a.xact_start IS DISTINCT FROM $6::timestamptz THEN 'stale'
			           WHEN $7::boolean AND a.query_start IS DISTINCT FROM $8::timestamptz THEN 'stale'
			           WHEN $9::boolean AND a.state <> 'active' THEN 'stale'
			           ELSE 'ok'
			       END AS check_result
			FROM pg_catalog.pg_stat_activity a
			LEFT JOIN pg_catalog.pg_roles r ON r.oid = a.usesysid
			WHERE a.pid = $1
		)
		SELECT check_result,
		       CASE WHEN check_result = 'ok' THEN ` + signalFn + ` ELSE NULL END AS signaled
		FROM matched
	`

	checkXact := in.Fingerprint.BackendStart != nil
	checkQuery := in.Fingerprint.BackendStart != nil

	var (
		checkResult string
		signaled    sql.NullBool
	)
	err = conn.QueryRow(
		ctx, query,
		pid,
		datID,
		useSysID,
		in.Fingerprint.BackendStart,
		checkXact,
		in.Fingerprint.XactStart,
		checkQuery,
		in.Fingerprint.QueryStart,
		requireActive,
	).Scan(&checkResult, &signaled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RemediationOutcome{
				Status:         model.DBRemStatusNotFound,
				OutcomeCode:    "db_remediation_not_found",
				OutcomeSummary: "target PostgreSQL backend no longer exists",
			}, nil
		}
		if isPGPermissionDenied(err) {
			return RemediationOutcome{
				Status:         model.DBRemStatusFailed,
				OutcomeCode:    "db_remediation_denied",
				OutcomeSummary: "remediation role lacks pg_signal_backend permission for target session",
			}, nil
		}
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return RemediationOutcome{
				Status:         model.DBRemStatusUnknown,
				OutcomeCode:    "db_remediation_outcome_unknown",
				OutcomeSummary: "transport or timeout error occurred during PostgreSQL signal dispatch; outcome unknown, do not retry automatically",
			}, nil
		}
		return RemediationOutcome{
			Status:         model.DBRemStatusFailed,
			OutcomeCode:    "db_remediation_failed",
			OutcomeSummary: "PostgreSQL rejected conditional remediation signal",
		}, nil
	}

	switch checkResult {
	case "self":
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "refused to signal the remediation backend itself",
		}, nil
	case "non_client":
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "refused to signal non-client PostgreSQL background process",
		}, nil
	case "superuser":
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "refused to signal superuser-owned PostgreSQL session",
		}, nil
	case "stale":
		return RemediationOutcome{
			Status:         model.DBRemStatusRejectedStale,
			OutcomeCode:    "db_session_changed",
			OutcomeSummary: "PostgreSQL backend identity or query state changed since observation",
		}, nil
	}

	if !signaled.Valid || !signaled.Bool {
		return RemediationOutcome{
			Status:         model.DBRemStatusNotFound,
			OutcomeCode:    "db_remediation_not_found",
			OutcomeSummary: "PostgreSQL backend exited before signal could be delivered",
		}, nil
	}

	// Best-effort post-signal check to distinguish observed_ended vs delivered.
	ended := false
	var postState sql.NullString
	var postQueryStart sql.NullTime
	pErr := conn.QueryRow(ctx, `
		SELECT state, query_start
		FROM pg_catalog.pg_stat_activity
		WHERE pid = $1
	`, pid).Scan(&postState, &postQueryStart)
	if errors.Is(pErr, pgx.ErrNoRows) {
		ended = true
	} else if pErr == nil && in.ActionKind == model.DBRemActionPGCancelBackend {
		if !postState.Valid || postState.String != "active" {
			ended = true
		} else if in.Fingerprint.QueryStart != nil && postQueryStart.Valid && !postQueryStart.Time.UTC().Equal(in.Fingerprint.QueryStart.UTC()) {
			ended = true
		}
	}

	if ended {
		return RemediationOutcome{
			Status:         model.DBRemStatusObservedEnded,
			OutcomeCode:    "observed_ended",
			OutcomeSummary: "PostgreSQL remediation signal delivered and target backend/query observed ended",
		}, nil
	}
	return RemediationOutcome{
		Status:         model.DBRemStatusDelivered,
		OutcomeCode:    "delivered",
		OutcomeSummary: "PostgreSQL remediation signal delivered to matching client backend",
	}, nil
}
