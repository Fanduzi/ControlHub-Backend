package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ExportTabularArtifact extracts strictly redacted, deterministically ordered,
// bounded rows for one compliance evidence pack CSV artifact.
// Strictly excludes full_statement, statement_preview, incident_postmortem_drafts,
// password hashes, MFA/recovery secrets, raw webhook URLs, and all ciphertexts (ADR-2).
func (r *ComplianceRepository) ExportTabularArtifact(
	ctx context.Context,
	artifact string,
	windowFrom, windowTo time.Time,
	maxRows int,
) (service.ComplianceTabularArtifact, error) {
	fromUTC := windowFrom.UTC()
	toUTC := windowTo.UTC()

	switch artifact {
	case model.ComplianceArtifactAuditEvents:
		return r.exportAuditEventsArtifact(ctx, fromUTC, toUTC, maxRows)
	case model.ComplianceArtifactUsersAndRBAC:
		return r.exportUsersAndRBACArtifact(ctx, maxRows)
	case model.ComplianceArtifactQueryAccessRequests:
		return r.exportQueryAccessRequestsArtifact(ctx, fromUTC, toUTC, maxRows)
	case model.ComplianceArtifactQueryExecutions:
		return r.exportQueryExecutionsArtifact(ctx, fromUTC, toUTC, maxRows)
	case model.ComplianceArtifactChangeRequests:
		return r.exportChangeRequestsArtifact(ctx, fromUTC, toUTC, maxRows)
	case model.ComplianceArtifactGovernanceWindows:
		return r.exportGovernanceWindowsArtifact(ctx, fromUTC, toUTC, maxRows)
	case model.ComplianceArtifactRunbookExecutions:
		return r.exportRunbookExecutionsArtifact(ctx, fromUTC, toUTC, maxRows)
	case model.ComplianceArtifactIncidents:
		return r.exportIncidentsArtifact(ctx, fromUTC, toUTC, maxRows)
	case model.ComplianceArtifactServiceSLOs:
		return r.exportServiceSLOsArtifact(ctx, maxRows)
	case model.ComplianceArtifactIntegrationInventory:
		return r.exportIntegrationInventoryArtifact(ctx, maxRows)
	default:
		return service.ComplianceTabularArtifact{}, fmt.Errorf("unsupported compliance tabular artifact %q", artifact)
	}
}

func (r *ComplianceRepository) exportAuditEventsArtifact(ctx context.Context, fromUTC, toUTC time.Time, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "created_at", "event_type", "result", "actor_user_id", "actor_machine_principal_id", "target_resource_id", "changes_json"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from audit_events where created_at >= ? and created_at < ?`, fromUTC, toUTC).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, created_at, event_type, result, actor_user_id, actor_machine_principal_id, target_resource_id, coalesce(changes, '')
		from audit_events
		where created_at >= ? and created_at < ?
		order by created_at asc, id asc
		limit ?
	`, fromUTC, toUTC, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id uint64
		var createdAt time.Time
		var eventType, result, changes string
		var actorUserID, actorMachineID, targetResID sql.Null[uint64]
		if err := rows.Scan(&id, &createdAt, &eventType, &result, &actorUserID, &actorMachineID, &targetResID, &changes); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			createdAt.UTC().Format(time.RFC3339),
			eventType,
			result,
			fmtNullUint64(actorUserID),
			fmtNullUint64(actorMachineID),
			fmtNullUint64(targetResID),
			sanitizeAuditChangesForCompliance(changes),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

func (r *ComplianceRepository) exportUsersAndRBACArtifact(ctx context.Context, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "email", "display_name", "role", "is_active", "access_mode", "mfa_enabled", "created_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from users`).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select u.id, u.email, u.display_name, r.name, u.is_active, u.access_mode, coalesce(m.enabled, 0), u.created_at
		from users u
		join roles r on r.id = u.role_id
		left join user_mfa_totp m on m.user_id = u.id
		order by u.id asc
		limit ?
	`, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id uint64
		var email, displayName, role, accessMode string
		var isActive, mfaEnabled int
		var createdAt time.Time
		if err := rows.Scan(&id, &email, &displayName, &role, &isActive, &accessMode, &mfaEnabled, &createdAt); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			email,
			displayName,
			role,
			strconv.FormatBool(isActive != 0),
			accessMode,
			strconv.FormatBool(mfaEnabled != 0),
			createdAt.UTC().Format(time.RFC3339),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

func (r *ComplianceRepository) exportQueryAccessRequestsArtifact(ctx context.Context, fromUTC, toUTC time.Time, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "kind", "target_resource_id", "database_name", "requester_user_id", "reason", "requested_duration_minutes", "status", "reviewer_user_id", "approved_duration_minutes", "approved_at", "expires_at", "revoked_at", "created_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from query_access_requests where created_at >= ? and created_at < ?`, fromUTC, toUTC).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, kind, target_resource_id, database_name, requester_user_id, reason,
		       requested_duration_minutes, status, reviewer_user_id, approved_duration_minutes,
		       approved_at, expires_at, revoked_at, created_at
		from query_access_requests
		where created_at >= ? and created_at < ?
		order by created_at asc, id asc
		limit ?
	`, fromUTC, toUTC, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id, targetID, requesterID uint64
		var reqMins uint32
		var kind, dbName, reason, status string
		var reviewerID sql.Null[uint64]
		var appMins sql.NullInt64
		var approvedAt, expiresAt, revokedAt sql.NullTime
		var createdAt time.Time
		if err := rows.Scan(&id, &kind, &targetID, &dbName, &requesterID, &reason, &reqMins, &status, &reviewerID, &appMins, &approvedAt, &expiresAt, &revokedAt, &createdAt); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			kind,
			strconv.FormatUint(targetID, 10),
			dbName,
			strconv.FormatUint(requesterID, 10),
			reason,
			strconv.FormatUint(uint64(reqMins), 10),
			status,
			fmtNullUint64(reviewerID),
			fmtNullInt64(appMins),
			fmtNullTime(approvedAt),
			fmtNullTime(expiresAt),
			fmtNullTime(revokedAt),
			createdAt.UTC().Format(time.RFC3339),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

// exportQueryExecutionsArtifact exports strictly non-SQL execution metadata.
// full_statement and statement_preview are NEVER selected or emitted (ADR-2).
func (r *ComplianceRepository) exportQueryExecutionsArtifact(ctx context.Context, fromUTC, toUTC time.Time, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "target_resource_id", "engine", "actor_type", "actor_id", "statement_digest", "status", "row_count", "duration_ms", "error_code", "created_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from query_executions where created_at >= ? and created_at < ?`, fromUTC, toUTC).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, target_resource_id, engine, actor_user_id, actor_machine_principal_id,
		       statement_digest, status, row_count, duration_ms, error_code, created_at
		from query_executions
		where created_at >= ? and created_at < ?
		order by created_at asc, id asc
		limit ?
	`, fromUTC, toUTC, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id, targetID uint64
		var actorUserID, actorMachineID sql.Null[uint64]
		var engine, digest, status, errCode string
		var rowCount, durationMs int
		var createdAt time.Time
		if err := rows.Scan(&id, &targetID, &engine, &actorUserID, &actorMachineID, &digest, &status, &rowCount, &durationMs, &errCode, &createdAt); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		actorType, actorID := "user", ""
		if actorUserID.Valid {
			actorType = "user"
			actorID = strconv.FormatUint(actorUserID.V, 10)
		} else if actorMachineID.Valid {
			actorType = "machine"
			actorID = strconv.FormatUint(actorMachineID.V, 10)
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			strconv.FormatUint(targetID, 10),
			engine,
			actorType,
			actorID,
			digest,
			status,
			strconv.Itoa(rowCount),
			strconv.Itoa(durationMs),
			errCode,
			createdAt.UTC().Format(time.RFC3339),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

func (r *ComplianceRepository) exportChangeRequestsArtifact(ctx context.Context, fromUTC, toUTC time.Time, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "change_key", "title", "change_type", "risk_level", "status", "resource_id", "scope_environment_id", "requester_user_id", "approved_by_user_id", "approved_at", "freeze_override", "freeze_override_by_user_id", "started_at", "completed_at", "created_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from change_requests where created_at >= ? and created_at < ?`, fromUTC, toUTC).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, change_key, title, change_type, risk_level, status,
		       resource_id, scope_environment_id, requester_user_id, approved_by_user_id,
		       approved_at, freeze_override, freeze_override_by_user_id,
		       started_at, completed_at, created_at
		from change_requests
		where created_at >= ? and created_at < ?
		order by created_at asc, id asc
		limit ?
	`, fromUTC, toUTC, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id, requesterID uint64
		var key, title, cType, risk, status string
		var resID, envID, approvedBy, freezeBy sql.Null[uint64]
		var freezeInt int
		var approvedAt, startedAt, completedAt sql.NullTime
		var createdAt time.Time
		if err := rows.Scan(&id, &key, &title, &cType, &risk, &status, &resID, &envID, &requesterID, &approvedBy, &approvedAt, &freezeInt, &freezeBy, &startedAt, &completedAt, &createdAt); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			key, title, cType, risk, status,
			fmtNullUint64(resID), fmtNullUint64(envID),
			strconv.FormatUint(requesterID, 10),
			fmtNullUint64(approvedBy), fmtNullTime(approvedAt),
			strconv.FormatBool(freezeInt != 0), fmtNullUint64(freezeBy),
			fmtNullTime(startedAt), fmtNullTime(completedAt),
			createdAt.UTC().Format(time.RFC3339),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

func (r *ComplianceRepository) exportGovernanceWindowsArtifact(ctx context.Context, fromUTC, toUTC time.Time, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "window_kind", "name", "suppress_alerts", "block_changes", "allow_emergency_override", "scope_environment_id", "resource_id", "starts_at", "ends_at", "created_by_user_id", "cancelled_at", "created_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from governance_windows where created_at >= ? and created_at < ?`, fromUTC, toUTC).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, window_kind, name, suppress_alerts, block_changes, allow_emergency_override,
		       scope_environment_id, resource_id, starts_at, ends_at, created_by_user_id, cancelled_at, created_at
		from governance_windows
		where created_at >= ? and created_at < ?
		order by created_at asc, id asc
		limit ?
	`, fromUTC, toUTC, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id, createdBy uint64
		var kind, name string
		var suppressInt, blockInt, overrideInt int
		var envID, resID sql.Null[uint64]
		var startsAt, endsAt, createdAt time.Time
		var cancelledAt sql.NullTime
		if err := rows.Scan(&id, &kind, &name, &suppressInt, &blockInt, &overrideInt, &envID, &resID, &startsAt, &endsAt, &createdBy, &cancelledAt, &createdAt); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			kind, name,
			strconv.FormatBool(suppressInt != 0),
			strconv.FormatBool(blockInt != 0),
			strconv.FormatBool(overrideInt != 0),
			fmtNullUint64(envID), fmtNullUint64(resID),
			startsAt.UTC().Format(time.RFC3339),
			endsAt.UTC().Format(time.RFC3339),
			strconv.FormatUint(createdBy, 10),
			fmtNullTime(cancelledAt),
			createdAt.UTC().Format(time.RFC3339),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

func (r *ComplianceRepository) exportRunbookExecutionsArtifact(ctx context.Context, fromUTC, toUTC time.Time, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "execution_key", "runbook_id", "runbook_version", "target_id", "target_version", "scope_environment_id", "dry_run", "status", "requested_by_user_id", "approved_by_user_id", "executed_by_user_id", "freeze_override", "http_status", "error_code", "started_at", "completed_at", "created_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from runbook_executions where created_at >= ? and created_at < ?`, fromUTC, toUTC).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, execution_key, runbook_id, runbook_version, target_id, target_version,
		       scope_environment_id, dry_run, status, requested_by_user_id, approved_by_user_id,
		       executed_by_user_id, freeze_override, http_status, coalesce(error_code, ''),
		       started_at, completed_at, created_at
		from runbook_executions
		where created_at >= ? and created_at < ?
		order by created_at asc, id asc
		limit ?
	`, fromUTC, toUTC, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id, runbookID, requesterID uint64
		var rbVersion uint32
		var key, status, errCode string
		var targetID, targetVer, envID, approvedBy, executedBy sql.Null[uint64]
		var dryRunInt, freezeInt int
		var httpStatus sql.NullInt64
		var startedAt, completedAt sql.NullTime
		var createdAt time.Time
		if err := rows.Scan(&id, &key, &runbookID, &rbVersion, &targetID, &targetVer, &envID, &dryRunInt, &status, &requesterID, &approvedBy, &executedBy, &freezeInt, &httpStatus, &errCode, &startedAt, &completedAt, &createdAt); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			key,
			strconv.FormatUint(runbookID, 10),
			strconv.FormatUint(uint64(rbVersion), 10),
			fmtNullUint64(targetID), fmtNullUint64(targetVer), fmtNullUint64(envID),
			strconv.FormatBool(dryRunInt != 0),
			status,
			strconv.FormatUint(requesterID, 10),
			fmtNullUint64(approvedBy), fmtNullUint64(executedBy),
			strconv.FormatBool(freezeInt != 0),
			fmtNullInt64(httpStatus),
			errCode,
			fmtNullTime(startedAt), fmtNullTime(completedAt),
			createdAt.UTC().Format(time.RFC3339),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

// exportIncidentsArtifact exports shared incident governance metadata only;
// private incident_postmortem_drafts are strictly air-gapped and never read (ADR-2).
func (r *ComplianceRepository) exportIncidentsArtifact(ctx context.Context, fromUTC, toUTC time.Time, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "incident_key", "title", "severity", "status", "source", "resource_id", "scope_environment_id", "owning_team_id", "assignee_user_id", "has_shared_postmortem", "postmortem_updated_at", "triggered_at", "acknowledged_at", "mitigated_at", "resolved_at", "created_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from incidents where triggered_at >= ? and triggered_at < ?`, fromUTC, toUTC).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, incident_key, title, severity, status, source,
		       resource_id, scope_environment_id, owning_team_id, assignee_user_id,
		       (postmortem_updated_at is not null), postmortem_updated_at,
		       triggered_at, acknowledged_at, mitigated_at, resolved_at, created_at
		from incidents
		where triggered_at >= ? and triggered_at < ?
		order by triggered_at asc, id asc
		limit ?
	`, fromUTC, toUTC, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id uint64
		var key, title, sev, status, source string
		var resID, envID, teamID, assigneeID sql.Null[uint64]
		var hasPM int
		var pmAt, ackAt, mitAt, resAt sql.NullTime
		var trigAt, createdAt time.Time
		if err := rows.Scan(&id, &key, &title, &sev, &status, &source, &resID, &envID, &teamID, &assigneeID, &hasPM, &pmAt, &trigAt, &ackAt, &mitAt, &resAt, &createdAt); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			key, title, sev, status, source,
			fmtNullUint64(resID), fmtNullUint64(envID), fmtNullUint64(teamID), fmtNullUint64(assigneeID),
			strconv.FormatBool(hasPM != 0),
			fmtNullTime(pmAt),
			trigAt.UTC().Format(time.RFC3339),
			fmtNullTime(ackAt), fmtNullTime(mitAt), fmtNullTime(resAt),
			createdAt.UTC().Format(time.RFC3339),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

func (r *ComplianceRepository) exportServiceSLOsArtifact(ctx context.Context, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"id", "resource_id", "name", "sli_kind", "target_value", "window_days", "severity_filter", "is_active", "version", "created_at", "updated_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `select count(*) from service_slos`).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, resource_id, name, sli_kind, target_value, window_days, severity_filter, is_active, version, created_at, updated_at
		from service_slos
		order by id asc
		limit ?
	`, maxRows)
	if err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	defer rows.Close()

	out := make([][]string, 0)
	for rows.Next() {
		var id, resID, version uint64
		var name, kind, targetVal, sevFilter string
		var winDays uint16
		var isActive int
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &resID, &name, &kind, &targetVal, &winDays, &sevFilter, &isActive, &version, &createdAt, &updatedAt); err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		out = append(out, []string{
			strconv.FormatUint(id, 10),
			strconv.FormatUint(resID, 10),
			name, kind, targetVal,
			strconv.FormatUint(uint64(winDays), 10),
			sevFilter,
			strconv.FormatBool(isActive != 0),
			strconv.FormatUint(version, 10),
			createdAt.UTC().Format(time.RFC3339),
			updatedAt.UTC().Format(time.RFC3339),
		})
	}
	return service.ComplianceTabularArtifact{Header: header, Rows: out, TotalMatched: total}, rows.Err()
}

// exportIntegrationInventoryArtifact exports a strictly redacted inventory of
// external integrations without ever selecting raw URLs, ciphertexts, or hashes.
func (r *ComplianceRepository) exportIntegrationInventoryArtifact(ctx context.Context, maxRows int) (service.ComplianceTabularArtifact, error) {
	header := []string{"kind", "id", "name", "provider", "is_active", "scope_bound", "secret_hardening", "url_redacted", "created_at"}
	var total int64
	if err := r.db.QueryRowContext(ctx, `
		select
			(select count(*) from governance_webhooks) +
			(select count(*) from alert_integrations) +
			(select count(*) from im_callback_configs) +
			(select count(*) from ci_integrations) +
			(select count(*) from runbook_targets)
	`).Scan(&total); err != nil {
		return service.ComplianceTabularArtifact{}, err
	}
	all := make([][]string, 0)
	if maxRows <= 0 {
		return service.ComplianceTabularArtifact{Header: header, Rows: all, TotalMatched: total}, nil
	}

	// 1. governance_webhooks (url is passed through RedactURL; url_ciphertext & signing_secret_ciphertext NEVER read)
	if remaining := maxRows - len(all); remaining > 0 {
		whRows, err := r.db.QueryContext(ctx, `
			select id, name, payload_format, is_active, (team_id is not null), (url_ciphertext is not null and url_ciphertext <> ''), url, created_at
			from governance_webhooks
			order by id asc
			limit ?
		`, remaining)
		if err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		for whRows.Next() {
			var id uint64
			var name, format, rawURL string
			var isActive, scoped, urlEnc int
			var createdAt time.Time
			if scanErr := whRows.Scan(&id, &name, &format, &isActive, &scoped, &urlEnc, &rawURL, &createdAt); scanErr != nil {
				_ = whRows.Close()
				return service.ComplianceTabularArtifact{}, scanErr
			}
			hardening := "url_plaintext_legacy"
			if urlEnc != 0 {
				hardening = "url_encrypted"
			}
			all = append(all, []string{
				"governance_webhook",
				strconv.FormatUint(id, 10),
				name, format,
				strconv.FormatBool(isActive != 0),
				strconv.FormatBool(scoped != 0),
				hardening,
				redactComplianceWebhookOrigin(rawURL),
				createdAt.UTC().Format(time.RFC3339),
			})
		}
		whErr := whRows.Err()
		_ = whRows.Close()
		if whErr != nil {
			return service.ComplianceTabularArtifact{}, whErr
		}
	}

	// 2. alert_integrations (NEVER selects secret_sha256 or secret_ciphertext)
	if remaining := maxRows - len(all); remaining > 0 {
		aiRows, err := r.db.QueryContext(ctx, `
			select id, name, provider, is_active, (allowed_environment_id is not null or allowed_owner_id is not null), hmac_enabled, created_at
			from alert_integrations
			order by id asc
			limit ?
		`, remaining)
		if err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		for aiRows.Next() {
			var id uint64
			var name, provider string
			var isActive, scoped, hmacInt int
			var createdAt time.Time
			if scanErr := aiRows.Scan(&id, &name, &provider, &isActive, &scoped, &hmacInt, &createdAt); scanErr != nil {
				_ = aiRows.Close()
				return service.ComplianceTabularArtifact{}, scanErr
			}
			hardening := "bearer_only"
			if hmacInt != 0 {
				hardening = "hmac_enabled"
			}
			all = append(all, []string{
				"alert_integration",
				strconv.FormatUint(id, 10),
				name, provider,
				strconv.FormatBool(isActive != 0),
				strconv.FormatBool(scoped != 0),
				hardening,
				"",
				createdAt.UTC().Format(time.RFC3339),
			})
		}
		aiErr := aiRows.Err()
		_ = aiRows.Close()
		if aiErr != nil {
			return service.ComplianceTabularArtifact{}, aiErr
		}
	}

	// 3. im_callback_configs (NEVER selects signing_secret_ciphertext or verification_token_ciphertext)
	if remaining := maxRows - len(all); remaining > 0 {
		imRows, err := r.db.QueryContext(ctx, `
			select id, name, provider, is_active, (expected_tenant_id <> ''), signing_secret_key_id, created_at
			from im_callback_configs
			order by id asc
			limit ?
		`, remaining)
		if err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		for imRows.Next() {
			var id uint64
			var name, provider, keyID string
			var isActive, tenantBound int
			var createdAt time.Time
			if scanErr := imRows.Scan(&id, &name, &provider, &isActive, &tenantBound, &keyID, &createdAt); scanErr != nil {
				_ = imRows.Close()
				return service.ComplianceTabularArtifact{}, scanErr
			}
			all = append(all, []string{
				"im_callback",
				strconv.FormatUint(id, 10),
				name, provider,
				strconv.FormatBool(isActive != 0),
				strconv.FormatBool(tenantBound != 0),
				"vault_key:" + keyID,
				"",
				createdAt.UTC().Format(time.RFC3339),
			})
		}
		imErr := imRows.Err()
		_ = imRows.Close()
		if imErr != nil {
			return service.ComplianceTabularArtifact{}, imErr
		}
	}

	// 4. ci_integrations (NEVER selects secret_sha256 or secret_ciphertext)
	if remaining := maxRows - len(all); remaining > 0 {
		ciRows, err := r.db.QueryContext(ctx, `
			select id, name, provider, is_active, (allowed_environment_id is not null), secret_key_id, created_at
			from ci_integrations
			order by id asc
			limit ?
		`, remaining)
		if err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		for ciRows.Next() {
			var id uint64
			var name, provider, keyID string
			var isActive, envBound int
			var createdAt time.Time
			if scanErr := ciRows.Scan(&id, &name, &provider, &isActive, &envBound, &keyID, &createdAt); scanErr != nil {
				_ = ciRows.Close()
				return service.ComplianceTabularArtifact{}, scanErr
			}
			all = append(all, []string{
				"ci_integration",
				strconv.FormatUint(id, 10),
				name, provider,
				strconv.FormatBool(isActive != 0),
				strconv.FormatBool(envBound != 0),
				"vault_key:" + keyID,
				"",
				createdAt.UTC().Format(time.RFC3339),
			})
		}
		ciErr := ciRows.Err()
		_ = ciRows.Close()
		if ciErr != nil {
			return service.ComplianceTabularArtifact{}, ciErr
		}
	}

	// 5. runbook_targets (NEVER selects secret_ciphertext or config_json)
	if remaining := maxRows - len(all); remaining > 0 {
		rtRows, err := r.db.QueryContext(ctx, `
			select id, name, target_type, enabled, (scope_environment_id is not null), coalesce(secret_key_id, ''), created_at
			from runbook_targets
			order by id asc
			limit ?
		`, remaining)
		if err != nil {
			return service.ComplianceTabularArtifact{}, err
		}
		for rtRows.Next() {
			var id uint64
			var name, targetType, keyID string
			var enabledInt, envBound int
			var createdAt time.Time
			if scanErr := rtRows.Scan(&id, &name, &targetType, &enabledInt, &envBound, &keyID, &createdAt); scanErr != nil {
				_ = rtRows.Close()
				return service.ComplianceTabularArtifact{}, scanErr
			}
			hardening := "no_auth_secret"
			if keyID != "" {
				hardening = "vault_key:" + keyID
			}
			all = append(all, []string{
				"runbook_target",
				strconv.FormatUint(id, 10),
				name, targetType,
				strconv.FormatBool(enabledInt != 0),
				strconv.FormatBool(envBound != 0),
				hardening,
				"",
				createdAt.UTC().Format(time.RFC3339),
			})
		}
		rtErr := rtRows.Err()
		_ = rtRows.Close()
		if rtErr != nil {
			return service.ComplianceTabularArtifact{}, rtErr
		}
	}

	return service.ComplianceTabularArtifact{Header: header, Rows: all, TotalMatched: total}, nil
}
