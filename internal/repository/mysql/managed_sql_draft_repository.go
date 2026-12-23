package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// CreateManagedSQLDraftWithPrecheck atomically creates a draft managed_sql
// ChangeRequest alongside its initial immutable lint-only SQLPrecheck row and
// operational audit event inside one READ COMMITTED transaction.
func (r *ChangeRequestRepository) CreateManagedSQLDraftWithPrecheck(
	ctx context.Context,
	in service.ManagedSQLDraftCreateInput,
) (model.ChangeRequest, model.ChangeSQLPrecheck, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("begin create managed sql draft tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	chg, precheck, err := CreateManagedSQLDraftWithPrecheckTx(ctx, tx, in)
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("commit create managed sql draft tx: %w", err)
	}
	return chg, precheck, nil
}

// CreateManagedSQLDraftWithPrecheckTx inserts one draft managed_sql
// ChangeRequest, its pinned immutable lint-only ChangeSQLPrecheck row, and an
// operational audit event inside an existing transaction (shared by Wave 1
// Schema Diff, Wave 2 Rollouts, and Wave 3 MCP drafts).
func CreateManagedSQLDraftWithPrecheckTx(
	ctx context.Context,
	tx *sql.Tx,
	in service.ManagedSQLDraftCreateInput,
) (model.ChangeRequest, model.ChangeSQLPrecheck, error) {
	if in.Requester.ID == 0 || in.TargetResourceID == 0 {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("%w: requester and targetResourceId are required", service.ErrValidationFailed)
	}
	targetID := in.TargetResourceID
	resolved, err := resolveAndValidateGovernanceScopeTx(
		ctx, tx, &targetID, nil, nil, in.OwningTeamID,
		service.ErrResourceNotFound,
	)
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
	}
	if resolved.ResourceID == nil || resolved.EnvironmentID == nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, service.ErrResourceNotFound
	}

	var tierStr sql.NullString
	if err := tx.QueryRowContext(ctx, `select tier from environments where id = ?`, *resolved.EnvironmentID).Scan(&tierStr); err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("resolve environment tier %d: %w", *resolved.EnvironmentID, err)
	}
	envTier := nullStringToPtr(tierStr)
	if in.AuditMachineID != nil && *in.AuditMachineID > 0 {
		// P0-1 hard boundary: personal machine tokens may ONLY draft against non-production targets.
		if !model.IsNonProductionEnvironmentTier(envTier) {
			return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, service.ErrQueryNotAllowed
		}
	}
	if in.EnforceMFA {
		if err := service.RequireMFAForProductionTier(ctx, envTier); err != nil {
			return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
		}
	}
	if in.Precheck.TargetResourceID != nil && *in.Precheck.TargetResourceID != *resolved.ResourceID {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("%w: precheck target mismatch", service.ErrValidationFailed)
	}

	specHash := model.ComputeChangeSpecSHA256(model.ChangeSpecHashInput{
		Title:              in.Title,
		Description:        in.Description,
		ChangeType:         in.ChangeType,
		RiskLevel:          in.RiskLevel,
		ResourceID:         resolved.ResourceID,
		ScopeEnvironmentID: resolved.EnvironmentID,
		ScopeOwnerID:       resolved.OwnerID,
		OwningTeamID:       resolved.TeamID,
		RollbackPlan:       in.RollbackPlan,
	})
	specHex := fmt.Sprintf("%x", specHash[:])

	nowUTC := in.Now.UTC().Truncate(time.Microsecond)
	if nowUTC.IsZero() {
		var errNow error
		nowUTC, errNow = queryDBUTCNowTx(ctx, tx)
		if errNow != nil {
			return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, errNow
		}
	}
	tmpKey := newTempEntityKey("TMPCHG")
	res, err := tx.ExecContext(ctx, `
		insert into change_requests (
			change_key, title, description, change_type, execution_kind, risk_level, status,
			resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			rollback_plan, spec_sha256, requester_user_id, actor_machine_principal_id,
			version, created_at, updated_at
		) values (?, ?, ?, ?, 'managed_sql', ?, 'draft', ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
	`, tmpKey, in.Title, in.Description, in.ChangeType, in.RiskLevel,
		nullableUint64Ptr(resolved.ResourceID), nullableUint64Ptr(resolved.EnvironmentID),
		nullableUint64Ptr(resolved.OwnerID), nullableUint64Ptr(resolved.TeamID),
		nullableStringPtr(in.RollbackPlan), specHash[:],
		in.Requester.ID, nullableUint64Ptr(in.AuditMachineID), nowUTC, nowUTC)
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("insert managed sql change request: %w", err)
	}
	chgID64, err := res.LastInsertId()
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
	}
	changeID := uint64(chgID64)
	changeKey := fmt.Sprintf("CHG-%06d", changeID)
	if _, err := tx.ExecContext(ctx, `update change_requests set change_key = ? where id = ?`, changeKey, changeID); err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("assign change key: %w", err)
	}

	precheck := in.Precheck
	storedEngine, impactArg, err := preparePrecheckStorage(precheck.Engine, precheck.ImpactJSON)
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
	}
	preRes, err := tx.ExecContext(ctx, `
		insert into change_sql_prechecks (
			change_request_id, change_spec_sha256, engine,
			target_resource_id, target_environment_tier, database_name, schema_name,
			sql_text, sql_sha256, statement_count, risk_level,
			has_critical_findings, findings_truncated, findings_json,
			live_check_status, impact_json, created_by_user_id, actor_machine_principal_id, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, changeID, specHex, storedEngine,
		nullableUint64Ptr(resolved.ResourceID), nullableStringPtr(envTier),
		precheck.DatabaseName, precheck.SchemaName,
		precheck.SQLText, precheck.SQLSHA256, precheck.StatementCount, precheck.RiskLevel,
		boolToTinyInt(precheck.HasCriticalFindings), boolToTinyInt(precheck.FindingsTruncated), string(precheck.FindingsJSON),
		precheck.LiveCheckStatus, impactArg, in.Requester.ID, nullableUint64Ptr(in.AuditMachineID), formatMySQLUTC(nowUTC))
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("insert draft sql precheck: %w", err)
	}
	preID64, err := preRes.LastInsertId()
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
	}
	precheckID := uint64(preID64)

	auditEvent := strings.TrimSpace(in.AuditEventType)
	if auditEvent == "" {
		auditEvent = "change.sql_draft.created"
	}
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeAdd, After: changeID},
		{Field: "change.key", Operation: model.AuditChangeAdd, After: changeKey},
		{Field: "change.type", Operation: model.AuditChangeAdd, After: in.ChangeType},
		{Field: "change.executionKind", Operation: model.AuditChangeAdd, After: model.ChangeExecutionKindManagedSQL},
		{Field: "precheck.id", Operation: model.AuditChangeAdd, After: precheckID},
		{Field: "precheck.sqlSha256", Operation: model.AuditChangeAdd, After: precheck.SQLSHA256},
	}
	changes = append(changes, in.ExtraAuditChanges...)
	if in.AuditMachineID != nil && *in.AuditMachineID > 0 {
		if err := insertOperationalMachineAuditTx(ctx, tx, *in.AuditMachineID, resolved.ResourceID, auditEvent, changes); err != nil {
			return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
		}
	} else {
		if err := insertOperationalAuditTx(ctx, tx, in.Requester.ID, resolved.ResourceID, auditEvent, changes); err != nil {
			return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
		}
	}

	createdChg, err := loadChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, err
	}
	savedPrecheck, err := scanChangeSQLPrecheck(tx.QueryRowContext(ctx, `select `+sqlPrecheckSelectCols+` from change_sql_prechecks p where p.id = ?`, precheckID))
	if err != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, fmt.Errorf("reload draft sql precheck: %w", err)
	}
	if createdChg.LatestSQLPrecheck == nil {
		sum := model.ChangeSQLPrecheckSummary{
			ID:                    savedPrecheck.ID,
			Engine:                savedPrecheck.Engine,
			SQLSHA256:             savedPrecheck.SQLSHA256,
			StatementCount:        savedPrecheck.StatementCount,
			RiskLevel:             savedPrecheck.RiskLevel,
			HasCriticalFindings:   savedPrecheck.HasCriticalFindings,
			FindingCount:          len(savedPrecheck.Findings),
			LiveCheckStatus:       savedPrecheck.LiveCheckStatus,
			TargetResourceID:      savedPrecheck.TargetResourceID,
			TargetEnvironmentTier: savedPrecheck.TargetEnvironmentTier,
			DatabaseName:          savedPrecheck.DatabaseName,
			SchemaName:            savedPrecheck.SchemaName,
			SQLPreview:            model.BuildSQLPreview(savedPrecheck.SQLText, model.MaxSQLPrecheckPreviewChars),
			SQLText:               savedPrecheck.SQLText,
			ChangeSpecSHA256:      savedPrecheck.ChangeSpecSHA256,
			CreatedByUserID:       savedPrecheck.CreatedByUserID,
			CreatedByDisplayName:  createdChg.RequesterDisplayName,
			CreatedAt:             savedPrecheck.CreatedAt,
		}
		createdChg.LatestSQLPrecheck = &sum
	}
	return createdChg, savedPrecheck, nil
}

func insertOperationalMachineAuditTx(
	ctx context.Context,
	tx *sql.Tx,
	machinePrincipalID uint64,
	targetResourceID *uint64,
	eventType string,
	changes []model.AuditChange,
) error {
	var encoded any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal %s machine audit changes: %w", eventType, err)
		}
		encoded = string(raw)
	}
	_, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (null, ?, ?, ?, 'succeeded', ?, utc_timestamp())
	`, machinePrincipalID, nullableUint64Ptr(targetResourceID), eventType, encoded)
	if err != nil {
		return fmt.Errorf("insert machine audit event %s: %w", eventType, err)
	}
	return nil
}

var _ service.ManagedSQLDraftStore = (*ChangeRequestRepository)(nil)
