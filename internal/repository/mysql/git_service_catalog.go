package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type gitCatalogState struct {
	resourceID, dependencyID, managedRelationID uint64
	managedDeps                                 map[uint64]uint64
	team, revision                              string
	lastAttemptID                               uint64
}

func isAllowedGitCatalogDependencyType(t model.ResourceType) bool {
	switch t {
	case model.ResourceTypeDatabaseInstance, model.ResourceTypeDatabaseCluster, model.ResourceTypeDatabaseProxy, model.ResourceTypeService:
		return true
	default:
		return false
	}
}

var gitServiceIdentity = model.ResourceExternalIdentifier{System: "controlhub-git", Value: model.GitServiceCatalogIdentity}

// SyncGitServiceCatalog updates only the catalog declaration and the edge it
// created. The existing collector ledger and observations carry presence.
func (r *ResourceRepository) SyncGitServiceCatalog(ctx context.Context, principalID uint64, scan model.GitServiceScan) (model.CollectorScanResult, error) {
	if principalID == 0 || scan.Validate() != nil {
		return "", service.ErrValidationFailed
	}
	payload, err := json.Marshal(scan)
	if err != nil {
		return "", err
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
	entry := model.CollectorScanLedgerEntry{
		MachinePrincipalID: principalID, CollectorScanID: "git-catalog:" + scan.ScanID,
		PayloadHash: sha256.Sum256(payload), Result: scan.Result, CompletedAt: time.Now().UTC(),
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
	var state gitCatalogState
	err = tx.QueryRowContext(ctx, `select coalesce(resource_id,0), declared_team, revision, coalesce(database_resource_id,0), coalesce(managed_relation_id,0), last_attempt_id
		from git_service_catalog where machine_principal_id=?`, principalID).Scan(&state.resourceID, &state.team, &state.revision, &state.dependencyID, &state.managedRelationID, &state.lastAttemptID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	state.managedDeps = make(map[uint64]uint64)
	depRows, err := tx.QueryContext(ctx, `select dependency_resource_id, coalesce(managed_relation_id,0) from git_service_catalog_dependencies where machine_principal_id=?`, principalID)
	if err != nil {
		return "", err
	}
	for depRows.Next() {
		var depID, relID uint64
		if err := depRows.Scan(&depID, &relID); err != nil {
			depRows.Close()
			return "", err
		}
		state.managedDeps[depID] = relID
	}
	depRows.Close()
	if err := depRows.Err(); err != nil {
		return "", err
	}
	if len(state.managedDeps) == 0 && state.dependencyID != 0 {
		state.managedDeps[state.dependencyID] = state.managedRelationID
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
	if len(seen) != 0 {
		if _, err := tx.ExecContext(ctx, `delete from git_service_catalog_dependencies where machine_principal_id=?`, principalID); err != nil {
			return "", err
		}
		sortedDepIDs := slices.Sorted(maps.Keys(state.managedDeps))
		for _, depID := range sortedDepIDs {
			relID := state.managedDeps[depID]
			if _, err := tx.ExecContext(ctx, `insert into git_service_catalog_dependencies
				(machine_principal_id, resource_id, dependency_resource_id, managed_relation_id)
				values (?, ?, ?, nullif(?,0))`, principalID, state.resourceID, depID, relID); err != nil {
				return "", err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	r.notifyReadModel(ctx)
	return entry.Result, nil
}

func applyGitServiceDeclaration(ctx context.Context, tx *sql.Tx, principalID uint64, state *gitCatalogState, scan model.GitServiceScan) error {
	var stagingID uint64
	if err := tx.QueryRowContext(ctx, `select id from environments where binary slug='staging'`).Scan(&stagingID); errors.Is(err, sql.ErrNoRows) {
		return service.ErrIngestionConflict
	} else if err != nil {
		return err
	}
	declaredDeps := scan.Service.EffectiveDependencies()
	depIDs := make([]uint64, 0, len(declaredDeps))
	seenDepIDs := make(map[uint64]struct{}, len(declaredDeps))
	for _, ext := range declaredDeps {
		depID, err := gitCatalogResourceID(ctx, tx, ext)
		if err != nil {
			return err
		}
		if depID == 0 {
			return service.ErrIngestionConflict
		}
		if _, dup := seenDepIDs[depID]; dup {
			return service.ErrIngestionConflict
		}
		seenDepIDs[depID] = struct{}{}
		depIDs = append(depIDs, depID)
	}
	serviceID, err := gitCatalogResourceID(ctx, tx, gitServiceIdentity)
	if err != nil {
		return err
	}
	if state.resourceID != 0 && state.resourceID != serviceID {
		return service.ErrIngestionConflict
	}
	lockIDs := make([]uint64, 0, 1+len(depIDs)+len(state.managedDeps)+1)
	lockIDs = append(lockIDs, serviceID)
	lockIDs = append(lockIDs, depIDs...)
	lockIDs = append(lockIDs, state.dependencyID)
	for oldDepID := range state.managedDeps {
		lockIDs = append(lockIDs, oldDepID)
	}
	if err := lockResourceRows(ctx, tx, lockIDs...); err != nil {
		return err
	}
	for i, depID := range depIDs {
		if serviceID != 0 && depID == serviceID {
			return service.ErrIngestionConflict
		}
		target, err := getResourceForUpdate(ctx, tx, depID)
		if err != nil {
			return err
		}
		if !isAllowedGitCatalogDependencyType(target.ResourceType) || target.EnvironmentID != stagingID || target.IsArchived() || !slices.Contains(target.ExternalIdentifiers, declaredDeps[i]) {
			return service.ErrIngestionConflict
		}
	}
	changes := make(map[uint64][]model.AuditChange)
	if serviceID == 0 {
		row := service.IngestionRow{
			EnvironmentID: stagingID, CIType: model.ResourceTypeService,
			Name: "controlhub-backend-staging", DisplayName: "ControlHub Backend (Staging)",
			ExternalIdentifiers: []model.ResourceExternalIdentifier{gitServiceIdentity},
			Profile:             map[string]any{"systemName": "ControlHub", "repositoryUrl": model.GitServiceCatalogRepository, "runtimeEnv": "staging"},
		}
		input := collectorIngestionCreateInput(row)
		input.ResourceSubtype = "api"
		serviceID, err = createResourceTx(ctx, tx, input, row.Profile)
		if err != nil {
			return err
		}
		diff := service.PreviewIngestion([]service.IngestionRow{row}, nil).Rows[0].Diff
		diff.Fields["identity.resourceSubtype"] = service.ValueDiff{After: input.ResourceSubtype}
		diff.Fields["lifecycleStatus"] = service.ValueDiff{After: input.LifecycleStatus}
		diff.Fields["origin"] = service.ValueDiff{After: input.Origin}
		changes[serviceID] = sourceIngestionAuditChanges(service.PreviewCreate, diff)
	} else {
		ci, err := getResourceForUpdate(ctx, tx, serviceID)
		if err != nil {
			return err
		}
		if ci.ResourceType != model.ResourceTypeService || ci.EnvironmentID != stagingID || ci.IsArchived() || !slices.Contains(ci.ExternalIdentifiers, gitServiceIdentity) {
			return service.ErrIngestionConflict
		}
	}
	oldSortedDeps := slices.Sorted(maps.Keys(state.managedDeps))
	state.resourceID = serviceID
	if err := syncGitCatalogRelations(ctx, tx, state, depIDs, changes); err != nil {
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
	primaryDepID := depIDs[0]
	if state.dependencyID != primaryDepID {
		changes[serviceID] = append(changes[serviceID], model.AuditChange{Field: "gitCatalog.databaseResourceId", Operation: model.AuditChangeUpdate, Before: strconv.FormatUint(state.dependencyID, 10), After: strconv.FormatUint(primaryDepID, 10)})
	}
	newSortedDeps := slices.Sorted(maps.Keys(state.managedDeps))
	if (len(oldSortedDeps) > 1 || len(newSortedDeps) > 1) && !slices.Equal(oldSortedDeps, newSortedDeps) {
		changes[serviceID] = append(changes[serviceID], model.AuditChange{Field: "gitCatalog.dependencyResourceIds", Operation: model.AuditChangeUpdate, Before: oldSortedDeps, After: newSortedDeps})
	}
	state.team, state.revision, state.dependencyID = scan.Service.DeclaredTeam, scan.Revision, primaryDepID
	state.managedRelationID = state.managedDeps[primaryDepID]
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

func syncGitCatalogRelations(ctx context.Context, tx *sql.Tx, state *gitCatalogState, targets []uint64, changes map[uint64][]model.AuditChange) error {
	relation := model.RelationTypeDependsOn
	from := state.resourceID
	targetSet := make(map[uint64]struct{}, len(targets))
	for _, target := range targets {
		targetSet[target] = struct{}{}
	}
	oldDepIDs := slices.Sorted(maps.Keys(state.managedDeps))
	for _, oldDep := range oldDepIDs {
		if _, keep := targetSet[oldDep]; keep {
			continue
		}
		if managedRelID := state.managedDeps[oldDep]; managedRelID != 0 {
			result, err := tx.ExecContext(ctx, `delete from resource_relations where id=? and from_resource_id=? and to_resource_id=? and relation_type=?`, managedRelID, from, oldDep, relation)
			if err != nil {
				return err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if affected != 0 {
				addRelationAuditChanges(changes, from, oldDep, relation, model.AuditChangeRemove)
			}
		}
		delete(state.managedDeps, oldDep)
	}
	for _, target := range targets {
		var existing uint64
		err := tx.QueryRowContext(ctx, `select id from resource_relations where from_resource_id=? and to_resource_id=? and relation_type=?`, from, target, relation).Scan(&existing)
		if err == nil {
			if existing != state.managedDeps[target] {
				state.managedDeps[target] = 0
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		edge, err := insertRelation(ctx, tx, model.RelationCreateInput{FromResourceID: from, ToResourceID: target, RelationType: relation})
		if err != nil {
			return err
		}
		state.managedDeps[target] = edge.ID
		addRelationAuditChanges(changes, from, target, relation, model.AuditChangeAdd)
	}
	return nil
}

func (r *ResourceRepository) getGitServiceCatalog(ctx context.Context, resourceID uint64) (*model.GitServiceCatalog, error) {
	view := model.GitServiceCatalog{Repository: model.GitServiceCatalogRepository}
	var principalID uint64
	err := r.db.QueryRowContext(ctx, `select catalog.machine_principal_id,catalog.declared_team,catalog.revision,catalog.database_resource_id,attempt.completed_at,
		attempt.result,success.completed_at,presence.missing_since
		from git_service_catalog catalog join collector_scan_ledger attempt on attempt.id=catalog.last_attempt_id
		join collector_scan_ledger success on success.id=catalog.last_success_id
		left join collector_ci_scan_states presence on presence.resource_id=catalog.resource_id and presence.machine_principal_id=catalog.machine_principal_id
		where catalog.resource_id=?`, resourceID).Scan(&principalID, &view.DeclaredTeam, &view.Revision, &view.DatabaseResourceID, &view.LastAttemptAt,
		&view.LastAttemptResult, &view.LastSuccessAt, &view.MissingSince)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, `select dependency_resource_id from git_service_catalog_dependencies where resource_id=? and machine_principal_id=? order by dependency_resource_id`, resourceID, principalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var depID uint64
		if err := rows.Scan(&depID); err != nil {
			return nil, err
		}
		view.DependencyResourceIDs = append(view.DependencyResourceIDs, depID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &view, nil
}
