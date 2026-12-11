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
)

const nonProductionDeploymentEnvironment = `e.tier in ('staging','development','test')`
const deploymentColumns = `event_id,service_resource_id,environment_id,deployed_at,source_url`

type DeploymentRepository struct{ db *sql.DB }

func NewDeploymentRepository(db *sql.DB) *DeploymentRepository { return &DeploymentRepository{db: db} }

// IsDeploymentEnvironment gates DeploymentService investigation paths (which
// admit personal machine tokens) strictly to non-production tiers ([P0-3]).
// Completed deployment receipt recording and listing remain enabled across all
// environment tiers including production per v1.2.0 ADR-1.
func (r *DeploymentRepository) IsDeploymentEnvironment(ctx context.Context, id uint64) (bool, error) {
	var allowed bool
	err := r.db.QueryRowContext(ctx, `select exists (select 1 from environments e where e.id=? and `+nonProductionDeploymentEnvironment+`)`, id).Scan(&allowed)
	return allowed, err
}

func (r *DeploymentRepository) RecordDeployment(ctx context.Context, actor service.DeploymentActor, receipt model.DeploymentReceipt, recordedAt time.Time) (model.DeploymentReceipt, error) {
	if !actor.Valid() {
		return model.DeploymentReceipt{}, service.ErrValidationFailed
	}
	// A concurrent insert may commit between the initial replay check and the insert.
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DeploymentReceipt{}, err
	}
	defer tx.Rollback()

	replay := func() (model.DeploymentReceipt, error) {
		stored, err := scanDeployment(tx.QueryRowContext(ctx, `select `+deploymentColumns+` from service_deployments where event_id=?`, receipt.EventID))
		if err != nil {
			return model.DeploymentReceipt{}, err
		}
		if stored.ServiceID != receipt.ServiceID || stored.EnvironmentID != receipt.EnvironmentID || !stored.DeployedAt.Equal(receipt.DeployedAt) || stored.SourceURL != receipt.SourceURL {
			return model.DeploymentReceipt{}, service.ErrDeploymentReceiptConflict
		}
		return stored, nil
	}
	if stored, err := replay(); !errors.Is(err, sql.ErrNoRows) {
		return stored, err
	}

	// Lock the service and its Environment while validating and writing a new receipt.
	// Per v1.2.0 ADR-1, completed deployment receipts are accepted across all
	// canonical environment tiers including production so P1/P2 incidents
	// correlate recent 24-hour releases.
	var serviceID uint64
	err = tx.QueryRowContext(ctx, `select r.id from resources r join environments e on e.id=r.environment_id
		where r.id=? and r.environment_id=? and r.resource_type='service' and r.archived_at is null for update`, receipt.ServiceID, receipt.EnvironmentID).Scan(&serviceID)
	if errors.Is(err, sql.ErrNoRows) {
		if stored, err := replay(); !errors.Is(err, sql.ErrNoRows) {
			return stored, err
		}
		return model.DeploymentReceipt{}, service.ErrResourceNotFound
	}
	if err != nil {
		return model.DeploymentReceipt{}, err
	}
	var actorUser, actorMachine any
	if actor.UserID != 0 {
		actorUser = actor.UserID
	} else {
		actorMachine = actor.MachinePrincipalID
	}
	_, err = tx.ExecContext(ctx, `insert into service_deployments (`+deploymentColumns+`,actor_user_id,actor_machine_principal_id,recorded_at) values (?,?,?,?,?,?,?,?)`,
		receipt.EventID, serviceID, receipt.EnvironmentID, receipt.DeployedAt, receipt.SourceURL, actorUser, actorMachine, recordedAt)
	if isDuplicateKey(err) {
		return replay()
	}
	if err != nil {
		return model.DeploymentReceipt{}, err
	}
	changes := []model.AuditChange{
		{Field: "deployment.eventId", Operation: model.AuditChangeAdd, After: receipt.EventID},
		{Field: "deployment.environmentId", Operation: model.AuditChangeAdd, After: receipt.EnvironmentID},
		{Field: "deployment.deployedAt", Operation: model.AuditChangeAdd, After: receipt.DeployedAt},
		{Field: "deployment.sourceUrl", Operation: model.AuditChangeAdd, After: receipt.SourceURL},
	}
	if actor.UserID != 0 {
		err = insertInventoryAuditTx(ctx, tx, actor.UserID, serviceID, "service.deployment.completed", changes)
	} else {
		err = insertMachineInventoryAuditTx(ctx, tx, actor.MachinePrincipalID, serviceID, "service.deployment.completed", changes)
	}
	if err != nil {
		return model.DeploymentReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DeploymentReceipt{}, err
	}
	return receipt, nil
}

func insertMachineInventoryAuditTx(ctx context.Context, tx *sql.Tx, machinePrincipalID, targetResourceID uint64, eventType string, changes []model.AuditChange) error {
	changesJSON, err := json.Marshal(changes)
	if err != nil {
		return fmt.Errorf("marshal inventory audit changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `insert into audit_events
		(actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes)
		values (NULL, ?, ?, ?, 'success', ?)`, machinePrincipalID, targetResourceID, eventType, changesJSON); err != nil {
		return fmt.Errorf("insert inventory audit event: %w", err)
	}
	return nil
}

func scanDeployment(row interface{ Scan(...any) error }) (model.DeploymentReceipt, error) {
	var receipt model.DeploymentReceipt
	err := row.Scan(&receipt.EventID, &receipt.ServiceID, &receipt.EnvironmentID, &receipt.DeployedAt, &receipt.SourceURL)
	receipt.DeployedAt = receipt.DeployedAt.UTC()
	return receipt, err
}

func (r *DeploymentRepository) ListDeployments(ctx context.Context, environment uint64, ids []uint64, from, through time.Time, limit int) ([]model.DeploymentReceipt, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(ids)+4)
	args = append(args, environment, from, through)
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, limit)
	rows, err := r.db.QueryContext(ctx, `select `+deploymentColumns+` from service_deployments
		where environment_id=? and deployed_at>=? and deployed_at<=? and service_resource_id in (`+buildInClause(len(ids))+`)
		order by deployed_at desc,event_id limit ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var receipts []model.DeploymentReceipt
	for rows.Next() {
		receipt, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

func (r *DeploymentRepository) DeploymentServiceEvidence(ctx context.Context, ids []uint64) (map[uint64]model.DeploymentServiceEvidence, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx, `select r.id,coalesce(o.name,''),catalog.declared_team,catalog.database_resource_id,
		attempt.result,attempt.completed_at,success.completed_at,presence.missing_since
		from resources r left join owners o on o.id=r.owner_id
		left join git_service_catalog catalog on catalog.resource_id=r.id
		left join collector_scan_ledger attempt on attempt.id=catalog.last_attempt_id
		left join collector_scan_ledger success on success.id=catalog.last_success_id
		left join collector_ci_scan_states presence on presence.resource_id=catalog.resource_id and presence.machine_principal_id=catalog.machine_principal_id
		where r.id in (`+buildInClause(len(ids))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	evidence := make(map[uint64]model.DeploymentServiceEvidence, len(ids))
	for rows.Next() {
		var id uint64
		var item model.DeploymentServiceEvidence
		var team, result sql.NullString
		var database nullableUint64
		var lastAttempt, lastSuccess, missing sql.NullTime
		if err := rows.Scan(&id, &item.Owner, &team, &database, &result, &lastAttempt, &lastSuccess, &missing); err != nil {
			return nil, err
		}
		if database.Valid && lastSuccess.Valid {
			item.Catalog = &model.GitServiceCatalog{
				DeclaredTeam: team.String, DatabaseResourceID: database.Uint64,
				LastAttemptResult: model.CollectorScanResult(result.String), LastAttemptAt: lastAttempt.Time.UTC(), LastSuccessAt: lastSuccess.Time.UTC(),
			}
			if missing.Valid {
				stamp := missing.Time.UTC()
				item.Catalog.MissingSince = &stamp
			}
		}
		evidence[id] = item
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	depRows, err := r.db.QueryContext(ctx, `select d.resource_id, d.dependency_resource_id
		from git_service_catalog_dependencies d
		join git_service_catalog c
		  on c.machine_principal_id = d.machine_principal_id
		 and c.resource_id = d.resource_id
		where d.resource_id in (`+buildInClause(len(ids))+`)
		order by d.resource_id, d.dependency_resource_id`, args...)
	if err != nil {
		return nil, err
	}
	defer depRows.Close()
	for depRows.Next() {
		var serviceID, depID uint64
		if err := depRows.Scan(&serviceID, &depID); err != nil {
			return nil, err
		}
		if item, ok := evidence[serviceID]; ok && item.Catalog != nil {
			item.Catalog.DependencyResourceIDs = append(item.Catalog.DependencyResourceIDs, depID)
			evidence[serviceID] = item
		}
	}
	return evidence, depRows.Err()
}
