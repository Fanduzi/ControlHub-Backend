package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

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
	p.live_check_status, p.impact_json, p.created_by_user_id,
	date_format(p.created_at, '%Y-%m-%d %H:%i:%s.%f')
`

// GetChangeRequestPrecheckParent loads scoped parent change metadata prior to
// running out-of-transaction live target inspection.
func (r *SQLPrecheckRepository) GetChangeRequestPrecheckParent(ctx context.Context, changeID uint64) (service.ChangePrecheckParent, error) {
	query := `
		select c.id, c.status, lower(hex(c.spec_sha256)), c.resource_id, e.tier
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
		out     service.ChangePrecheckParent
		specHex string
		resID   sql.Null[uint64]
		envTier sql.NullString
	)
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(&out.ID, &out.Status, &specHex, &resID, &envTier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ChangePrecheckParent{}, service.ErrChangeRequestNotFound
		}
		return service.ChangePrecheckParent{}, fmt.Errorf("get change precheck parent: %w", err)
	}
	out.SpecSHA256 = specHex
	out.ResourceID = nullUint64ToPtr(resID)
	out.EnvironmentTier = nullStringToPtr(envTier)
	return out, nil
}

// ListChangeSQLPrechecks returns paginated immutable SQL prechecks for changeID newest-first.
func (r *SQLPrecheckRepository) ListChangeSQLPrechecks(ctx context.Context, changeID uint64, page, pageSize int) ([]model.ChangeSQLPrecheck, int, error) {
	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) from change_sql_prechecks where change_request_id = ?`, changeID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count change sql prechecks: %w", err)
	}
	if total == 0 {
		return []model.ChangeSQLPrecheck{}, 0, nil
	}

	offset := (page - 1) * pageSize
	rows, err := r.db.QueryContext(ctx, `
		select `+sqlPrecheckSelectCols+`
		from change_sql_prechecks p
		where p.change_request_id = ?
		order by p.created_at desc, p.id desc
		limit ? offset ?
	`, changeID, pageSize, offset)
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
	if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
		return model.ChangeSQLPrecheck{}, err
	}

	dbNowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	dbNowStr := formatMySQLUTC(dbNowUTC)

	var impactArg any
	if len(in.ImpactJSON) > 0 {
		impactArg = string(in.ImpactJSON)
	}

	res, err := tx.ExecContext(ctx, `
		insert into change_sql_prechecks (
			change_request_id, change_spec_sha256, engine,
			target_resource_id, target_environment_tier, database_name, schema_name,
			sql_text, sql_sha256, statement_count, risk_level,
			has_critical_findings, findings_truncated, findings_json,
			live_check_status, impact_json, created_by_user_id, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, cur.ID, cur.SpecSHA256, in.Engine,
		nullableUint64Ptr(in.TargetResourceID), nullableStringPtr(in.TargetEnvironmentTier),
		in.DatabaseName, in.SchemaName,
		in.SQLText, in.SQLSHA256, in.StatementCount, in.RiskLevel,
		boolToTinyInt(in.HasCriticalFindings), boolToTinyInt(in.FindingsTruncated), string(in.FindingsJSON),
		in.LiveCheckStatus, impactArg, actor.ID, dbNowStr)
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
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, auditTarget, "change.sql_precheck.attached", changes); err != nil {
		return model.ChangeSQLPrecheck{}, err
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
	SQLSHA256           string
	HasCriticalFindings bool
}

// loadLatestChangeSQLPrecheckForShareTx locks and returns the latest immutable
// precheck attached to changeID inside an approval or submission transaction.
func loadLatestChangeSQLPrecheckForShareTx(ctx context.Context, tx *sql.Tx, changeID uint64) (*latestChangeSQLPrecheckRow, error) {
	var (
		row        latestChangeSQLPrecheckRow
		hasCritInt int
	)
	err := tx.QueryRowContext(ctx, `
		select id, sql_sha256, has_critical_findings
		from change_sql_prechecks
		where change_request_id = ?
		order by id desc
		limit 1
		for share
	`, changeID).Scan(&row.ID, &row.SQLSHA256, &hasCritInt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load latest sql precheck for change %d: %w", changeID, err)
	}
	row.HasCriticalFindings = hasCritInt != 0
	return &row, nil
}

func loadLatestChangeSQLPrecheckSummary(ctx context.Context, q sqlQuerier, changeID uint64) (*model.ChangeSQLPrecheckSummary, error) {
	var (
		sum        model.ChangeSQLPrecheckSummary
		hasCritInt int
		targetID   sql.Null[uint64]
		createdRaw string
	)
	err := q.QueryRowContext(ctx, `
		select id, engine, sql_sha256, statement_count, risk_level,
		       has_critical_findings, coalesce(json_length(findings_json), 0),
		       live_check_status, target_resource_id, created_by_user_id,
		       date_format(created_at, '%Y-%m-%d %H:%i:%s.%f')
		from change_sql_prechecks
		where change_request_id = ?
		order by id desc
		limit 1
	`, changeID).Scan(
		&sum.ID, &sum.Engine, &sum.SQLSHA256, &sum.StatementCount, &sum.RiskLevel,
		&hasCritInt, &sum.FindingCount,
		&sum.LiveCheckStatus, &targetID, &sum.CreatedByUserID, &createdRaw,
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
	sum.HasCriticalFindings = hasCritInt != 0
	sum.TargetResourceID = nullUint64ToPtr(targetID)
	sum.CreatedAt = createdAt
	return &sum, nil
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
		createdRaw  string
	)
	if err := s.Scan(
		&p.ID, &p.ChangeRequestID, &p.ChangeSpecSHA256, &p.Engine,
		&targetID, &targetTier, &p.DatabaseName, &p.SchemaName,
		&p.SQLText, &p.SQLSHA256, &p.StatementCount, &p.RiskLevel,
		&hasCritInt, &truncInt, &findingsRaw,
		&p.LiveCheckStatus, &impactRaw, &p.CreatedByUserID, &createdRaw,
	); err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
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
		createdRaw  string
		parentTier  sql.NullString
	)
	if err := s.Scan(
		&p.ID, &p.ChangeRequestID, &p.ChangeSpecSHA256, &p.Engine,
		&targetID, &targetTier, &p.DatabaseName, &p.SchemaName,
		&p.SQLText, &p.SQLSHA256, &p.StatementCount, &p.RiskLevel,
		&hasCritInt, &truncInt, &findingsRaw,
		&p.LiveCheckStatus, &impactRaw, &p.CreatedByUserID, &createdRaw,
		&parentTier,
	); err != nil {
		return model.ChangeSQLPrecheck{}, nil, err
	}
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
	if len(impactRaw) > 0 && string(impactRaw) != "null" {
		var imp model.SQLPrecheckImpact
		if err := json.Unmarshal(impactRaw, &imp); err != nil {
			return fmt.Errorf("unmarshal sql precheck impact: %w", err)
		}
		p.Impact = &imp
	}
	return nil
}

var _ service.SQLPrecheckRepository = (*SQLPrecheckRepository)(nil)
