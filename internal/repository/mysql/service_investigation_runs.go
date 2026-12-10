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
	"github.com/fan/controlhub/internal/service"
)

const investigationRunColumns = `i.id,i.service_resource_id,i.environment_id,i.owner_user_id,i.visibility,coalesce(u.display_name,''),coalesce(u.email,''),i.parent_run_id,i.conclusion,i.evidence,i.captured_at`
const investigationRunScope = ` from service_investigation_runs i
	join resources r on r.id=i.service_resource_id and r.environment_id=i.environment_id
	join environments e on e.id=i.environment_id
	left join users u on u.id=i.owner_user_id
	where r.archived_at is null and r.resource_type='service' and ` + nonProductionDeploymentEnvironment

type investigationCapture struct {
	Service   model.ServiceInvestigation    `json:"service"`
	Execution *model.InvestigationExecution `json:"execution,omitempty"`
}

// InvestigationRunRepository stores immutable, owner-scoped investigation runs.
type InvestigationRunRepository struct {
	db *sql.DB
}

func NewInvestigationRunRepository(db *sql.DB) *InvestigationRunRepository {
	return &InvestigationRunRepository{db: db}
}

// InsertInvestigationRun writes the run and its human-attributed audit event in one transaction.
// The conclusion is stored but never copied into the audit trail.
func (r *InvestigationRunRepository) InsertInvestigationRun(ctx context.Context, owner uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	return r.insertInvestigationRun(ctx, owner, 0, run, now)
}

// InsertPersonalMachineInvestigationRun writes a personal-token draft owned by
// owner while attributing audit_events to actor_machine_principal_id (actor_user_id = NULL).
// The conclusion is stored on the run but never copied into the audit trail.
func (r *InvestigationRunRepository) InsertPersonalMachineInvestigationRun(ctx context.Context, owner, machinePrincipalID uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	if machinePrincipalID == 0 {
		return model.SavedInvestigationRun{}, service.ErrMachineScopeDenied
	}
	return r.insertInvestigationRun(ctx, owner, machinePrincipalID, run, now)
}

func (r *InvestigationRunRepository) insertInvestigationRun(ctx context.Context, owner, machinePrincipalID uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	evidence, err := json.Marshal(investigationCapture{Service: run.Evidence, Execution: run.Execution})
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var serviceID uint64
	checkQuery := `select r.id from resources r join environments e on e.id=r.environment_id
		where r.id=? and r.environment_id=? and r.resource_type='service' and r.archived_at is null and ` + nonProductionDeploymentEnvironment
	checkArgs := []any{run.ServiceID, run.EnvironmentID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		checkQuery += " and (" + pred + ")"
		checkArgs = append(checkArgs, predArgs...)
	}
	checkQuery += " for share"
	err = tx.QueryRowContext(ctx, checkQuery, checkArgs...).Scan(&serviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.SavedInvestigationRun{}, service.ErrResourceNotFound
	}
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	var executionID any
	if run.Execution != nil && run.Execution.ExecutionID != "" {
		executionID = run.Execution.ExecutionID
	}
	var parentID any
	if run.ParentRunID != nil {
		parentID = *run.ParentRunID
	}
	visibility := run.Visibility
	if visibility == "" {
		visibility = model.InvestigationVisibilityPersonal
	}
	result, err := tx.ExecContext(ctx, `insert into service_investigation_runs
		(service_resource_id,environment_id,owner_user_id,visibility,parent_run_id,execution_id,conclusion,evidence,captured_at)
		values (?,?,?,?,?,?,?,?,?)`,
		run.ServiceID, run.EnvironmentID, owner, visibility, parentID, executionID, run.Conclusion, evidence, now)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	changes := []model.AuditChange{
		{Field: "investigation.runId", Operation: model.AuditChangeAdd, After: id},
		{Field: "investigation.serviceId", Operation: model.AuditChangeAdd, After: run.ServiceID},
		{Field: "investigation.visibility", Operation: model.AuditChangeAdd, After: visibility},
	}
	if run.Evidence.Selected != nil {
		changes = append(changes, model.AuditChange{Field: "investigation.deploymentEventId", Operation: model.AuditChangeAdd, After: run.Evidence.Selected.EventID})
	}
	if run.Execution != nil && run.Execution.ExecutionID != "" {
		changes = append(changes, model.AuditChange{Field: "investigation.executionId", Operation: model.AuditChangeAdd, After: run.Execution.ExecutionID})
	}
	if run.ParentRunID != nil {
		changes = append(changes, model.AuditChange{Field: "investigation.parentRunId", Operation: model.AuditChangeAdd, After: *run.ParentRunID})
	}
	var auditErr error
	if machinePrincipalID != 0 {
		auditErr = insertMachineInventoryAuditTx(ctx, tx, machinePrincipalID, run.ServiceID, "service.investigation.saved", changes)
	} else {
		auditErr = insertInventoryAuditTx(ctx, tx, owner, run.ServiceID, "service.investigation.saved", changes)
	}
	if auditErr != nil {
		if machinePrincipalID != 0 {
			return model.SavedInvestigationRun{}, fmt.Errorf("%w: machine investigation audit failed", service.ErrQueryBackendFailure)
		}
		return model.SavedInvestigationRun{}, auditErr
	}
	var displayName, email string
	_ = tx.QueryRowContext(ctx, `select coalesce(display_name,''), coalesce(email,'') from users where id=?`, owner).Scan(&displayName, &email)
	if err := tx.Commit(); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	run.ID, run.Visibility, run.OwnedByCaller, run.AuthorLabel, run.CapturedAt = uint64(id), visibility, true, investigationAuthorLabel(displayName, email), now
	return run, nil
}

func investigationAccessScopeSQL(ctx context.Context) (string, []any) {
	pred, args, restricted := accessScopePredicate(ctx, "r")
	if !restricted {
		return "", nil
	}
	return " and (" + pred + ")", args
}

func (r *InvestigationRunRepository) ListInvestigationRuns(ctx context.Context, owner uint64, limit int) ([]model.SavedInvestigationRun, error) {
	scopeSQL, scopeArgs := investigationAccessScopeSQL(ctx)
	args := make([]any, 0, 2+len(scopeArgs))
	args = append(args, owner)
	args = append(args, scopeArgs...)
	args = append(args, limit)
	rows, err := r.db.QueryContext(ctx, `select `+investigationRunColumns+investigationRunScope+`
		and i.owner_user_id=?`+scopeSQL+` order by i.id desc limit ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanInvestigationRunRows(rows, owner, limit)
}

// GetInvestigationRun reads exactly one owner's run; a foreign ID is no rows.
func (r *InvestigationRunRepository) GetInvestigationRun(ctx context.Context, owner, id uint64) (model.SavedInvestigationRun, error) {
	scopeSQL, scopeArgs := investigationAccessScopeSQL(ctx)
	args := make([]any, 0, 2+len(scopeArgs))
	args = append(args, id, owner)
	args = append(args, scopeArgs...)
	return scanInvestigationRun(r.db.QueryRowContext(ctx,
		`select `+investigationRunColumns+investigationRunScope+` and i.id=? and i.owner_user_id=?`+scopeSQL, args...), owner)
}

// ListVisibleInvestigationRuns lists runs visible to caller under the requested
// scope: all (owned or shared), personal (owned), or shared (all shared runs).
func (r *InvestigationRunRepository) ListVisibleInvestigationRuns(ctx context.Context, caller uint64, scope string, limit int) ([]model.SavedInvestigationRun, error) {
	scopeSQL, scopeArgs := investigationAccessScopeSQL(ctx)
	var (
		query string
		args  []any
	)
	switch scope {
	case model.InvestigationScopePersonal:
		query = `select ` + investigationRunColumns + investigationRunScope + ` and i.owner_user_id=?` + scopeSQL + ` order by i.id desc limit ?`
		args = append([]any{caller}, scopeArgs...)
		args = append(args, limit)
	case model.InvestigationScopeShared:
		query = `select ` + investigationRunColumns + investigationRunScope + ` and i.visibility='shared'` + scopeSQL + ` order by i.id desc limit ?`
		args = append(append([]any{}, scopeArgs...), limit)
	default:
		query = `select ` + investigationRunColumns + investigationRunScope + ` and (i.owner_user_id=? or i.visibility='shared')` + scopeSQL + ` order by i.id desc limit ?`
		args = append([]any{caller}, scopeArgs...)
		args = append(args, limit)
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanInvestigationRunRows(rows, caller, limit)
}

// GetVisibleInvestigationRun reads one run owned by caller or marked shared.
// Another operator's personal run resolves as sql.ErrNoRows.
func (r *InvestigationRunRepository) GetVisibleInvestigationRun(ctx context.Context, caller, id uint64) (model.SavedInvestigationRun, error) {
	scopeSQL, scopeArgs := investigationAccessScopeSQL(ctx)
	args := make([]any, 0, 2+len(scopeArgs))
	args = append(args, id, caller)
	args = append(args, scopeArgs...)
	return scanInvestigationRun(r.db.QueryRowContext(ctx,
		`select `+investigationRunColumns+investigationRunScope+` and i.id=? and (i.owner_user_id=? or i.visibility='shared')`+scopeSQL, args...), caller)
}

func scanInvestigationRunRows(rows *sql.Rows, caller uint64, limit int) ([]model.SavedInvestigationRun, error) {
	runs := make([]model.SavedInvestigationRun, 0, limit)
	for rows.Next() {
		run, err := scanInvestigationRun(rows, caller)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

func investigationAuthorLabel(displayName, email string) string {
	if trimmed := strings.TrimSpace(displayName); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(email)
}

func scanInvestigationRun(row interface{ Scan(...any) error }, caller uint64) (model.SavedInvestigationRun, error) {
	var (
		run         model.SavedInvestigationRun
		ownerID     uint64
		displayName string
		email       string
		parent      sql.Null[uint64]
		evidence    []byte
		capturedAt  time.Time
	)
	if err := row.Scan(&run.ID, &run.ServiceID, &run.EnvironmentID, &ownerID, &run.Visibility, &displayName, &email, &parent, &run.Conclusion, &evidence, &capturedAt); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if run.Visibility == "" {
		run.Visibility = model.InvestigationVisibilityPersonal
	}
	run.OwnedByCaller = ownerID == caller
	run.AuthorLabel = investigationAuthorLabel(displayName, email)
	if parent.Valid {
		run.ParentRunID = &parent.V
	}
	var capture investigationCapture
	if err := json.Unmarshal(evidence, &capture); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	run.Evidence, run.Execution, run.CapturedAt = capture.Service, capture.Execution, capturedAt.UTC()
	return run, nil
}
