package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqlexec"
)

// SQLExecPlanRepository persists append-only immutable change_sql_execution_plans
// rows scoped to governed change requests.
type SQLExecPlanRepository struct {
	db *sql.DB
}

// NewSQLExecPlanRepository constructs a MySQL-backed SQLExecPlanRepository.
func NewSQLExecPlanRepository(db *sql.DB) *SQLExecPlanRepository {
	return &SQLExecPlanRepository{db: db}
}

const sqlExecPlanSelectCols = `
	p.id, p.change_request_id, p.precheck_id, p.change_spec_sha256,
	p.original_sql_sha256, p.plan_sha256, p.physical_engine, p.server_flavor,
	p.engine_version, p.target_resource_id, p.target_environment_tier,
	p.database_name, p.schema_name, p.exec_credential_id,
	p.exec_credential_policy_version, p.execution_mode,
	p.rendered_steps_json, p.bounds_json, p.external_audit_json,
	p.created_by_user_id, date_format(p.created_at, '%Y-%m-%d %H:%i:%s.%f')
`

func (r *SQLExecPlanRepository) GetPlanCompileParent(
	ctx context.Context,
	changeID uint64,
	explicitPrecheckID *uint64,
) (service.SQLExecPlanCompileParent, error) {
	query := `
		select c.id, c.change_type, c.status, lower(hex(c.spec_sha256)), c.resource_id,
		       c.scope_environment_id, c.scope_owner_id, e.tier
		from change_requests c
		left join environments e on e.id = c.scope_environment_id
		where c.id = ?
	`
	args := []any{changeID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	var (
		out     service.SQLExecPlanCompileParent
		resID   sql.Null[uint64]
		envID   sql.Null[uint64]
		ownerID sql.Null[uint64]
		envTier sql.NullString
	)
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(
		&out.ChangeID, &out.ChangeType, &out.ChangeStatus, &out.ChangeSpecSHA256, &resID, &envID, &ownerID, &envTier,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.SQLExecPlanCompileParent{}, service.ErrChangeRequestNotFound
		}
		return service.SQLExecPlanCompileParent{}, fmt.Errorf("get plan compile parent: %w", err)
	}
	out.ChangeResourceID = nullUint64ToPtr(resID)
	out.ScopeEnvironmentID = nullUint64ToPtr(envID)
	out.ScopeOwnerID = nullUint64ToPtr(ownerID)
	out.EnvironmentTier = nullStringToPtr(envTier)

	if explicitPrecheckID != nil {
		p, err := scanChangeSQLPrecheck(r.db.QueryRowContext(ctx, `
			select `+sqlPrecheckSelectCols+`
			from change_sql_prechecks p
			where p.change_request_id = ? and p.id = ?
		`, changeID, *explicitPrecheckID))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return service.SQLExecPlanCompileParent{}, service.ErrSQLPrecheckNotFound
			}
			return service.SQLExecPlanCompileParent{}, fmt.Errorf("load explicit sql precheck: %w", err)
		}
		out.Precheck = &p
	} else {
		p, err := scanChangeSQLPrecheck(r.db.QueryRowContext(ctx, `
			select `+sqlPrecheckSelectCols+`
			from change_sql_prechecks p
			where p.change_request_id = ?
			order by p.id desc
			limit 1
		`, changeID))
		if err == nil {
			out.Precheck = &p
		} else if !errors.Is(err, sql.ErrNoRows) {
			return service.SQLExecPlanCompileParent{}, fmt.Errorf("load latest sql precheck: %w", err)
		}
	}
	return out, nil
}

func (r *SQLExecPlanRepository) ValidatePlanTargetBinding(
	ctx context.Context,
	parent service.SQLExecPlanCompileParent,
	targetResourceID uint64,
) error {
	return validatePrecheckTargetBindingQ(
		ctx, r.db,
		parent.ChangeResourceID, parent.ScopeEnvironmentID, parent.ScopeOwnerID, parent.EnvironmentTier,
		targetResourceID,
	)
}

func (r *SQLExecPlanRepository) ListExecutionPlans(
	ctx context.Context,
	changeID uint64,
	page, pageSize int,
) ([]model.ChangeSQLExecutionPlan, int, *string, error) {
	parentQuery := `
		select e.tier
		from change_requests c
		left join environments e on e.id = c.scope_environment_id
		where c.id = ?
	`
	parentArgs := []any{changeID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		parentQuery += " and (" + pred + ")"
		parentArgs = append(parentArgs, predArgs...)
	}
	var parentTier sql.NullString
	if err := r.db.QueryRowContext(ctx, parentQuery, parentArgs...).Scan(&parentTier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, nil, service.ErrChangeRequestNotFound
		}
		return nil, 0, nil, fmt.Errorf("verify change request for plan list: %w", err)
	}

	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) from change_sql_execution_plans where change_request_id = ?`, changeID).Scan(&total); err != nil {
		return nil, 0, nil, fmt.Errorf("count execution plans: %w", err)
	}
	if total == 0 {
		return []model.ChangeSQLExecutionPlan{}, 0, nullStringToPtr(parentTier), nil
	}

	offset := (page - 1) * pageSize
	rows, err := r.db.QueryContext(ctx, `
		select `+sqlExecPlanSelectCols+`
		from change_sql_execution_plans p
		where p.change_request_id = ?
		order by p.id desc
		limit ? offset ?
	`, changeID, pageSize, offset)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("list execution plans: %w", err)
	}
	defer rows.Close()

	items := make([]model.ChangeSQLExecutionPlan, 0, min(pageSize, total))
	for rows.Next() {
		item, scanErr := scanSQLExecPlan(rows)
		if scanErr != nil {
			return nil, 0, nil, scanErr
		}
		items = append(items, item)
	}
	return items, total, nullStringToPtr(parentTier), rows.Err()
}

func (r *SQLExecPlanRepository) SaveExecutionPlanWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	in service.SQLExecPlanSaveInput,
) (model.ChangeSQLExecutionPlan, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("begin save sql execution plan tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	if cur.Status != model.ChangeStatusDraft {
		return model.ChangeSQLExecutionPlan{}, service.ErrChangeInvalidTransition
	}
	if cur.ChangeType != model.ChangeTypeDatabaseDML && cur.ChangeType != model.ChangeTypeDatabaseDDL {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: execution plans require changeType database_dml or database_ddl", service.ErrValidationFailed)
	}
	if cur.SpecSHA256 != in.ExpectedChangeSpecSHA256 {
		return model.ChangeSQLExecutionPlan{}, service.ErrChangeSpecChanged
	}
	if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	targetTier := in.TargetEnvironmentTier
	if err := service.RequireMFAForProductionTier(ctx, &targetTier); err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	if err := validatePrecheckTargetBindingQ(ctx, tx, cur.ResourceID, cur.ScopeEnvironmentID, cur.ScopeOwnerID, cur.EnvironmentTier, in.TargetResourceID); err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}

	// Verify execution credential is still enabled and unchanged under FOR SHARE.
	var (
		credEnabled   int
		credPolicyVer uint64
		credResID     uint64
	)
	if err := tx.QueryRowContext(ctx, `
		select enabled, policy_version, resource_id
		from db_execution_credentials
		where id = ?
		for share
	`, in.ExecCredentialID).Scan(&credEnabled, &credPolicyVer, &credResID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeSQLExecutionPlan{}, service.ErrDBExecCredentialNotFound
		}
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("lock execution credential: %w", err)
	}
	if credEnabled == 0 || credPolicyVer != in.ExecCredentialPolicyVersion || credResID != in.TargetResourceID {
		return model.ChangeSQLExecutionPlan{}, service.ErrSQLExecPlanMismatch
	}

	dbNowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	dbNowStr := formatMySQLUTC(dbNowUTC)

	precheckID := in.PrecheckID
	if in.AutoPrecheck != nil {
		storedEngine, impactArg, sErr := preparePrecheckStorage(in.AutoPrecheck.Engine, in.AutoPrecheck.ImpactJSON)
		if sErr != nil {
			return model.ChangeSQLExecutionPlan{}, sErr
		}
		pRes, pErr := tx.ExecContext(ctx, `
			insert into change_sql_prechecks (
				change_request_id, change_spec_sha256, engine,
				target_resource_id, target_environment_tier, database_name, schema_name,
				sql_text, sql_sha256, statement_count, risk_level,
				has_critical_findings, findings_truncated, findings_json,
				live_check_status, impact_json, created_by_user_id, created_at
			) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, cur.ID, cur.SpecSHA256, storedEngine,
			nullableUint64Ptr(in.AutoPrecheck.TargetResourceID), nullableStringPtr(in.AutoPrecheck.TargetEnvironmentTier),
			in.AutoPrecheck.DatabaseName, in.AutoPrecheck.SchemaName,
			in.AutoPrecheck.SQLText, in.AutoPrecheck.SQLSHA256, in.AutoPrecheck.StatementCount, in.AutoPrecheck.RiskLevel,
			boolToTinyInt(in.AutoPrecheck.HasCriticalFindings), boolToTinyInt(in.AutoPrecheck.FindingsTruncated), string(in.AutoPrecheck.FindingsJSON),
			in.AutoPrecheck.LiveCheckStatus, impactArg, actor.ID, dbNowStr)
		if pErr != nil {
			return model.ChangeSQLExecutionPlan{}, fmt.Errorf("insert auto sql precheck: %w", pErr)
		}
		pid64, pErr := pRes.LastInsertId()
		if pErr != nil {
			return model.ChangeSQLExecutionPlan{}, pErr
		}
		precheckID = uint64(pid64)
	} else {
		var pSpecSHA, pSQLSHA string
		if err := tx.QueryRowContext(ctx, `
			select change_spec_sha256, sql_sha256
			from change_sql_prechecks
			where id = ? and change_request_id = ?
			for share
		`, precheckID, cur.ID).Scan(&pSpecSHA, &pSQLSHA); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.ChangeSQLExecutionPlan{}, service.ErrSQLPrecheckNotFound
			}
			return model.ChangeSQLExecutionPlan{}, err
		}
		if pSpecSHA != cur.SpecSHA256 || pSQLSHA != in.OriginalSQLSHA256 {
			return model.ChangeSQLExecutionPlan{}, service.ErrSQLExecPlanMismatch
		}
	}

	planSHA := sqlexec.ComputePlanSHA256(sqlexec.PlanHashInput{
		ChangeRequestID:             cur.ID,
		PrecheckID:                  precheckID,
		ChangeSpecSHA256:            cur.SpecSHA256,
		OriginalSQLSHA256:           in.OriginalSQLSHA256,
		PhysicalEngine:              in.PhysicalEngine,
		ServerFlavor:                in.ServerFlavor,
		EngineVersionMajorMinor:     sqlexec.ExtractEngineVersionMajorMinor(in.EngineVersion),
		TargetResourceID:            in.TargetResourceID,
		TargetEnvironmentTier:       in.TargetEnvironmentTier,
		DatabaseName:                in.DatabaseName,
		SchemaName:                  in.SchemaName,
		ExecCredentialID:            in.ExecCredentialID,
		ExecCredentialPolicyVersion: in.ExecCredentialPolicyVersion,
		ExecutionMode:               in.ExecutionMode,
		RenderedSteps:               in.RenderedSteps,
		Bounds:                      in.Bounds,
	})

	stepsBytes, err := json.Marshal(in.RenderedSteps)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("marshal rendered steps: %w", err)
	}
	boundsBytes, err := json.Marshal(in.Bounds)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("marshal plan bounds: %w", err)
	}
	var extAuditArg any
	if in.ExternalAudit != nil {
		b, mErr := json.Marshal(in.ExternalAudit)
		if mErr != nil {
			return model.ChangeSQLExecutionPlan{}, fmt.Errorf("marshal external audit: %w", mErr)
		}
		extAuditArg = string(b)
	}

	res, err := tx.ExecContext(ctx, `
		insert into change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
			database_name, schema_name, exec_credential_id, exec_credential_policy_version, execution_mode,
			rendered_steps_json, bounds_json, external_audit_json, created_by_user_id, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, cur.ID, precheckID, cur.SpecSHA256, in.OriginalSQLSHA256, planSHA,
		in.PhysicalEngine, in.ServerFlavor, in.EngineVersion, in.TargetResourceID, in.TargetEnvironmentTier,
		in.DatabaseName, in.SchemaName, in.ExecCredentialID, in.ExecCredentialPolicyVersion, in.ExecutionMode,
		string(stepsBytes), string(boundsBytes), extAuditArg, actor.ID, dbNowStr)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("insert change sql execution plan: %w", err)
	}
	planID64, err := res.LastInsertId()
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	planID := uint64(planID64)

	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set execution_kind = 'managed_sql', version = version + 1, updated_at = ?
		where id = ?
	`, dbNowStr, cur.ID); err != nil {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("mark change request managed_sql: %w", err)
	}

	targetResID := in.TargetResourceID
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "plan.id", Operation: model.AuditChangeAdd, After: planID},
		{Field: "plan.precheckId", Operation: model.AuditChangeAdd, After: precheckID},
		{Field: "plan.sha256", Operation: model.AuditChangeAdd, After: planSHA},
		{Field: "plan.executionMode", Operation: model.AuditChangeAdd, After: in.ExecutionMode},
		{Field: "plan.databaseName", Operation: model.AuditChangeAdd, After: in.DatabaseName},
		{Field: "plan.execCredentialId", Operation: model.AuditChangeAdd, After: in.ExecCredentialID},
	}
	if in.ExternalAudit != nil {
		changes = append(changes,
			model.AuditChange{Field: "plan.externalAuditStatus", Operation: model.AuditChangeAdd, After: in.ExternalAudit.Status},
			model.AuditChange{Field: "plan.externalAuditVerdict", Operation: model.AuditChangeAdd, After: in.ExternalAudit.Verdict},
		)
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution_plan.compiled", changes); err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}

	saved, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ?`, planID))
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("reload compiled sql execution plan: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("commit save sql execution plan tx: %w", err)
	}
	return saved, nil
}

type latestSQLExecPlanRow struct {
	ID                    uint64
	PrecheckID            uint64
	ChangeSpecSHA256      string
	OriginalSQLSHA256     string
	PlanSHA256            string
	PhysicalEngine        string
	TargetResourceID      uint64
	TargetEnvironmentTier string
	DatabaseName          string
	SchemaName            string
	ExecCredentialID      uint64
	ExecutionMode         string
	ExternalAuditVerdict  string
	CreatedByUserID       uint64
	CreatedAt             time.Time
}

func loadLatestSQLExecPlanForShareTx(ctx context.Context, tx *sql.Tx, changeID uint64) (*latestSQLExecPlanRow, error) {
	var (
		row        latestSQLExecPlanRow
		extRaw     []byte
		createdRaw string
	)
	err := tx.QueryRowContext(ctx, `
		select id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
		       physical_engine, target_resource_id, target_environment_tier, database_name, schema_name,
		       exec_credential_id, execution_mode, external_audit_json,
		       created_by_user_id, date_format(created_at, '%Y-%m-%d %H:%i:%s.%f')
		from change_sql_execution_plans
		where change_request_id = ?
		order by id desc
		limit 1
		for share
	`, changeID).Scan(
		&row.ID, &row.PrecheckID, &row.ChangeSpecSHA256, &row.OriginalSQLSHA256, &row.PlanSHA256,
		&row.PhysicalEngine, &row.TargetResourceID, &row.TargetEnvironmentTier, &row.DatabaseName, &row.SchemaName,
		&row.ExecCredentialID, &row.ExecutionMode, &extRaw,
		&row.CreatedByUserID, &createdRaw,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load latest sql execution plan for change %d: %w", changeID, err)
	}
	createdAt, err := parseMySQLUTCString(createdRaw)
	if err != nil {
		return nil, err
	}
	row.CreatedAt = createdAt
	if len(extRaw) > 0 && string(extRaw) != "null" {
		var ext model.SQLExecExternalAudit
		if json.Unmarshal(extRaw, &ext) == nil {
			row.ExternalAuditVerdict = ext.Verdict
		}
	}
	return &row, nil
}

func loadLatestChangeSQLExecutionPlanSummary(ctx context.Context, q sqlQuerier, changeID uint64) (*model.ChangeSQLExecutionPlanSummary, error) {
	var (
		sum        model.ChangeSQLExecutionPlanSummary
		stepsRaw   []byte
		extRaw     []byte
		createdRaw string
	)
	err := q.QueryRowContext(ctx, `
		select id, precheck_id, plan_sha256, execution_mode, database_name, schema_name,
		       target_environment_tier, created_by_user_id, rendered_steps_json, external_audit_json,
		       date_format(created_at, '%Y-%m-%d %H:%i:%s.%f')
		from change_sql_execution_plans
		where change_request_id = ?
		order by id desc
		limit 1
	`, changeID).Scan(
		&sum.ID, &sum.PrecheckID, &sum.PlanSHA256, &sum.ExecutionMode,
		&sum.DatabaseName, &sum.SchemaName, &sum.TargetEnvironmentTier, &sum.CreatedByUserID, &stepsRaw, &extRaw, &createdRaw,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load latest sql execution plan summary: %w", err)
	}
	createdAt, err := parseMySQLUTCString(createdRaw)
	if err != nil {
		return nil, err
	}
	sum.CreatedAt = createdAt
	if len(stepsRaw) > 0 {
		var steps []model.SQLExecPlanStep
		if json.Unmarshal(stepsRaw, &steps) == nil && len(steps) > 0 {
			rendered := make([]string, 0, len(steps))
			for _, st := range steps {
				if st.RenderedSQL != "" {
					rendered = append(rendered, st.RenderedSQL)
				}
			}
			if len(rendered) > 0 {
				sum.RenderedSteps = rendered
			}
		}
	}
	if len(extRaw) > 0 && string(extRaw) != "null" {
		var ext model.SQLExecExternalAudit
		if json.Unmarshal(extRaw, &ext) == nil {
			sum.ExternalAuditVerdict = ext.Verdict
		}
	}
	return &sum, nil
}

func scanSQLExecPlan(s interface{ Scan(...any) error }) (model.ChangeSQLExecutionPlan, error) {
	var (
		p          model.ChangeSQLExecutionPlan
		stepsRaw   []byte
		boundsRaw  []byte
		extRaw     []byte
		createdRaw string
	)
	if err := s.Scan(
		&p.ID, &p.ChangeRequestID, &p.PrecheckID, &p.ChangeSpecSHA256,
		&p.OriginalSQLSHA256, &p.PlanSHA256, &p.PhysicalEngine, &p.ServerFlavor,
		&p.EngineVersion, &p.TargetResourceID, &p.TargetEnvironmentTier,
		&p.DatabaseName, &p.SchemaName, &p.ExecCredentialID,
		&p.ExecCredentialPolicyVersion, &p.ExecutionMode,
		&stepsRaw, &boundsRaw, &extRaw,
		&p.CreatedByUserID, &createdRaw,
	); err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	createdAt, err := parseMySQLUTCString(createdRaw)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	p.CreatedAt = createdAt
	p.RenderedSteps = []model.SQLExecPlanStep{}
	if len(stepsRaw) > 0 {
		if err := json.Unmarshal(stepsRaw, &p.RenderedSteps); err != nil {
			return model.ChangeSQLExecutionPlan{}, fmt.Errorf("unmarshal rendered steps: %w", err)
		}
	}
	if len(boundsRaw) > 0 {
		if err := json.Unmarshal(boundsRaw, &p.Bounds); err != nil {
			return model.ChangeSQLExecutionPlan{}, fmt.Errorf("unmarshal bounds: %w", err)
		}
	}
	if len(extRaw) > 0 && string(extRaw) != "null" {
		var ext model.SQLExecExternalAudit
		if err := json.Unmarshal(extRaw, &ext); err != nil {
			return model.ChangeSQLExecutionPlan{}, fmt.Errorf("unmarshal external audit: %w", err)
		}
		p.ExternalAudit = &ext
	}
	return p, nil
}

var _ service.SQLExecPlanRepository = (*SQLExecPlanRepository)(nil)
