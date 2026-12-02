package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type gitCatalogState struct {
	resourceID, dependencyID, managedRelationID uint64
	team, revision                              string
	lastAttemptID                               uint64
}

var gitServiceIdentity = model.ResourceExternalIdentifier{System: "controlhub-git", Value: model.GitServiceCatalogIdentity}

// SyncGitServiceCatalog updates only the catalog declaration and the edge it
// created. The existing collector ledger and observations carry presence.
func (r *ResourceRepository) SyncGitServiceCatalog(ctx context.Context, principalID uint64, scan model.GitServiceScan) (model.CollectorScanResult, error) {
	if principalID == 0 {
		return "", service.ErrValidationFailed
	}
	// The scan ID is part of the ledger payload, so a retry is compared before
	// the store can be adopted or imported as the dedicated collector.
	payload, err := json.Marshal(scan)
	if err != nil {
		return "", err
	}
	entry := model.CollectorScanLedgerEntry{
		MachinePrincipalID: principalID, CollectorScanID: "git-catalog:" + scan.ScanID,
		PayloadHash: sha256.Sum256(payload), Result: scan.Result, CompletedAt: time.Now().UTC(),
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var owner sql.NullInt64
	if err := tx.QueryRowContext(ctx, `select owner_user_id from machine_principals where id=? for update`, principalID).Scan(&owner); err != nil {
		return "", err
	}
	if owner.Valid {
		return "", service.ErrMachineScopeDenied
	}
	var priorResult model.CollectorScanResult
	var priorHash []byte
	err = tx.QueryRowContext(ctx, `select result, payload_hash from collector_scan_ledger where machine_principal_id=? and collector_scan_id=?`, principalID, entry.CollectorScanID).Scan(&priorResult, &priorHash)
	if err == nil {
		if !slices.Equal(priorHash, entry.PayloadHash[:]) {
			return "", service.ErrCollectorScanConflict
		}
		return priorResult, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err := scan.Validate(); err != nil {
		return "", fmt.Errorf("%w: %v", service.ErrValidationFailed, err)
	}
	entry.Result = scan.Result
	var state gitCatalogState
	err = tx.QueryRowContext(ctx, `select coalesce(resource_id,0), declared_team, revision, coalesce(database_resource_id,0), coalesce(managed_relation_id,0), last_attempt_id
		from git_service_catalog where machine_principal_id=?`, principalID).Scan(&state.resourceID, &state.team, &state.revision, &state.dependencyID, &state.managedRelationID, &state.lastAttemptID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var seen []uint64
	if scan.Service != nil {
		err := applyGitServiceDeclaration(ctx, tx, principalID, &state, scan)
		switch {
		case errors.Is(err, service.ErrIngestionConflict):
			entry.Result = model.CollectorScanResultIncomplete
		case err != nil:
			return "", err
		default:
			seen = []uint64{state.resourceID}
		}
	}
	ledgerID, err := ApplyCollectorScan(ctx, tx, entry, seen)
	if err != nil {
		return "", mapCollectorScanError(err)
	}
	if state.lastAttemptID == 0 {
		if _, err := tx.ExecContext(ctx, `insert into git_service_catalog (machine_principal_id,last_attempt_id) values (?,?)`, principalID, ledgerID); err != nil {
			return "", err
		}
	}
	var successID any
	if len(seen) != 0 {
		successID = ledgerID
	}
	if _, err := tx.ExecContext(ctx, `update git_service_catalog set resource_id=nullif(?,0), declared_team=?, revision=?,
		database_resource_id=nullif(?,0), managed_relation_id=nullif(?,0), last_attempt_id=?, last_success_id=coalesce(?,last_success_id)
		where machine_principal_id=?`, state.resourceID, state.team, state.revision, state.dependencyID, state.managedRelationID, ledgerID, successID, principalID); err != nil {
		return "", err
	}
	return entry.Result, tx.Commit()
}

func applyGitServiceDeclaration(ctx context.Context, tx *sql.Tx, principalID uint64, state *gitCatalogState, scan model.GitServiceScan) error {
	var stagingID uint64
	if err := tx.QueryRowContext(ctx, `select id from environments where binary slug='staging'`).Scan(&stagingID); errors.Is(err, sql.ErrNoRows) {
		return service.ErrIngestionConflict
	} else if err != nil {
		return err
	}
	databaseID, err := gitCatalogResourceID(ctx, tx, scan.Service.Database)
	if err != nil {
		return err
	}
	if databaseID == 0 {
		return service.ErrIngestionConflict
	}
	serviceID, err := gitCatalogResourceID(ctx, tx, gitServiceIdentity)
	if err != nil {
		return err
	}
	if state.resourceID != 0 && state.resourceID != serviceID {
		return service.ErrIngestionConflict
	}
	if err := lockResourceRows(ctx, tx, serviceID, databaseID, state.dependencyID); err != nil {
		return err
	}
	target, err := getResourceForUpdate(ctx, tx, databaseID)
	if err != nil {
		return err
	}
	if target.ResourceType != model.ResourceTypeDatabaseInstance || target.EnvironmentID != stagingID || target.IsArchived() || !slices.Contains(target.ExternalIdentifiers, scan.Service.Database) {
		return service.ErrIngestionConflict
	}
	changes := make(map[uint64][]model.AuditChange)
	var created *service.IngestionRow
	if serviceID == 0 {
		row := service.IngestionRow{EnvironmentID: stagingID, CIType: model.ResourceTypeService, Name: "controlhub-backend-staging", DisplayName: "ControlHub Backend (Staging)", ExternalIdentifiers: []model.ResourceExternalIdentifier{gitServiceIdentity}, Profile: map[string]any{"systemName": "ControlHub", "repositoryUrl": model.GitServiceCatalogRepository, "runtimeEnv": "staging"}}
		input := collectorIngestionCreateInput(row)
		input.ResourceSubtype = "api"
		serviceID, err = createResourceTx(ctx, tx, input, row.Profile)
		if err != nil {
			return err
		}
		created = &row
	} else {
		ci, err := getResourceForUpdate(ctx, tx, serviceID)
		if err != nil {
			return err
		}
		if ci.ResourceType != model.ResourceTypeService || ci.EnvironmentID != stagingID || ci.IsArchived() || !slices.Contains(ci.ExternalIdentifiers, gitServiceIdentity) {
			return service.ErrIngestionConflict
		}
	}
	state.resourceID = serviceID
	if err := syncGitCatalogRelation(ctx, tx, state, databaseID, changes); err != nil {
		return err
	}
	for _, field := range []struct{ name, before, after string }{
		{"gitCatalog.declaredTeam", state.team, scan.Service.DeclaredTeam},
		{"gitCatalog.revision", state.revision, scan.Revision},
	} {
		if field.before != field.after {
			changes[serviceID] = append(changes[serviceID], model.AuditChange{Field: field.name, Operation: model.AuditChangeUpdate, Before: field.before, After: field.after})
		}
	}
	if state.dependencyID != databaseID {
		changes[serviceID] = append(changes[serviceID], model.AuditChange{Field: "gitCatalog.databaseResourceId", Operation: model.AuditChangeUpdate, Before: strconv.FormatUint(state.dependencyID, 10), After: strconv.FormatUint(databaseID, 10)})
	}
	state.team, state.revision, state.dependencyID = scan.Service.DeclaredTeam, scan.Revision, databaseID
	if created != nil {
		// Record every identity value this creation wrote, so first discovery
		// carries the same field evidence as any later source change.
		creation := []model.AuditChange{
			{Field: "identity.resourceType", Operation: model.AuditChangeAdd, After: created.CIType},
			{Field: "identity.resourceSubtype", Operation: model.AuditChangeAdd, After: "api"},
			{Field: "identity.name", Operation: model.AuditChangeAdd, After: created.Name},
			{Field: "identity.displayName", Operation: model.AuditChangeAdd, After: created.DisplayName},
			{Field: "environmentId", Operation: model.AuditChangeAdd, After: created.EnvironmentID},
			{Field: "identity.externalIdentifiers", Operation: model.AuditChangeAdd, After: created.ExternalIdentifiers},
		}
		changes[serviceID] = append(creation, auditMapChanges("profile.", nil, created.Profile)...)
	}
	return insertCollectorIngestionAudits(ctx, tx, principalID, changes)
}

func gitCatalogResourceID(ctx context.Context, tx *sql.Tx, external model.ResourceExternalIdentifier) (uint64, error) {
	var id uint64
	err := tx.QueryRowContext(ctx, `select resource_id from resource_external_identifiers where external_system=? and external_value=?`, external.System, external.Value).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func syncGitCatalogRelation(ctx context.Context, tx *sql.Tx, state *gitCatalogState, target uint64, changes map[uint64][]model.AuditChange) error {
	relation := model.RelationTypeDependsOn
	from := state.resourceID
	if state.managedRelationID != 0 && state.dependencyID != target {
		result, err := tx.ExecContext(ctx, `delete from resource_relations where id=? and from_resource_id=? and to_resource_id=? and relation_type=?`, state.managedRelationID, from, state.dependencyID, relation)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 0 {
			addRelationAuditChanges(changes, from, state.dependencyID, relation, model.AuditChangeRemove)
		}
		state.managedRelationID = 0
	}
	var existing uint64
	err := tx.QueryRowContext(ctx, `select id from resource_relations where from_resource_id=? and to_resource_id=? and relation_type=?`, from, target, relation).Scan(&existing)
	if err == nil {
		if existing != state.managedRelationID {
			state.managedRelationID = 0
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	edge, err := insertRelation(ctx, tx, model.RelationCreateInput{FromResourceID: from, ToResourceID: target, RelationType: relation})
	if err != nil {
		return err
	}
	state.managedRelationID = edge.ID
	addRelationAuditChanges(changes, from, target, relation, model.AuditChangeAdd)
	return nil
}

func (r *ResourceRepository) getGitServiceCatalog(ctx context.Context, resourceID uint64) (*model.GitServiceCatalog, error) {
	view := model.GitServiceCatalog{Repository: model.GitServiceCatalogRepository}
	err := r.db.QueryRowContext(ctx, `select catalog.declared_team,catalog.revision,catalog.database_resource_id,attempt.completed_at,
		attempt.result,success.completed_at,presence.missing_since
		from git_service_catalog catalog join collector_scan_ledger attempt on attempt.id=catalog.last_attempt_id
		join collector_scan_ledger success on success.id=catalog.last_success_id
		left join collector_ci_scan_states presence on presence.resource_id=catalog.resource_id and presence.machine_principal_id=catalog.machine_principal_id
		where catalog.resource_id=?`, resourceID).Scan(&view.DeclaredTeam, &view.Revision, &view.DatabaseResourceID, &view.LastAttemptAt,
		&view.LastAttemptResult, &view.LastSuccessAt, &view.MissingSince)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &view, nil
}
