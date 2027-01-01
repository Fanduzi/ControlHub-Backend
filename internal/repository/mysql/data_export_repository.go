package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// DataExportRepository persists governed asynchronous data export tickets and
// ephemeral encrypted ZIP artifacts in MySQL.
type DataExportRepository struct {
	db *sql.DB
}

// NewDataExportRepository constructs a MySQL-backed DataExportRepository.
func NewDataExportRepository(db *sql.DB) *DataExportRepository {
	return &DataExportRepository{db: db}
}

const dataExportSelectCols = `
	d.id, d.target_resource_id, r.display_name, coalesce(env.slug, ''), coalesce(env.tier, ''),
	d.engine, d.database_name, d.schema_name, d.statement_text, d.statement_sha256, d.statement_preview,
	d.spec_sha256, d.format, d.max_rows, d.masking_mode, d.ttl_hours, d.max_downloads, d.reason, d.status,
	d.projected_columns_json, d.masked_columns_json,
	d.requester_user_id, coalesce(req_u.email, ''), coalesce(req_u.display_name, ''),
	d.reviewer_user_id, coalesce(rev_u.email, ''), coalesce(rev_u.display_name, ''),
	d.decision_note,
	d.approved_at, d.rejected_at, d.cancelled_at, d.revoked_at,
	d.started_at, d.completed_at, d.expires_at,
	d.row_count, d.truncated, d.artifact_bytes, coalesce(d.artifact_sha256, ''),
	d.download_count, d.last_downloaded_at,
	d.error_code, d.error_message, d.version, d.created_at, d.updated_at
`

const dataExportBaseJoins = `
	FROM data_export_requests d
	JOIN resources r ON r.id = d.target_resource_id
	LEFT JOIN environments env ON env.id = r.environment_id
	LEFT JOIN users req_u ON req_u.id = d.requester_user_id
	LEFT JOIN users rev_u ON rev_u.id = d.reviewer_user_id
`

func (r *DataExportRepository) CreateWithAudit(ctx context.Context, rec service.DataExportCreateRecord, now time.Time) (model.DataExportTicket, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("begin create data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	resQuery := `
		SELECT COALESCE(r.display_name, ''),
		       r.environment_id,
		       r.archived_at
		  FROM resources r
		 WHERE r.id = ?
	`
	resArgs := []any{rec.TargetResourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		resQuery += " AND (" + pred + ")"
		resArgs = append(resArgs, predArgs...)
	}
	resQuery += ` FOR SHARE OF r`

	var (
		targetDisplayName string
		envID             sql.Null[uint64]
		archivedAt        sql.NullTime
	)
	if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&targetDisplayName, &envID, &archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, service.ErrQueryTargetNotFound
		}
		return model.DataExportTicket{}, fmt.Errorf("lock target resource for data export create: %w", err)
	}
	if archivedAt.Valid {
		return model.DataExportTicket{}, service.ErrQueryTargetNotFound
	}

	var envTierNull sql.NullString
	if envID.Valid {
		if err := tx.QueryRowContext(ctx, `
			SELECT tier
			  FROM environments
			 WHERE id = ?
			 FOR SHARE
		`, envID.V).Scan(&envTierNull); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, fmt.Errorf("lock target environment for data export create: %w", err)
		}
	}
	var envTierPtr *string
	envTierStr := ""
	if envTierNull.Valid {
		if t := strings.ToLower(strings.TrimSpace(envTierNull.String)); t != "" {
			envTierStr = t
			envTierPtr = &t
		}
	}
	if err := service.RequireMFAForProductionTier(ctx, envTierPtr); err != nil {
		return model.DataExportTicket{}, err
	}
	if isProdOrGlobalTier(envTierPtr) && rec.MaxRows > model.MaxDataExportMaxRowsProd {
		return model.DataExportTicket{}, fmt.Errorf("%w: maxRows for production targets must be between 1 and %d", service.ErrValidationFailed, model.MaxDataExportMaxRowsProd)
	}

	projJSON, err := marshalStringSliceJSON(rec.ProjectedColumns)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	maskedJSON, err := marshalStringSliceJSON(rec.MaskedColumns)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	ts := now.UTC().Truncate(time.Microsecond)

	res, err := tx.ExecContext(ctx, `
		INSERT INTO data_export_requests (
			target_resource_id, engine, database_name, schema_name,
			statement_text, statement_sha256, statement_preview, spec_sha256,
			format, max_rows, masking_mode, ttl_hours, max_downloads, reason,
			status, projected_columns_json, masked_columns_json,
			requester_user_id, version, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending_approval', ?, ?, ?, 1, ?, ?)
	`,
		rec.TargetResourceID, rec.Engine, rec.DatabaseName, rec.SchemaName,
		rec.Statement, rec.StatementSHA256, rec.StatementPreview, rec.SpecSHA256,
		rec.Format, rec.MaxRows, rec.MaskingMode, rec.TTLHours, rec.MaxDownloads, rec.Reason,
		projJSON, maskedJSON,
		rec.RequesterUserID, ts, ts,
	)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("insert data export request: %w", err)
	}
	rawID, err := res.LastInsertId()
	if err != nil || rawID <= 0 {
		return model.DataExportTicket{}, fmt.Errorf("data export last insert id: %w", err)
	}
	exportID := uint64(rawID)

	auditChanges := []model.AuditChange{
		{Field: "exportId", Operation: model.AuditChangeAdd, After: exportID},
		{Field: "engine", Operation: model.AuditChangeAdd, After: rec.Engine},
		{Field: "databaseName", Operation: model.AuditChangeAdd, After: rec.DatabaseName},
		{Field: "format", Operation: model.AuditChangeAdd, After: rec.Format},
		{Field: "maxRows", Operation: model.AuditChangeAdd, After: rec.MaxRows},
		{Field: "specSha256", Operation: model.AuditChangeAdd, After: rec.SpecSHA256},
		{Field: "maskedColumnCount", Operation: model.AuditChangeAdd, After: len(rec.MaskedColumns)},
	}
	if err := insertAuditEventWithChanges(ctx, tx, rec.RequesterUserID, rec.TargetResourceID, "data_export.submitted", "succeeded", auditChanges); err != nil {
		return model.DataExportTicket{}, err
	}

	owningTeamID, err := lookupResourceOwningTeamIDTx(ctx, tx, rec.TargetResourceID)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	var requesterName string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(display_name, '') FROM users WHERE id = ? LIMIT 1`, rec.RequesterUserID).Scan(&requesterName); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.DataExportTicket{}, fmt.Errorf("lookup data export requester name: %w", err)
	}

	matchIn := model.ApprovalWorkflowMatchInput{
		TicketKind:            model.ApprovalTicketKindDataExport,
		EnvironmentTier:       envTierPtr,
		HasTargetResource:     true,
		TargetEnvironmentTier: envTierPtr,
		HasPII:                len(rec.MaskedColumns) > 0,
		IsAgentOrigin:         false,
	}
	matchedPolicy, err := matchApprovalWorkflowPolicyTx(ctx, tx, matchIn)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	autoApproved := matchedPolicy != nil &&
		model.IsNonProductionEnvironmentTier(envTierPtr) &&
		matchedPolicy.CanAutoApproveSafely(matchIn)

	var (
		firstStepOrder int
		firstStepLabel string
		totalStages    int
	)
	if autoApproved {
		if _, _, err := materializeApprovalWorkflowStepsTx(ctx, tx, model.ApprovalTicketKindDataExport, exportID, matchedPolicy, true, ts); err != nil {
			return model.DataExportTicket{}, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE data_export_requests
			   SET status = 'approved',
			       reviewer_user_id = NULL,
			       decision_note = ?,
			       approved_at = ?,
			       version = version + 1,
			       updated_at = ?
			 WHERE id = ?
		`, model.ApprovalAutoApprovedDecisionNote, ts, ts, exportID); err != nil {
			return model.DataExportTicket{}, fmt.Errorf("auto-approve data export request: %w", err)
		}
		autoAudit := []model.AuditChange{
			{Field: "exportId", Operation: model.AuditChangeUpdate, After: exportID},
			{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusPendingApproval, After: model.DataExportStatusApproved},
			{Field: "approvalWorkflow.policyId", Operation: model.AuditChangeAdd, After: matchedPolicy.ID},
			{Field: "approvalWorkflow.policyName", Operation: model.AuditChangeAdd, After: matchedPolicy.Name},
			{Field: "approvalWorkflow.autoApproved", Operation: model.AuditChangeAdd, After: true},
		}
		if err := insertAuditEventWithChanges(ctx, tx, rec.RequesterUserID, rec.TargetResourceID, "approval_workflow.auto_approved", "succeeded", autoAudit); err != nil {
			return model.DataExportTicket{}, err
		}
	} else {
		if matchedPolicy != nil && len(matchedPolicy.Stages) > 0 {
			_, stages, mErr := materializeApprovalWorkflowStepsTx(ctx, tx, model.ApprovalTicketKindDataExport, exportID, matchedPolicy, false, ts)
			if mErr != nil {
				return model.DataExportTicket{}, mErr
			}
			if len(stages) > 0 {
				firstStepOrder = stages[0].StageOrder
				if firstStepOrder == 0 {
					firstStepOrder = 1
				}
				firstStepLabel = stages[0].Label
				totalStages = len(stages)
			}
		}
		payloadJSON, err := outbox.MarshalSanitizedDataExportPayload(outbox.DataExportPayloadInput{
			OccurredAt:         ts,
			TicketID:           exportID,
			EntityVersion:      1,
			StepOrder:          firstStepOrder,
			StageLabel:         firstStepLabel,
			TotalStages:        totalStages,
			TargetResourceID:   rec.TargetResourceID,
			TargetName:         targetDisplayName,
			Engine:             rec.Engine,
			DatabaseName:       rec.DatabaseName,
			SchemaName:         rec.SchemaName,
			Format:             rec.Format,
			MaxRows:            rec.MaxRows,
			MaskingMode:        rec.MaskingMode,
			Reason:             rec.Reason,
			Status:             model.DataExportStatusPendingApproval,
			RequesterUserID:    rec.RequesterUserID,
			RequesterName:      requesterName,
			EnvironmentTier:    envTierStr,
			IMApprovalEligible: model.IsNonProductionEnvironmentTier(envTierPtr),
		})
		if err != nil {
			return model.DataExportTicket{}, err
		}
		dedupeKey := fmt.Sprintf("data_export:%d:submitted:v1", exportID)
		if err := insertOutboxEventWithTypeTx(
			ctx, tx,
			model.IMCallbackEntityDataExportTicket,
			model.WebhookEventDataExportSubmitted,
			exportID,
			1,
			dedupeKey,
			owningTeamID,
			payloadJSON,
		); err != nil {
			return model.DataExportTicket{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return model.DataExportTicket{}, fmt.Errorf("commit create data export tx: %w", err)
	}
	return r.getByIDQuery(ctx, r.db, exportID, false)
}

func (r *DataExportRepository) List(ctx context.Context, q model.DataExportListQuery, actorUserID uint64, excludeProduction bool) ([]model.DataExportTicket, int, error) {
	where := make([]string, 0, 5)
	args := make([]any, 0, 8)

	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		where = append(where, "("+pred+")")
		args = append(args, predArgs...)
	}
	if excludeProduction {
		where = append(where, "env.tier IS NOT NULL AND env.tier <> 'production'")
	}
	if q.Status != "" {
		where = append(where, "d.status = ?")
		args = append(args, q.Status)
	}
	if q.TargetResourceID > 0 {
		where = append(where, "d.target_resource_id = ?")
		args = append(args, q.TargetResourceID)
	}
	if q.MineOnly && actorUserID > 0 {
		where = append(where, "d.requester_user_id = ?")
		args = append(args, actorUserID)
	}

	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	countSQL := `SELECT COUNT(*) ` + dataExportBaseJoins + whereSQL
	if err := r.db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count data exports: %w", err)
	}
	if total == 0 {
		return []model.DataExportTicket{}, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	listSQL := `SELECT ` + dataExportSelectCols + dataExportBaseJoins + whereSQL + ` ORDER BY d.created_at DESC, d.id DESC LIMIT ? OFFSET ?`
	listArgs := append(append([]any(nil), args...), q.PageSize, offset)

	rows, err := r.db.QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list data exports: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]model.DataExportTicket, 0)
	for rows.Next() {
		item, err := scanDataExportTicket(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan data export row: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate data exports: %w", err)
	}
	if err := hydrateDataExportApprovalWorkflows(ctx, r.db, items); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func (r *DataExportRepository) GetByID(ctx context.Context, id uint64) (model.DataExportTicket, error) {
	item, err := r.getByIDQuery(ctx, r.db, id, true)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	slice := []model.DataExportTicket{item}
	if err := hydrateDataExportApprovalWorkflows(ctx, r.db, slice); err != nil {
		return model.DataExportTicket{}, err
	}
	return slice[0], nil
}

func hydrateDataExportApprovalWorkflows(ctx context.Context, q sqlQuerier, items []model.DataExportTicket) error {
	if len(items) == 0 {
		return nil
	}
	var actorPtr *service.AuthenticatedUser
	if actor, ok := service.AuthenticatedActorFromContext(ctx); ok {
		a := actor
		actorPtr = &a
	}
	teamByRes, err := lookupResourceOwningTeamIDsBatch(ctx, q, func() []uint64 {
		out := make([]uint64, len(items))
		for i := range items {
			out[i] = items[i].TargetResourceID
		}
		return out
	}())
	if err != nil {
		return err
	}
	metas := make([]ticketApprovalHydrationMeta, len(items))
	for i, t := range items {
		tier := t.TargetTier
		var tierPtr *string
		if tier != "" {
			tierPtr = &tier
		}
		metas[i] = ticketApprovalHydrationMeta{
			TicketID:     t.ID,
			IsPending:    t.Status == model.DataExportStatusPendingApproval,
			RequesterID:  t.RequesterUserID,
			OwningTeamID: teamByRes[t.TargetResourceID],
			EnvTier:      tierPtr,
		}
	}
	progressMap, err := hydrateApprovalWorkflowProgressBatch(ctx, q, model.ApprovalTicketKindDataExport, metas, actorPtr)
	if err != nil {
		return err
	}
	for i := range items {
		if prog, ok := progressMap[items[i].ID]; ok {
			items[i].ApprovalWorkflow = prog
		}
	}
	return nil
}

func lookupResourceOwningTeamIDsBatch(ctx context.Context, q sqlQuerier, resourceIDs []uint64) (map[uint64]*uint64, error) {
	seen := make(map[uint64]struct{}, len(resourceIDs))
	args := make([]any, 0, len(resourceIDs))
	for _, id := range resourceIDs {
		if id == 0 {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			args = append(args, id)
		}
	}
	out := make(map[uint64]*uint64, len(args))
	if len(args) == 0 {
		return out, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT r.id, tm.id
		FROM resources r
		JOIN teams tm ON tm.owner_id = r.owner_id AND tm.archived_at IS NULL
		WHERE r.id IN (`+buildInClause(len(args))+`)
		ORDER BY tm.id ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("batch lookup resource owning teams: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rid, tid uint64
		if err := rows.Scan(&rid, &tid); err != nil {
			return nil, err
		}
		if _, exists := out[rid]; !exists {
			v := tid
			out[rid] = &v
		}
	}
	return out, rows.Err()
}

func (r *DataExportRepository) getByIDQuery(ctx context.Context, q rowQuerier, id uint64, enforceScope bool) (model.DataExportTicket, error) {
	query := `SELECT ` + dataExportSelectCols + dataExportBaseJoins + ` WHERE d.id = ?`
	args := []any{id}
	if enforceScope {
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			query += " AND (" + pred + ")"
			args = append(args, predArgs...)
		}
	}
	item, err := scanDataExportTicket(q.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, service.ErrDataExportNotFound
		}
		return model.DataExportTicket{}, fmt.Errorf("get data export %d: %w", id, err)
	}
	return item, nil
}

func (r *DataExportRepository) ApproveWithAudit(ctx context.Context, actor service.AuthenticatedUser, id uint64, expectedSpecSHA256, note string, stepUpVerified bool, now time.Time) (model.DataExportTicket, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("begin approve data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := r.lockScopedTicketForUpdate(ctx, tx, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	tier := locked.TargetTier
	if err := service.RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}
	if isProdOrGlobalTier(&tier) && !stepUpVerified {
		return model.DataExportTicket{}, service.ErrDataExportStepUpRequired
	}

	owningTeamID, err := lookupResourceOwningTeamIDTx(ctx, tx, locked.TargetResourceID)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindDataExport, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	curStep, nextStep := findCurrentPendingApprovalStep(workflowSteps)
	if curStep == nil {
		if actor.Role != "admin" {
			return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
		}
		if locked.RequesterUserID == actor.ID {
			return model.DataExportTicket{}, service.ErrDataExportSelfApprovalForbidden
		}
		if locked.Status != model.DataExportStatusPendingApproval {
			return model.DataExportTicket{}, service.ErrDataExportConflict
		}
		if locked.SpecSHA256 != expectedSpecSHA256 {
			return model.DataExportTicket{}, service.ErrDataExportConflict
		}
		if err := verifyExpectedWorkflowStepTx(ctx, nil, service.ErrDataExportConflict); err != nil {
			return model.DataExportTicket{}, err
		}
	} else {
		if locked.RequesterUserID == actor.ID {
			return model.DataExportTicket{}, service.ErrDataExportSelfApprovalForbidden
		}
		if locked.Status != model.DataExportStatusPendingApproval {
			return model.DataExportTicket{}, service.ErrDataExportConflict
		}
		if locked.SpecSHA256 != expectedSpecSHA256 {
			return model.DataExportTicket{}, service.ErrDataExportConflict
		}
		if err := verifyExpectedWorkflowStepTx(ctx, curStep, service.ErrDataExportConflict); err != nil {
			return model.DataExportTicket{}, err
		}
		if curStep.RequireDistinctApprover && actorAlreadyApprovedPriorStage(workflowSteps, actor.ID, curStep.StageOrder) {
			return model.DataExportTicket{}, service.ErrDataExportSelfApprovalForbidden
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, actor.ID)
		if err != nil {
			return model.DataExportTicket{}, err
		}
		if !checkStageApproverEligibility(actor, *curStep, owningTeamID, userTeamRoles) {
			return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
		}
	}

	ts := now.UTC().Truncate(time.Microsecond)
	if curStep != nil && nextStep != nil {
		tsStr := formatMySQLUTC(ts)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approval_workflow_steps
			   SET status = 'approved',
			       decided_by_user_id = ?,
			       decided_at = ?,
			       decision_note = ?,
			       updated_at = ?
			 WHERE id = ? AND status = 'pending'
		`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
			return model.DataExportTicket{}, fmt.Errorf("approve data export workflow step: %w", err)
		}
		nextVer := uint64(locked.Version) + 1
		if _, err := tx.ExecContext(ctx, `
			UPDATE data_export_requests
			   SET version = version + 1, updated_at = ?
			 WHERE id = ? AND status = 'pending_approval' AND spec_sha256 = ?
		`, ts, id, expectedSpecSHA256); err != nil {
			return model.DataExportTicket{}, fmt.Errorf("bump data export version on stage approve: %w", err)
		}
		stageAudit := []model.AuditChange{
			{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
			{Field: "approvalWorkflow.stageOrder", Operation: model.AuditChangeUpdate, After: curStep.StageOrder},
			{Field: "approvalWorkflow.stageLabel", Operation: model.AuditChangeAdd, After: curStep.StageLabel},
			{Field: "approvalWorkflow.nextStageOrder", Operation: model.AuditChangeAdd, After: nextStep.StageOrder},
		}
		if err := insertAuditEventWithChanges(ctx, tx, actor.ID, locked.TargetResourceID, "approval_workflow.stage_approved", "succeeded", stageAudit); err != nil {
			return model.DataExportTicket{}, err
		}
		tierStr := locked.TargetTier
		var tierPtr *string
		if tierStr != "" {
			tierPtr = &tierStr
		}
		payloadJSON, err := outbox.MarshalSanitizedDataExportPayload(outbox.DataExportPayloadInput{
			OccurredAt:         ts,
			TicketID:           id,
			EntityVersion:      nextVer,
			StepOrder:          nextStep.StageOrder,
			StageLabel:         nextStep.StageLabel,
			TotalStages:        len(workflowSteps),
			TargetResourceID:   locked.TargetResourceID,
			TargetName:         locked.TargetDisplayName,
			Engine:             locked.Engine,
			DatabaseName:       locked.DatabaseName,
			SchemaName:         locked.SchemaName,
			Format:             locked.Format,
			MaxRows:            locked.MaxRows,
			MaskingMode:        locked.MaskingMode,
			Reason:             locked.Reason,
			Status:             model.DataExportStatusPendingApproval,
			RequesterUserID:    locked.RequesterUserID,
			RequesterName:      locked.RequesterName,
			EnvironmentTier:    tierStr,
			IMApprovalEligible: model.IsNonProductionEnvironmentTier(tierPtr),
		})
		if err != nil {
			return model.DataExportTicket{}, err
		}
		dedupeKey := fmt.Sprintf("data_export:%d:submitted:v%d:s%d", id, nextVer, nextStep.StageOrder)
		if err := insertOutboxEventWithTypeTx(
			ctx, tx,
			model.IMCallbackEntityDataExportTicket,
			model.WebhookEventDataExportSubmitted,
			id,
			nextVer,
			dedupeKey,
			owningTeamID,
			payloadJSON,
		); err != nil {
			return model.DataExportTicket{}, err
		}
		if err := tx.Commit(); err != nil {
			return model.DataExportTicket{}, fmt.Errorf("commit stage approve data export tx: %w", err)
		}
		return r.GetByID(service.WithAuthenticatedActor(ctx, actor), id)
	}

	if curStep != nil {
		tsStr := formatMySQLUTC(ts)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approval_workflow_steps
			   SET status = 'approved',
			       decided_by_user_id = ?,
			       decided_at = ?,
			       decision_note = ?,
			       updated_at = ?
			 WHERE id = ? AND status = 'pending'
		`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
			return model.DataExportTicket{}, fmt.Errorf("approve final data export workflow step: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET status = 'approved',
		       reviewer_user_id = ?,
		       decision_note = ?,
		       approved_at = ?,
		       version = version + 1,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'pending_approval'
		   AND spec_sha256 = ?
		   AND requester_user_id <> ?
	`, actor.ID, note, ts, ts, id, expectedSpecSHA256, actor.ID)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("approve data export: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return model.DataExportTicket{}, service.ErrDataExportConflict
	}

	changes := []model.AuditChange{
		{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusPendingApproval, After: model.DataExportStatusApproved},
		{Field: "specSha256", Operation: model.AuditChangeUpdate, After: expectedSpecSHA256},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actor.ID, locked.TargetResourceID, "data_export.approved", "succeeded", changes); err != nil {
		return model.DataExportTicket{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DataExportTicket{}, fmt.Errorf("commit approve data export tx: %w", err)
	}
	return r.GetByID(ctx, id)
}

func (r *DataExportRepository) RejectWithAudit(ctx context.Context, actor service.AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("begin reject data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := r.lockScopedTicketForUpdate(ctx, tx, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	tier := locked.TargetTier
	if err := service.RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}

	owningTeamID, err := lookupResourceOwningTeamIDTx(ctx, tx, locked.TargetResourceID)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindDataExport, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	curStep, _ := findCurrentPendingApprovalStep(workflowSteps)
	if curStep == nil {
		if actor.Role != "admin" {
			return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
		}
		if locked.RequesterUserID == actor.ID {
			return model.DataExportTicket{}, service.ErrDataExportSelfApprovalForbidden
		}
		if locked.Status != model.DataExportStatusPendingApproval {
			return model.DataExportTicket{}, service.ErrDataExportConflict
		}
		if err := verifyExpectedWorkflowStepTx(ctx, nil, service.ErrDataExportConflict); err != nil {
			return model.DataExportTicket{}, err
		}
	} else {
		if locked.RequesterUserID == actor.ID {
			return model.DataExportTicket{}, service.ErrDataExportSelfApprovalForbidden
		}
		if locked.Status != model.DataExportStatusPendingApproval {
			return model.DataExportTicket{}, service.ErrDataExportConflict
		}
		if err := verifyExpectedWorkflowStepTx(ctx, curStep, service.ErrDataExportConflict); err != nil {
			return model.DataExportTicket{}, err
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, actor.ID)
		if err != nil {
			return model.DataExportTicket{}, err
		}
		if !checkStageApproverEligibility(actor, *curStep, owningTeamID, userTeamRoles) {
			return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
		}
	}

	ts := now.UTC().Truncate(time.Microsecond)
	if curStep != nil {
		tsStr := formatMySQLUTC(ts)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approval_workflow_steps
			   SET status = 'rejected', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
			 WHERE id = ? AND status = 'pending'
		`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
			return model.DataExportTicket{}, fmt.Errorf("reject data export workflow step: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE approval_workflow_steps
			   SET status = 'skipped', decision_note = 'prior_stage_rejected', decided_at = ?, updated_at = ?
			 WHERE ticket_kind = ? AND ticket_id = ? AND workflow_round = ? AND status = 'pending'
		`, tsStr, tsStr, model.ApprovalTicketKindDataExport, id, curStep.WorkflowRound); err != nil {
			return model.DataExportTicket{}, fmt.Errorf("skip remaining data export workflow steps: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET status = 'rejected',
		       reviewer_user_id = ?,
		       decision_note = ?,
		       rejected_at = ?,
		       version = version + 1,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'pending_approval'
		   AND requester_user_id <> ?
	`, actor.ID, note, ts, ts, id, actor.ID)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("reject data export: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return model.DataExportTicket{}, service.ErrDataExportConflict
	}

	changes := []model.AuditChange{
		{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusPendingApproval, After: model.DataExportStatusRejected},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actor.ID, locked.TargetResourceID, "data_export.rejected", "succeeded", changes); err != nil {
		return model.DataExportTicket{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DataExportTicket{}, fmt.Errorf("commit reject data export tx: %w", err)
	}
	return r.GetByID(ctx, id)
}

func (r *DataExportRepository) CancelWithAudit(ctx context.Context, actor service.AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("begin cancel data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := r.lockScopedTicketForUpdate(ctx, tx, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	tier := locked.TargetTier
	if err := service.RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}
	if actor.Role != "admin" && locked.RequesterUserID != actor.ID {
		return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
	}
	if locked.Status != model.DataExportStatusPendingApproval && locked.Status != model.DataExportStatusApproved {
		return model.DataExportTicket{}, service.ErrDataExportConflict
	}

	ts := now.UTC().Truncate(time.Microsecond)
	if err := skipPendingApprovalStepsTx(ctx, tx, model.ApprovalTicketKindDataExport, id, "data_export_cancelled", ts); err != nil {
		return model.DataExportTicket{}, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET status = 'cancelled',
		       decision_note = CASE WHEN ? <> '' THEN ? ELSE decision_note END,
		       cancelled_at = ?,
		       version = version + 1,
		       updated_at = ?
		 WHERE id = ?
		   AND status IN ('pending_approval', 'approved')
	`, note, note, ts, ts, id)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("cancel data export: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return model.DataExportTicket{}, service.ErrDataExportConflict
	}

	changes := []model.AuditChange{
		{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: locked.Status, After: model.DataExportStatusCancelled},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actor.ID, locked.TargetResourceID, "data_export.cancelled", "succeeded", changes); err != nil {
		return model.DataExportTicket{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DataExportTicket{}, fmt.Errorf("commit cancel data export tx: %w", err)
	}
	return r.GetByID(ctx, id)
}

func (r *DataExportRepository) RevokeWithAudit(ctx context.Context, actor service.AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("begin revoke data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := r.lockScopedTicketForUpdate(ctx, tx, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	tier := locked.TargetTier
	if err := service.RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}
	if actor.Role != "admin" && locked.RequesterUserID != actor.ID {
		return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
	}
	if locked.Status != model.DataExportStatusReady {
		return model.DataExportTicket{}, service.ErrDataExportConflict
	}

	ts := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET status = 'revoked',
		       decision_note = CASE WHEN ? <> '' THEN ? ELSE decision_note END,
		       revoked_at = ?,
		       version = version + 1,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'ready'
	`, note, note, ts, ts, id)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("revoke data export: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return model.DataExportTicket{}, service.ErrDataExportConflict
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM data_export_artifacts WHERE export_id = ?`, id); err != nil {
		return model.DataExportTicket{}, fmt.Errorf("purge revoked data export artifact: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusReady, After: model.DataExportStatusRevoked},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actor.ID, locked.TargetResourceID, "data_export.revoked", "succeeded", changes); err != nil {
		return model.DataExportTicket{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DataExportTicket{}, fmt.Errorf("commit revoke data export tx: %w", err)
	}
	return r.GetByID(ctx, id)
}

func (r *DataExportRepository) ConsumeDownloadWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	now time.Time,
	decryptFn service.DataExportArtifactDecryptFunc,
) (model.DataExportTicket, []byte, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DataExportTicket{}, nil, fmt.Errorf("begin download data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := r.lockScopedTicketForUpdate(ctx, tx, id)
	if err != nil {
		return model.DataExportTicket{}, nil, err
	}
	tier := locked.TargetTier
	if err := service.RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, nil, err
	}
	if locked.RequesterUserID != actor.ID {
		return model.DataExportTicket{}, nil, service.ErrQueryCredentialForbidden
	}
	if locked.Status != model.DataExportStatusReady {
		return model.DataExportTicket{}, nil, service.ErrDataExportConflict
	}

	ts := now.UTC().Truncate(time.Microsecond)
	if locked.ExpiresAt != nil && !locked.ExpiresAt.After(ts) {
		// Opportunistically mark expired & hard-delete artifact row so expired bytes never linger.
		// Check every write and commit so a partial failure rolls back and stays retryable by sweep.
		if _, err := tx.ExecContext(ctx, `
			UPDATE data_export_requests
			   SET status = 'expired', version = version + 1, updated_at = ?
			 WHERE id = ? AND status = 'ready'
		`, ts, id); err != nil {
			return model.DataExportTicket{}, nil, fmt.Errorf("mark expired data export %d: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM data_export_artifacts WHERE export_id = ?`, id); err != nil {
			return model.DataExportTicket{}, nil, fmt.Errorf("purge expired data export artifact %d: %w", id, err)
		}
		if err := tx.Commit(); err != nil {
			return model.DataExportTicket{}, nil, fmt.Errorf("commit expired data export %d: %w", id, err)
		}
		return model.DataExportTicket{}, nil, fmt.Errorf("%w: data export artifact has expired", service.ErrDataExportConflict)
	}
	if locked.DownloadCount >= locked.MaxDownloads {
		return model.DataExportTicket{}, nil, service.ErrDataExportConflict
	}

	var (
		ciphertext     []byte
		artifactSHA256 string
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT ciphertext, artifact_sha256
		  FROM data_export_artifacts
		 WHERE export_id = ?
		 FOR UPDATE
	`, id).Scan(&ciphertext, &artifactSHA256); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, nil, service.ErrDataExportConflict
		}
		return model.DataExportTicket{}, nil, fmt.Errorf("read data export artifact: %w", err)
	}

	// Decrypt and verify integrity BEFORE burning download quota.
	plainZIP, err := decryptFn(ctx, id, artifactSHA256, ciphertext)
	if err != nil {
		return model.DataExportTicket{}, nil, err
	}

	newCount := locked.DownloadCount + 1
	newStatus := model.DataExportStatusReady
	if newCount >= locked.MaxDownloads {
		newStatus = model.DataExportStatusConsumed
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET download_count = download_count + 1,
		       last_downloaded_at = ?,
		       status = ?,
		       version = version + 1,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'ready'
		   AND download_count < max_downloads
	`, ts, newStatus, ts, id)
	if err != nil {
		return model.DataExportTicket{}, nil, fmt.Errorf("consume download quota: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return model.DataExportTicket{}, nil, service.ErrDataExportConflict
	}

	if newStatus == model.DataExportStatusConsumed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM data_export_artifacts WHERE export_id = ?`, id); err != nil {
			return model.DataExportTicket{}, nil, fmt.Errorf("purge consumed data export artifact: %w", err)
		}
	}

	changes := []model.AuditChange{
		{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "downloadCount", Operation: model.AuditChangeUpdate, Before: locked.DownloadCount, After: newCount},
		{Field: "artifactSha256", Operation: model.AuditChangeUpdate, After: artifactSHA256},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusReady, After: newStatus},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actor.ID, locked.TargetResourceID, "data_export.downloaded", "succeeded", changes); err != nil {
		return model.DataExportTicket{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return model.DataExportTicket{}, nil, fmt.Errorf("commit download data export tx: %w", err)
	}

	locked.DownloadCount = newCount
	locked.LastDownloadedAt = &ts
	locked.Status = newStatus
	locked.Version++
	locked.UpdatedAt = ts
	return locked, plainZIP, nil
}

// --- HA Worker Methods ---

func (r *DataExportRepository) ClaimNextApproved(ctx context.Context, workerID string, leaseTTL time.Duration, now time.Time) (model.DataExportTicket, bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.DataExportTicket{}, false, fmt.Errorf("begin claim data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Claim earliest approved ticket whose target_resource_id has no currently running export.
	var (
		id               uint64
		targetResourceID uint64
	)
	err = tx.QueryRowContext(ctx, `
		SELECT d.id, d.target_resource_id
		  FROM data_export_requests d
		 WHERE d.status = 'approved'
		   AND NOT EXISTS (
		       SELECT 1
		         FROM data_export_requests run_d
		        WHERE run_d.target_resource_id = d.target_resource_id
		          AND run_d.status = 'running'
		   )
		 ORDER BY d.approved_at ASC, d.id ASC
		 LIMIT 1
		 FOR UPDATE SKIP LOCKED
	`).Scan(&id, &targetResourceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, false, nil
		}
		return model.DataExportTicket{}, false, fmt.Errorf("select next approved data export: %w", err)
	}

	// Serialize per-target claims on the existing resources row using
	// FOR UPDATE SKIP LOCKED so max-1-running-per-target holds under BOTH
	// REPEATABLE READ and READ COMMITTED without blocking other targets.
	var lockedTargetID uint64
	if err := tx.QueryRowContext(ctx, `
		SELECT id
		  FROM resources
		 WHERE id = ?
		 FOR UPDATE SKIP LOCKED
	`, targetResourceID).Scan(&lockedTargetID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, false, nil
		}
		return model.DataExportTicket{}, false, fmt.Errorf("lock target resource %d for data export claim: %w", targetResourceID, err)
	}

	var runningCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM data_export_requests
		 WHERE target_resource_id = ?
		   AND status = 'running'
		 FOR UPDATE
	`, targetResourceID).Scan(&runningCount); err != nil {
		return model.DataExportTicket{}, false, fmt.Errorf("check running data exports for target %d: %w", targetResourceID, err)
	}
	if runningCount > 0 {
		return model.DataExportTicket{}, false, nil
	}

	ts := now.UTC().Truncate(time.Microsecond)
	leaseUntil := ts.Add(leaseTTL)
	res, err := tx.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET status = 'running',
		       started_at = COALESCE(started_at, ?),
		       lease_owner = ?,
		       lease_expires_at = ?,
		       version = version + 1,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'approved'
	`, ts, workerID, leaseUntil, ts, id)
	if err != nil {
		return model.DataExportTicket{}, false, fmt.Errorf("claim data export %d: %w", id, err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return model.DataExportTicket{}, false, nil
	}

	ticket, err := r.getByIDQuery(ctx, tx, id, false)
	if err != nil {
		return model.DataExportTicket{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return model.DataExportTicket{}, false, fmt.Errorf("commit claim data export tx: %w", err)
	}
	return ticket, true, nil
}

func (r *DataExportRepository) RenewLease(ctx context.Context, id uint64, workerID string, leaseTTL time.Duration, now time.Time) (bool, error) {
	ts := now.UTC().Truncate(time.Microsecond)
	leaseUntil := ts.Add(leaseTTL)
	res, err := r.db.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET lease_expires_at = ?, updated_at = ?
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
	`, leaseUntil, ts, id, workerID)
	if err != nil {
		return false, fmt.Errorf("renew data export lease %d: %w", id, err)
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

func (r *DataExportRepository) CompleteWithArtifact(
	ctx context.Context,
	id uint64,
	workerID string,
	keyID string,
	ciphertext []byte,
	artifactSHA256 string,
	plaintextBytes int,
	rowCount uint64,
	truncated bool,
	projectedCols []string,
	maskedCols []string,
	now time.Time,
) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin complete data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		targetResourceID uint64
		requesterUserID  uint64
		ttlHours         int
	)
	err = tx.QueryRowContext(ctx, `
		SELECT target_resource_id, requester_user_id, ttl_hours
		  FROM data_export_requests
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
		 FOR UPDATE
	`, id, workerID).Scan(&targetResourceID, &requesterUserID, &ttlHours)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock running data export %d: %w", id, err)
	}

	ts := now.UTC().Truncate(time.Microsecond)
	expiresAt := ts.Add(time.Duration(ttlHours) * time.Hour)
	projJSON, err := marshalStringSliceJSON(projectedCols)
	if err != nil {
		return false, err
	}
	maskedJSON, err := marshalStringSliceJSON(maskedCols)
	if err != nil {
		return false, err
	}
	truncFlag := 0
	if truncated {
		truncFlag = 1
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO data_export_artifacts (export_id, key_id, ciphertext, artifact_sha256, plaintext_bytes, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			key_id = VALUES(key_id),
			ciphertext = VALUES(ciphertext),
			artifact_sha256 = VALUES(artifact_sha256),
			plaintext_bytes = VALUES(plaintext_bytes),
			created_at = VALUES(created_at)
	`, id, keyID, ciphertext, artifactSHA256, plaintextBytes, ts); err != nil {
		return false, fmt.Errorf("store data export artifact %d: %w", id, err)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET status = 'ready',
		       completed_at = ?,
		       expires_at = ?,
		       lease_owner = NULL,
		       lease_expires_at = NULL,
		       row_count = ?,
		       truncated = ?,
		       artifact_bytes = ?,
		       artifact_sha256 = ?,
		       projected_columns_json = ?,
		       masked_columns_json = ?,
		       error_code = '',
		       error_message = '',
		       version = version + 1,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
	`, ts, expiresAt, rowCount, truncFlag, plaintextBytes, artifactSHA256, projJSON, maskedJSON, ts, id, workerID)
	if err != nil {
		return false, fmt.Errorf("mark data export ready %d: %w", id, err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return false, nil
	}

	changes := []model.AuditChange{
		{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusRunning, After: model.DataExportStatusReady},
		{Field: "requesterUserId", Operation: model.AuditChangeUpdate, After: requesterUserID},
		{Field: "workerId", Operation: model.AuditChangeUpdate, After: workerID},
		{Field: "rowCount", Operation: model.AuditChangeUpdate, After: rowCount},
		{Field: "artifactBytes", Operation: model.AuditChangeUpdate, After: plaintextBytes},
		{Field: "artifactSha256", Operation: model.AuditChangeUpdate, After: artifactSHA256},
	}
	if err := insertAuditEventWithChanges(ctx, tx, 0, targetResourceID, "data_export.ready", "succeeded", changes); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit complete data export tx: %w", err)
	}
	return true, nil
}

func (r *DataExportRepository) FailRunning(ctx context.Context, id uint64, workerID, errorCode, errorMessage string, now time.Time) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin fail data export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		targetResourceID uint64
		requesterUserID  uint64
	)
	err = tx.QueryRowContext(ctx, `
		SELECT target_resource_id, requester_user_id
		  FROM data_export_requests
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
		 FOR UPDATE
	`, id, workerID).Scan(&targetResourceID, &requesterUserID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock running data export %d for failure: %w", id, err)
	}

	ts := now.UTC().Truncate(time.Microsecond)
	if len(errorCode) > 64 {
		errorCode = errorCode[:64]
	}
	if len(errorMessage) > 512 {
		errorMessage = errorMessage[:512]
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE data_export_requests
		   SET status = 'failed',
		       completed_at = ?,
		       lease_owner = NULL,
		       lease_expires_at = NULL,
		       error_code = ?,
		       error_message = ?,
		       version = version + 1,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
	`, ts, errorCode, errorMessage, ts, id, workerID)
	if err != nil {
		return false, fmt.Errorf("mark data export failed %d: %w", id, err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM data_export_artifacts WHERE export_id = ?`, id); err != nil {
		return false, fmt.Errorf("cleanup failed data export artifact %d: %w", id, err)
	}

	changes := []model.AuditChange{
		{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusRunning, After: model.DataExportStatusFailed},
		{Field: "requesterUserId", Operation: model.AuditChangeUpdate, After: requesterUserID},
		{Field: "workerId", Operation: model.AuditChangeUpdate, After: workerID},
		{Field: "errorCode", Operation: model.AuditChangeUpdate, After: errorCode},
	}
	if err := insertAuditEventWithChanges(ctx, tx, 0, targetResourceID, "data_export.failed", "failed", changes); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit fail data export tx: %w", err)
	}
	return true, nil
}

func (r *DataExportRepository) SweepExpiredArtifacts(ctx context.Context, now time.Time) ([]string, error) {
	ts := now.UTC().Truncate(time.Microsecond)
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin sweep expired data exports tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, engine
		  FROM data_export_requests
		 WHERE status = 'ready'
		   AND expires_at IS NOT NULL
		   AND expires_at <= ?
		 ORDER BY expires_at ASC, id ASC
		 LIMIT 100
		 FOR UPDATE SKIP LOCKED
	`, ts)
	if err != nil {
		return nil, fmt.Errorf("query expired data exports: %w", err)
	}
	type expiredRow struct {
		id     uint64
		engine string
	}
	var batch []expiredRow
	for rows.Next() {
		var er expiredRow
		if err := rows.Scan(&er.id, &er.engine); err != nil {
			_ = rows.Close()
			return nil, err
		}
		batch = append(batch, er)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(batch) == 0 {
		return nil, nil
	}

	engines := make([]string, 0, len(batch))
	for _, er := range batch {
		if _, err := tx.ExecContext(ctx, `
			UPDATE data_export_requests
			   SET status = 'expired', version = version + 1, updated_at = ?
			 WHERE id = ? AND status = 'ready'
		`, ts, er.id); err != nil {
			return nil, fmt.Errorf("expire data export %d: %w", er.id, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM data_export_artifacts WHERE export_id = ?`, er.id); err != nil {
			return nil, fmt.Errorf("delete expired artifact %d: %w", er.id, err)
		}
		engines = append(engines, er.engine)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit sweep expired data exports: %w", err)
	}
	return engines, nil
}

func (r *DataExportRepository) SweepExpiredRunningLeases(ctx context.Context, now time.Time) ([]string, error) {
	ts := now.UTC().Truncate(time.Microsecond)
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin sweep stale data export leases tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, engine, target_resource_id, requester_user_id, COALESCE(lease_owner, '')
		  FROM data_export_requests
		 WHERE status = 'running'
		   AND lease_expires_at IS NOT NULL
		   AND lease_expires_at <= ?
		 ORDER BY lease_expires_at ASC, id ASC
		 LIMIT 100
		 FOR UPDATE SKIP LOCKED
	`, ts)
	if err != nil {
		return nil, fmt.Errorf("query stale data export leases: %w", err)
	}
	type staleRow struct {
		id               uint64
		engine           string
		targetResourceID uint64
		requesterUserID  uint64
		leaseOwner       string
	}
	var batch []staleRow
	for rows.Next() {
		var sr staleRow
		if err := rows.Scan(&sr.id, &sr.engine, &sr.targetResourceID, &sr.requesterUserID, &sr.leaseOwner); err != nil {
			_ = rows.Close()
			return nil, err
		}
		batch = append(batch, sr)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(batch) == 0 {
		return nil, nil
	}

	engines := make([]string, 0, len(batch))
	for _, sr := range batch {
		if _, err := tx.ExecContext(ctx, `
			UPDATE data_export_requests
			   SET status = 'failed',
			       completed_at = ?,
			       lease_owner = NULL,
			       lease_expires_at = NULL,
			       error_code = 'query_timeout',
			       error_message = 'export worker lease expired before completion',
			       version = version + 1,
			       updated_at = ?
			 WHERE id = ? AND status = 'running'
		`, ts, ts, sr.id); err != nil {
			return nil, fmt.Errorf("reap stale data export %d: %w", sr.id, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM data_export_artifacts WHERE export_id = ?`, sr.id); err != nil {
			return nil, fmt.Errorf("delete stale artifact %d: %w", sr.id, err)
		}
		changes := []model.AuditChange{
			{Field: "exportId", Operation: model.AuditChangeUpdate, After: sr.id},
			{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusRunning, After: model.DataExportStatusFailed},
			{Field: "requesterUserId", Operation: model.AuditChangeUpdate, After: sr.requesterUserID},
			{Field: "workerId", Operation: model.AuditChangeUpdate, After: sr.leaseOwner},
			{Field: "errorCode", Operation: model.AuditChangeUpdate, After: "query_timeout"},
		}
		if err := insertAuditEventWithChanges(ctx, tx, 0, sr.targetResourceID, "data_export.failed", "failed", changes); err != nil {
			return nil, err
		}
		engines = append(engines, sr.engine)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit sweep stale data export leases: %w", err)
	}
	return engines, nil
}

func (r *DataExportRepository) lockScopedTicketForUpdate(ctx context.Context, tx *sql.Tx, id uint64) (model.DataExportTicket, error) {
	query := `SELECT ` + dataExportSelectCols + dataExportBaseJoins + ` WHERE d.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += ` FOR UPDATE OF d`
	item, err := scanDataExportTicket(tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, service.ErrDataExportNotFound
		}
		return model.DataExportTicket{}, fmt.Errorf("lock data export %d: %w", id, err)
	}

	// Lock order: data_export_requests (FOR UPDATE) -> resources (FOR SHARE OF r)
	// -> environments (FOR SHARE). Re-reads committed target scope & tier under
	// READ COMMITTED so concurrent UpdateResourceWithAudit promotions cannot
	// race past MFA or Step-Up TOTP enforcement.
	resQuery := `
		SELECT r.environment_id, r.archived_at, COALESCE(r.display_name, '')
		  FROM resources r
		 WHERE r.id = ?
	`
	resArgs := []any{item.TargetResourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		resQuery += " AND (" + pred + ")"
		resArgs = append(resArgs, predArgs...)
	}
	resQuery += ` FOR SHARE OF r`

	var (
		envID             sql.Null[uint64]
		archivedAt        sql.NullTime
		targetDisplayName string
	)
	if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&envID, &archivedAt, &targetDisplayName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, service.ErrDataExportNotFound
		}
		return model.DataExportTicket{}, fmt.Errorf("lock target resource %d for data export %d: %w", item.TargetResourceID, id, err)
	}
	if archivedAt.Valid {
		return model.DataExportTicket{}, service.ErrDataExportNotFound
	}

	var (
		envSlug string
		envTier string
	)
	if envID.Valid {
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(slug, ''), COALESCE(tier, '')
			  FROM environments
			 WHERE id = ?
			 FOR SHARE
		`, envID.V).Scan(&envSlug, &envTier); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return model.DataExportTicket{}, fmt.Errorf("lock target environment %d for data export %d: %w", envID.V, id, err)
		}
	}
	item.TargetDisplayName = targetDisplayName
	item.TargetEnvironment = strings.TrimSpace(envSlug)
	item.TargetTier = strings.ToLower(strings.TrimSpace(envTier))
	return item, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanDataExportTicket(row rowScanner) (model.DataExportTicket, error) {
	var (
		t              model.DataExportTicket
		projRaw        sql.NullString
		maskedRaw      sql.NullString
		reviewerID     sql.Null[uint64]
		approvedAt     sql.NullTime
		rejectedAt     sql.NullTime
		cancelledAt    sql.NullTime
		revokedAt      sql.NullTime
		startedAt      sql.NullTime
		completedAt    sql.NullTime
		expiresAt      sql.NullTime
		lastDownloadAt sql.NullTime
		truncatedInt   int
	)
	err := row.Scan(
		&t.ID, &t.TargetResourceID, &t.TargetDisplayName, &t.TargetEnvironment, &t.TargetTier,
		&t.Engine, &t.DatabaseName, &t.SchemaName, &t.Statement, &t.StatementSHA256, &t.StatementPreview,
		&t.SpecSHA256, &t.Format, &t.MaxRows, &t.MaskingMode, &t.TTLHours, &t.MaxDownloads, &t.Reason, &t.Status,
		&projRaw, &maskedRaw,
		&t.RequesterUserID, &t.RequesterEmail, &t.RequesterName,
		&reviewerID, &t.ReviewerEmail, &t.ReviewerName,
		&t.DecisionNote,
		&approvedAt, &rejectedAt, &cancelledAt, &revokedAt,
		&startedAt, &completedAt, &expiresAt,
		&t.RowCount, &truncatedInt, &t.ArtifactBytes, &t.ArtifactSHA256,
		&t.DownloadCount, &lastDownloadAt,
		&t.ErrorCode, &t.ErrorMessage, &t.Version, &t.CreatedAt, &t.UpdatedAt,
	)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	t.Truncated = truncatedInt != 0
	t.ReviewerUserID = nullUint64ToPtr(reviewerID)
	t.ApprovedAt = nullTimeToPtr(approvedAt)
	t.RejectedAt = nullTimeToPtr(rejectedAt)
	t.CancelledAt = nullTimeToPtr(cancelledAt)
	t.RevokedAt = nullTimeToPtr(revokedAt)
	t.StartedAt = nullTimeToPtr(startedAt)
	t.CompletedAt = nullTimeToPtr(completedAt)
	t.ExpiresAt = nullTimeToPtr(expiresAt)
	t.LastDownloadedAt = nullTimeToPtr(lastDownloadAt)
	t.CreatedAt = t.CreatedAt.UTC()
	t.UpdatedAt = t.UpdatedAt.UTC()
	t.ProjectedColumns = unmarshalStringSliceJSON(projRaw)
	t.MaskedColumns = unmarshalStringSliceJSON(maskedRaw)
	return t, nil
}

func marshalStringSliceJSON(items []string) (string, error) {
	if items == nil {
		items = []string{}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("marshal string slice json: %w", err)
	}
	return string(b), nil
}

func unmarshalStringSliceJSON(raw sql.NullString) []string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw.String), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}
