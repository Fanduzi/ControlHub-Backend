package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqllint"
)

// storagePrecheckEngine maps API SQL precheck engines onto the schema v72
// change_sql_prechecks.engine CHECK constraint ('mysql','postgresql') without
// requiring a new SQL migration.
func storagePrecheckEngine(engine string) string {
	if strings.EqualFold(strings.TrimSpace(engine), sqllint.EngineTiDB) {
		return sqllint.EngineMySQL
	}
	return strings.ToLower(strings.TrimSpace(engine))
}

// preparePrecheckStorage encodes the schema-v72 storage engine and optional
// impact_json payload. For TiDB prechecks, an internal "declaredEngine":"tidb"
// marker is persisted durably inside impact_json (and stripped on wire JSON
// deserialization) so static/no-target and live TiDB prechecks round-trip
// identically across create, attach, list, detail, history, and plan loading
// without relying on mutable resource profiles.
func preparePrecheckStorage(engine string, impactJSON json.RawMessage) (string, any, error) {
	eng := strings.ToLower(strings.TrimSpace(engine))
	storedEngine := storagePrecheckEngine(eng)
	trimmed := bytes.TrimSpace(impactJSON)
	hasImpact := len(trimmed) > 0 && string(trimmed) != "null"

	if eng == sqllint.EngineTiDB {
		if !hasImpact {
			return storedEngine, `{"declaredEngine":"tidb"}`, nil
		}
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return "", nil, fmt.Errorf("decode sql precheck impact json: %w", err)
		}
		if obj == nil {
			obj = map[string]any{}
		}
		obj["declaredEngine"] = sqllint.EngineTiDB
		encoded, err := json.Marshal(obj)
		if err != nil {
			return "", nil, fmt.Errorf("encode sql precheck impact json: %w", err)
		}
		return storedEngine, string(encoded), nil
	}

	if hasImpact {
		return storedEngine, string(trimmed), nil
	}
	return storedEngine, nil, nil
}

// resolveStoredPrecheckEngine projects the durable dialect from immutable
// change_sql_prechecks columns (stored engine + impact_json markers) using one
// unified rule across every read path.
func resolveStoredPrecheckEngine(storedEngine, declaredEngine, impactTargetEngine string) string {
	eng := strings.ToLower(strings.TrimSpace(storedEngine))
	if eng == sqllint.EngineMySQL &&
		(strings.EqualFold(strings.TrimSpace(declaredEngine), sqllint.EngineTiDB) ||
			strings.EqualFold(strings.TrimSpace(impactTargetEngine), sqllint.EngineTiDB)) {
		return sqllint.EngineTiDB
	}
	return eng
}

type storedPrecheckImpactEnvelope struct {
	DeclaredEngine string `json:"declaredEngine,omitempty"`
	model.SQLPrecheckImpact
}

func hasLiveImpactPayload(imp model.SQLPrecheckImpact) bool {
	return imp.TargetResourceID != 0 ||
		imp.TargetEngine != "" ||
		imp.TargetEnvironmentTier != "" ||
		imp.DatabaseName != "" ||
		imp.SchemaName != "" ||
		imp.FailureCode != "" ||
		imp.FailureSummary != "" ||
		imp.Tables != nil ||
		imp.Explains != nil
}

// SQLPrecheckRepository persists append-only change_sql_prechecks evidence
// under live AccessScope enforcement and atomic audit trails (ADR-3 / ADR-4).
type SQLPrecheckRepository struct {
	db *sql.DB
}

// NewSQLPrecheckRepository constructs a MySQL-backed SQLPrecheckRepository.
func NewSQLPrecheckRepository(db *sql.DB) *SQLPrecheckRepository {
	return &SQLPrecheckRepository{db: db}
}

const sqlPrecheckSelectCols = `
	p.id, p.change_request_id, p.change_spec_sha256, p.engine,
	p.target_resource_id, p.target_environment_tier, p.database_name, p.schema_name,
	p.sql_text, p.sql_sha256, p.statement_count, p.risk_level,
	p.has_critical_findings, p.findings_truncated, p.findings_json,
	p.live_check_status, p.impact_json, p.created_by_user_id, p.actor_machine_principal_id,
	date_format(p.created_at, '%Y-%m-%d %H:%i:%s.%f')
`

// GetChangeRequestPrecheckParent loads scoped parent change metadata prior to
// running out-of-transaction live target inspection.
func (r *SQLPrecheckRepository) GetChangeRequestPrecheckParent(ctx context.Context, changeID uint64) (service.ChangePrecheckParent, error) {
	query := `
		select c.id, c.status, c.execution_kind, lower(hex(c.spec_sha256)),
		       c.requester_user_id, c.actor_machine_principal_id, c.resource_id,
		       c.scope_environment_id, c.scope_owner_id, e.tier,
		       (select p.sql_sha256 from change_sql_prechecks p where p.change_request_id = c.id order by p.id desc limit 1)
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
		out      service.ChangePrecheckParent
		specHex  string
		actorMP  sql.Null[uint64]
		resID    sql.Null[uint64]
		envID    sql.Null[uint64]
		ownerID  sql.Null[uint64]
		envTier  sql.NullString
		latestSH sql.NullString
	)
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(&out.ID, &out.Status, &out.ExecutionKind, &specHex, &out.RequesterUserID, &actorMP, &resID, &envID, &ownerID, &envTier, &latestSH); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ChangePrecheckParent{}, service.ErrChangeRequestNotFound
		}
		return service.ChangePrecheckParent{}, fmt.Errorf("get change precheck parent: %w", err)
	}
	out.SpecSHA256 = specHex
	out.ActorMachinePrincipalID = nullUint64ToPtr(actorMP)
	out.ResourceID = nullUint64ToPtr(resID)
	out.ScopeEnvironmentID = nullUint64ToPtr(envID)
	out.ScopeOwnerID = nullUint64ToPtr(ownerID)
	out.EnvironmentTier = nullStringToPtr(envTier)
	out.LatestSQLSHA256 = nullStringToPtr(latestSH)
	return out, nil
}

// ValidatePrecheckTargetBinding enforces change-to-target resource, scope, and
// environment-tier binding before out-of-transaction live target inspection.
func (r *SQLPrecheckRepository) ValidatePrecheckTargetBinding(ctx context.Context, parent service.ChangePrecheckParent, targetResourceID uint64) error {
	return validatePrecheckTargetBindingQ(ctx, r.db, parent.ResourceID, parent.ScopeEnvironmentID, parent.ScopeOwnerID, parent.EnvironmentTier, targetResourceID)
}

func validatePrecheckTargetBindingQ(
	ctx context.Context,
	q sqlQuerier,
	parentResourceID, parentEnvID, parentOwnerID *uint64,
	parentEnvTier *string,
	targetResourceID uint64,
) error {
	if parentResourceID != nil && *parentResourceID != targetResourceID {
		return fmt.Errorf("%w: targetResourceId must match the change request's bound resource", service.ErrValidationFailed)
	}
	query := `
		select r.environment_id, r.owner_id, e.tier
		from resources r
		join environments e on e.id = r.environment_id
		where r.id = ? and r.archived_at is null
	`
	args := []any{targetResourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	var (
		rEnv   uint64
		rOwner sql.Null[uint64]
		rTier  string
	)
	if err := q.QueryRowContext(ctx, query, args...).Scan(&rEnv, &rOwner, &rTier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrResourceNotFound
		}
		return fmt.Errorf("resolve precheck target resource %d: %w", targetResourceID, err)
	}
	if parentResourceID == nil {
		if parentEnvID != nil && rEnv != *parentEnvID {
			return fmt.Errorf("%w: targetResourceId environment does not match change request scope", service.ErrValidationFailed)
		}
		if parentOwnerID != nil && (!rOwner.Valid || rOwner.V != *parentOwnerID) {
			return fmt.Errorf("%w: targetResourceId owner does not match change request scope", service.ErrValidationFailed)
		}
		if model.IsNonProductionEnvironmentTier(parentEnvTier) && !model.IsNonProductionEnvironmentTier(&rTier) {
			return fmt.Errorf("%w: production targetResourceId cannot be attached to a non-production change request", service.ErrValidationFailed)
		}
	}
	return nil
}

// ListChangeSQLPrechecks returns paginated immutable SQL prechecks for changeID newest-first
// with live AccessScope enforced directly on the joined parent change_requests row.
func (r *SQLPrecheckRepository) ListChangeSQLPrechecks(ctx context.Context, changeID uint64, page, pageSize int) ([]model.ChangeSQLPrecheck, int, error) {
	whereClause := `
		from change_sql_prechecks p
		join change_requests c on c.id = p.change_request_id
		where p.change_request_id = ?
	`
	args := []any{changeID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		whereClause += " and (" + pred + ")"
		args = append(args, predArgs...)
	}

	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) `+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count change sql prechecks: %w", err)
	}
	if total == 0 {
		return []model.ChangeSQLPrecheck{}, 0, nil
	}

	offset := (page - 1) * pageSize
	listArgs := append(append([]any{}, args...), pageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select `+sqlPrecheckSelectCols+whereClause+`
		order by p.created_at desc, p.id desc
		limit ? offset ?
	`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list change sql prechecks: %w", err)
	}
	defer rows.Close()

	items := make([]model.ChangeSQLPrecheck, 0, min(pageSize, total))
	for rows.Next() {
		item, scanErr := scanChangeSQLPrecheck(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

// GetChangeSQLPrecheckByID retrieves one immutable SQL precheck scoped to the
// parent change_request under live AccessScope.
func (r *SQLPrecheckRepository) GetChangeSQLPrecheckByID(ctx context.Context, changeID, precheckID uint64) (model.ChangeSQLPrecheck, *string, error) {
	query := `
		select ` + sqlPrecheckSelectCols + `, e.tier
		from change_sql_prechecks p
		join change_requests c on c.id = p.change_request_id
		left join environments e on e.id = c.scope_environment_id
		where p.change_request_id = ? and p.id = ?
	`
	args := []any{changeID, precheckID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}

	item, envTier, err := scanChangeSQLPrecheckWithTier(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeSQLPrecheck{}, nil, service.ErrSQLPrecheckNotFound
		}
		return model.ChangeSQLPrecheck{}, nil, fmt.Errorf("get change sql precheck: %w", err)
	}
	return item, envTier, nil
}

// AttachChangeSQLPrecheckWithAudit locks parent change_requests FOR UPDATE in a
// short READ COMMITTED transaction, re-verifies status and live AccessScope,
// persists one immutable change_sql_prechecks row using UTC_TIMESTAMP(6), and
// writes an atomic change.sql_precheck.attached audit event without raw SQL.
func (r *SQLPrecheckRepository) AttachChangeSQLPrecheckWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	in service.AttachSQLPrecheckInput,
) (model.ChangeSQLPrecheck, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLPrecheck{}, fmt.Errorf("begin attach sql precheck tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	if cur.Status != model.ChangeStatusDraft && cur.Status != model.ChangeStatusPendingApproval {
		return model.ChangeSQLPrecheck{}, service.ErrChangeInvalidTransition
	}
	if cur.ExecutionKind == model.ChangeExecutionKindManagedSQL && cur.Status != model.ChangeStatusDraft {
		return model.ChangeSQLPrecheck{}, service.ErrChangeInvalidTransition
	}
	if in.ActorMachinePrincipalID != nil && *in.ActorMachinePrincipalID > 0 {
		// Personal machine tokens may ONLY attach prechecks to their own agent-origin
		// draft changes on verified non-production targets (P0-1 & Wave 3 contract).
		if cur.Status != model.ChangeStatusDraft {
			return model.ChangeSQLPrecheck{}, service.ErrChangeInvalidTransition
		}
		if cur.RequesterUserID != actor.ID || cur.ActorMachinePrincipalID == nil {
			return model.ChangeSQLPrecheck{}, service.ErrChangeRequestNotFound
		}
		if !model.IsNonProductionEnvironmentTier(cur.EnvironmentTier) {
			return model.ChangeSQLPrecheck{}, service.ErrQueryNotAllowed
		}
		if in.TargetResourceID != nil && !model.IsNonProductionEnvironmentTier(in.TargetEnvironmentTier) {
			return model.ChangeSQLPrecheck{}, service.ErrQueryNotAllowed
		}
	}
	if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	if in.TargetResourceID != nil {
		if err := validatePrecheckTargetBindingQ(ctx, tx, cur.ResourceID, cur.ScopeEnvironmentID, cur.ScopeOwnerID, cur.EnvironmentTier, *in.TargetResourceID); err != nil {
			return model.ChangeSQLPrecheck{}, err
		}
		if err := service.RequireMFAForProductionTier(ctx, in.TargetEnvironmentTier); err != nil {
			return model.ChangeSQLPrecheck{}, err
		}
	}

	// While pending_approval, attaching a first precheck or swapping to a different
	// sql_sha256 is refused; only re-running precheck evidence for the already-attached
	// sql_sha256 is permitted.
	if cur.Status == model.ChangeStatusPendingApproval {
		prev, pErr := loadLatestChangeSQLPrecheckForShareTx(ctx, tx, cur.ID)
		if pErr != nil {
			return model.ChangeSQLPrecheck{}, pErr
		}
		if prev == nil || prev.SQLSHA256 != in.SQLSHA256 {
			return model.ChangeSQLPrecheck{}, service.ErrChangeInvalidTransition
		}
	}

	dbNowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	// Guarantee strictly monotonic post-submit created_at > cur.UpdatedAt so IM
	// one-click callbacks always detect prechecks attached after submission.
	if cur.Status == model.ChangeStatusPendingApproval && !dbNowUTC.After(cur.UpdatedAt) {
		dbNowUTC = cur.UpdatedAt.Add(time.Microsecond)
	}
	dbNowStr := formatMySQLUTC(dbNowUTC)

	storedEngine, impactArg, err := preparePrecheckStorage(in.Engine, in.ImpactJSON)
	if err != nil {
		return model.ChangeSQLPrecheck{}, err
	}

	res, err := tx.ExecContext(ctx, `
		insert into change_sql_prechecks (
			change_request_id, change_spec_sha256, engine,
			target_resource_id, target_environment_tier, database_name, schema_name,
			sql_text, sql_sha256, statement_count, risk_level,
			has_critical_findings, findings_truncated, findings_json,
			live_check_status, impact_json, created_by_user_id, actor_machine_principal_id, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, cur.ID, cur.SpecSHA256, storedEngine,
		nullableUint64Ptr(in.TargetResourceID), nullableStringPtr(in.TargetEnvironmentTier),
		in.DatabaseName, in.SchemaName,
		in.SQLText, in.SQLSHA256, in.StatementCount, in.RiskLevel,
		boolToTinyInt(in.HasCriticalFindings), boolToTinyInt(in.FindingsTruncated), string(in.FindingsJSON),
		in.LiveCheckStatus, impactArg, actor.ID, nullableUint64Ptr(in.ActorMachinePrincipalID), dbNowStr)
	if err != nil {
		return model.ChangeSQLPrecheck{}, fmt.Errorf("insert change sql precheck: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	precheckID := uint64(id64)

	auditTarget := cur.ResourceID
	if auditTarget == nil {
		auditTarget = in.TargetResourceID
	}
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeAdd, After: cur.ID},
		{Field: "precheck.id", Operation: model.AuditChangeAdd, After: precheckID},
		{Field: "precheck.engine", Operation: model.AuditChangeAdd, After: in.Engine},
		{Field: "precheck.riskLevel", Operation: model.AuditChangeAdd, After: in.RiskLevel},
		{Field: "precheck.sqlSha256", Operation: model.AuditChangeAdd, After: in.SQLSHA256},
		{Field: "precheck.liveCheckStatus", Operation: model.AuditChangeAdd, After: in.LiveCheckStatus},
	}
	if in.ActorMachinePrincipalID != nil && *in.ActorMachinePrincipalID > 0 {
		changes = append(changes, model.AuditChange{Field: "precheck.createdByUserId", Operation: model.AuditChangeAdd, After: actor.ID})
		if err := insertOperationalMachineAuditTx(ctx, tx, *in.ActorMachinePrincipalID, auditTarget, "change.sql_precheck.attached", changes); err != nil {
			return model.ChangeSQLPrecheck{}, err
		}
	} else {
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, auditTarget, "change.sql_precheck.attached", changes); err != nil {
			return model.ChangeSQLPrecheck{}, err
		}
	}

	saved, err := scanChangeSQLPrecheck(tx.QueryRowContext(ctx, `select `+sqlPrecheckSelectCols+` from change_sql_prechecks p where p.id = ?`, precheckID))
	if err != nil {
		return model.ChangeSQLPrecheck{}, fmt.Errorf("reload change sql precheck: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeSQLPrecheck{}, fmt.Errorf("commit attach sql precheck tx: %w", err)
	}
	return saved, nil
}

type latestChangeSQLPrecheckRow struct {
	ID                  uint64
	ChangeSpecSHA256    string
	TargetResourceID    *uint64
	SQLSHA256           string
	HasCriticalFindings bool
	CreatedByUserID     uint64
	CreatedAt           time.Time
}

// loadLatestChangeSQLPrecheckForShareTx locks and returns the latest immutable
// precheck attached to changeID inside an approval or submission transaction.
func loadLatestChangeSQLPrecheckForShareTx(ctx context.Context, tx *sql.Tx, changeID uint64) (*latestChangeSQLPrecheckRow, error) {
	var (
		row        latestChangeSQLPrecheckRow
		targetID   sql.Null[uint64]
		hasCritInt int
		createdRaw string
	)
	err := tx.QueryRowContext(ctx, `
		select id, change_spec_sha256, target_resource_id, sql_sha256, has_critical_findings, created_by_user_id,
		       date_format(created_at, '%Y-%m-%d %H:%i:%s.%f')
		from change_sql_prechecks
		where change_request_id = ?
		order by id desc
		limit 1
		for share
	`, changeID).Scan(&row.ID, &row.ChangeSpecSHA256, &targetID, &row.SQLSHA256, &hasCritInt, &row.CreatedByUserID, &createdRaw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load latest sql precheck for change %d: %w", changeID, err)
	}
	createdAt, err := parseMySQLUTCString(createdRaw)
	if err != nil {
		return nil, err
	}
	row.TargetResourceID = nullUint64ToPtr(targetID)
	row.HasCriticalFindings = hasCritInt != 0
	row.CreatedAt = createdAt
	return &row, nil
}

func loadLatestChangeSQLPrecheckSummary(ctx context.Context, q sqlQuerier, changeID uint64, includeSQLText bool) (*model.ChangeSQLPrecheckSummary, error) {
	var (
		sum          model.ChangeSQLPrecheckSummary
		storedEngine string
		hasCritInt   int
		targetID     sql.Null[uint64]
		targetTier   sql.NullString
		sqlText      string
		createdName  sql.NullString
		createdRaw   string
		declaredEng  sql.NullString
		impactEng    sql.NullString
	)
	err := q.QueryRowContext(ctx, `
		select p.id, p.engine, p.sql_sha256, p.statement_count, p.risk_level,
		       p.has_critical_findings, coalesce(json_length(p.findings_json), 0),
		       p.live_check_status, p.target_resource_id, p.target_environment_tier,
		       p.database_name, p.schema_name,
		       p.sql_text, p.change_spec_sha256, p.created_by_user_id, u.display_name,
		       date_format(p.created_at, '%Y-%m-%d %H:%i:%s.%f'),
		       json_unquote(json_extract(p.impact_json, '$.declaredEngine')),
		       json_unquote(json_extract(p.impact_json, '$.targetEngine'))
		from change_sql_prechecks p
		left join users u on u.id = p.created_by_user_id
		where p.change_request_id = ?
		order by p.id desc
		limit 1
	`, changeID).Scan(
		&sum.ID, &storedEngine, &sum.SQLSHA256, &sum.StatementCount, &sum.RiskLevel,
		&hasCritInt, &sum.FindingCount,
		&sum.LiveCheckStatus, &targetID, &targetTier,
		&sum.DatabaseName, &sum.SchemaName,
		&sqlText, &sum.ChangeSpecSHA256, &sum.CreatedByUserID, &createdName,
		&createdRaw, &declaredEng, &impactEng,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load latest sql precheck summary: %w", err)
	}
	createdAt, err := parseMySQLUTCString(createdRaw)
	if err != nil {
		return nil, err
	}
	sum.Engine = resolveStoredPrecheckEngine(storedEngine, declaredEng.String, impactEng.String)
	sum.HasCriticalFindings = hasCritInt != 0
	sum.TargetResourceID = nullUint64ToPtr(targetID)
	sum.TargetEnvironmentTier = nullStringToPtr(targetTier)
	sum.SQLPreview = model.BuildSQLPreview(sqlText, model.MaxSQLPrecheckPreviewChars)
	if includeSQLText {
		sum.SQLText = sqlText
	}
	sum.CreatedByDisplayName = nullStringToPtr(createdName)
	sum.CreatedAt = createdAt
	return &sum, nil
}

// loadLatestChangeSQLPrecheckSummariesBatch hydrates the latest SQL precheck
// summary for a page of change requests in a single query (zero N+1).
// List projections include sqlPreview (single-line <= 240 chars) and omit sqlText.
func loadLatestChangeSQLPrecheckSummariesBatch(ctx context.Context, q sqlQueryer, changeIDs []uint64) (map[uint64]*model.ChangeSQLPrecheckSummary, error) {
	out := make(map[uint64]*model.ChangeSQLPrecheckSummary, len(changeIDs))
	if len(changeIDs) == 0 {
		return out, nil
	}
	rows, err := q.QueryContext(ctx, `
		select p.change_request_id, p.id, p.engine, p.sql_sha256, p.statement_count, p.risk_level,
		       p.has_critical_findings, coalesce(json_length(p.findings_json), 0),
		       p.live_check_status, p.target_resource_id, p.target_environment_tier,
		       p.database_name, p.schema_name,
		       p.sql_text, p.change_spec_sha256, p.created_by_user_id, u.display_name,
		       date_format(p.created_at, '%Y-%m-%d %H:%i:%s.%f'),
		       json_unquote(json_extract(p.impact_json, '$.declaredEngine')),
		       json_unquote(json_extract(p.impact_json, '$.targetEngine'))
		from change_sql_prechecks p
		join (
			select change_request_id, max(id) as max_id
			from change_sql_prechecks
			where change_request_id in (`+buildInClause(len(changeIDs))+`)
			group by change_request_id
		) latest on latest.max_id = p.id
		left join users u on u.id = p.created_by_user_id
	`, uint64Args(changeIDs)...)
	if err != nil {
		return nil, fmt.Errorf("batch load latest sql precheck summaries: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			changeID     uint64
			sum          model.ChangeSQLPrecheckSummary
			storedEngine string
			hasCritInt   int
			targetID     sql.Null[uint64]
			targetTier   sql.NullString
			sqlText      string
			createdName  sql.NullString
			createdRaw   string
			declaredEng  sql.NullString
			impactEng    sql.NullString
		)
		if err := rows.Scan(
			&changeID, &sum.ID, &storedEngine, &sum.SQLSHA256, &sum.StatementCount, &sum.RiskLevel,
			&hasCritInt, &sum.FindingCount,
			&sum.LiveCheckStatus, &targetID, &targetTier,
			&sum.DatabaseName, &sum.SchemaName,
			&sqlText, &sum.ChangeSpecSHA256, &sum.CreatedByUserID, &createdName,
			&createdRaw, &declaredEng, &impactEng,
		); err != nil {
			return nil, fmt.Errorf("scan latest sql precheck summary: %w", err)
		}
		createdAt, err := parseMySQLUTCString(createdRaw)
		if err != nil {
			return nil, err
		}
		sum.Engine = resolveStoredPrecheckEngine(storedEngine, declaredEng.String, impactEng.String)
		sum.HasCriticalFindings = hasCritInt != 0
		sum.TargetResourceID = nullUint64ToPtr(targetID)
		sum.TargetEnvironmentTier = nullStringToPtr(targetTier)
		sum.SQLPreview = model.BuildSQLPreview(sqlText, model.MaxSQLPrecheckPreviewChars)
		sum.CreatedByDisplayName = nullStringToPtr(createdName)
		sum.CreatedAt = createdAt
		sCopy := sum
		out[changeID] = &sCopy
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate latest sql precheck summaries: %w", err)
	}
	return out, nil
}

func scanChangeSQLPrecheck(s interface{ Scan(...any) error }) (model.ChangeSQLPrecheck, error) {
	var (
		p           model.ChangeSQLPrecheck
		targetID    sql.Null[uint64]
		targetTier  sql.NullString
		hasCritInt  int
		truncInt    int
		findingsRaw []byte
		impactRaw   []byte
		actorMP     sql.Null[uint64]
		createdRaw  string
	)
	if err := s.Scan(
		&p.ID, &p.ChangeRequestID, &p.ChangeSpecSHA256, &p.Engine,
		&targetID, &targetTier, &p.DatabaseName, &p.SchemaName,
		&p.SQLText, &p.SQLSHA256, &p.StatementCount, &p.RiskLevel,
		&hasCritInt, &truncInt, &findingsRaw,
		&p.LiveCheckStatus, &impactRaw, &p.CreatedByUserID, &actorMP, &createdRaw,
	); err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	p.ActorMachinePrincipalID = nullUint64ToPtr(actorMP)
	if err := populateChangeSQLPrecheck(&p, targetID, targetTier, hasCritInt, truncInt, findingsRaw, impactRaw, createdRaw); err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	return p, nil
}

func scanChangeSQLPrecheckWithTier(s interface{ Scan(...any) error }) (model.ChangeSQLPrecheck, *string, error) {
	var (
		p           model.ChangeSQLPrecheck
		targetID    sql.Null[uint64]
		targetTier  sql.NullString
		hasCritInt  int
		truncInt    int
		findingsRaw []byte
		impactRaw   []byte
		actorMP     sql.Null[uint64]
		createdRaw  string
		parentTier  sql.NullString
	)
	if err := s.Scan(
		&p.ID, &p.ChangeRequestID, &p.ChangeSpecSHA256, &p.Engine,
		&targetID, &targetTier, &p.DatabaseName, &p.SchemaName,
		&p.SQLText, &p.SQLSHA256, &p.StatementCount, &p.RiskLevel,
		&hasCritInt, &truncInt, &findingsRaw,
		&p.LiveCheckStatus, &impactRaw, &p.CreatedByUserID, &actorMP, &createdRaw,
		&parentTier,
	); err != nil {
		return model.ChangeSQLPrecheck{}, nil, err
	}
	p.ActorMachinePrincipalID = nullUint64ToPtr(actorMP)
	if err := populateChangeSQLPrecheck(&p, targetID, targetTier, hasCritInt, truncInt, findingsRaw, impactRaw, createdRaw); err != nil {
		return model.ChangeSQLPrecheck{}, nil, err
	}
	return p, nullStringToPtr(parentTier), nil
}

func populateChangeSQLPrecheck(
	p *model.ChangeSQLPrecheck,
	targetID sql.Null[uint64],
	targetTier sql.NullString,
	hasCritInt, truncInt int,
	findingsRaw, impactRaw []byte,
	createdRaw string,
) error {
	createdAt, err := parseMySQLUTCString(createdRaw)
	if err != nil {
		return err
	}
	p.TargetResourceID = nullUint64ToPtr(targetID)
	p.TargetEnvironmentTier = nullStringToPtr(targetTier)
	p.HasCriticalFindings = hasCritInt != 0
	p.FindingsTruncated = truncInt != 0
	p.CreatedAt = createdAt

	p.Findings = []model.SQLPrecheckFinding{}
	if len(findingsRaw) > 0 {
		if err := json.Unmarshal(findingsRaw, &p.Findings); err != nil {
			return fmt.Errorf("unmarshal sql precheck findings: %w", err)
		}
	}
	trimmedImpact := bytes.TrimSpace(impactRaw)
	if len(trimmedImpact) > 0 && string(trimmedImpact) != "null" {
		var env storedPrecheckImpactEnvelope
		if err := json.Unmarshal(trimmedImpact, &env); err != nil {
			return fmt.Errorf("unmarshal sql precheck impact: %w", err)
		}
		if hasLiveImpactPayload(env.SQLPrecheckImpact) {
			imp := env.SQLPrecheckImpact
			p.Impact = &imp
		}
		p.Engine = resolveStoredPrecheckEngine(p.Engine, env.DeclaredEngine, env.TargetEngine)
	} else {
		p.Engine = resolveStoredPrecheckEngine(p.Engine, "", "")
	}
	return nil
}

var _ service.SQLPrecheckRepository = (*SQLPrecheckRepository)(nil)
