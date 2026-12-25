package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	maxClusterMaintenanceBFSNodes = 256
	maxClusterScopeLockRetries    = 3
)

var errClusterScopeChanged = errors.New("cluster maintenance scope changed while acquiring resource locks")

func clusterMaintenanceScopesEqual(a, b ClusterMaintenanceScope) bool {
	return a.ClusterLockKey == b.ClusterLockKey &&
		a.ClusterKeySource == b.ClusterKeySource &&
		slices.Equal(a.MemberResourceIDs, b.MemberResourceIDs) &&
		slices.Equal(a.AllNodeIDs, b.AllNodeIDs)
}

// resolveAndLockClusterScopeTx resolves the connected cluster component, locks
// every discovered resource row in deterministic ascending ID order, and
// re-resolves the component inside the same READ COMMITTED transaction under
// those locks. If topology changed while waiting on resource locks, it returns
// errClusterScopeChanged so the caller cleanly restarts the transaction and
// re-acquires locks strictly in ascending order (preventing stale membership
// and lock-order inversion deadlocks).
func resolveAndLockClusterScopeTx(ctx context.Context, tx *sql.Tx, targetResourceID uint64) (ClusterMaintenanceScope, error) {
	scope1, err := ResolveClusterMaintenanceScopeTx(ctx, tx, targetResourceID)
	if err != nil {
		return ClusterMaintenanceScope{}, err
	}
	if err := lockResourcesAscendingForUpdateTx(ctx, tx, scope1.AllNodeIDs); err != nil {
		return ClusterMaintenanceScope{}, err
	}
	scope2, err := ResolveClusterMaintenanceScopeTx(ctx, tx, targetResourceID)
	if err != nil {
		return ClusterMaintenanceScope{}, err
	}
	if !clusterMaintenanceScopesEqual(scope1, scope2) {
		return ClusterMaintenanceScope{}, errClusterScopeChanged
	}
	return scope2, nil
}

// ClusterMaintenanceScope captures the deterministic connected component and
// canonical cluster lock key for a target database resource.
type ClusterMaintenanceScope struct {
	ClusterLockKey    string
	ClusterKeySource  string
	MemberResourceIDs []uint64 // sorted ascending non-cluster member resource IDs
	AllNodeIDs        []uint64 // sorted ascending union of cluster + member resource IDs for FOR UPDATE locking
}

// ResolveClusterMaintenanceScopeTx executes a deterministic bounded BFS (max
// 256 nodes, failing closed on overflow) starting at targetResourceID across:
//  1. resource_relations member_of (bidirectional, including sibling instances of the same database_cluster)
//  2. resource_relations replicates_to (bidirectional, multi-hop chains)
//  3. db_diagnostic_targets.monitored_replica_resource_ids_json (bidirectional)
//
// Resolution precedence:
//   - cluster:<minDatabaseClusterID> (database_cluster) when any active database_cluster is in component
//   - topo:<minInstanceID> (replication_topology) when >= 2 instances are in component
//   - instance:<targetResourceID> (standalone_instance) otherwise
func ResolveClusterMaintenanceScopeTx(ctx context.Context, q sqlQuerier, targetResourceID uint64) (ClusterMaintenanceScope, error) {
	if targetResourceID == 0 {
		return ClusterMaintenanceScope{}, fmt.Errorf("target resource id must be positive")
	}

	visited := map[uint64]struct{}{targetResourceID: {}}
	frontier := []uint64{targetResourceID}

	for len(frontier) > 0 {
		neighbors, err := expandClusterMaintenanceNeighborsQ(ctx, q, frontier, targetResourceID)
		if err != nil {
			return ClusterMaintenanceScope{}, err
		}
		nextFrontier := make([]uint64, 0)
		for _, nid := range neighbors {
			if nid == 0 {
				continue
			}
			if _, seen := visited[nid]; seen {
				continue
			}
			if len(visited) >= maxClusterMaintenanceBFSNodes {
				return ClusterMaintenanceScope{}, fmt.Errorf("cluster maintenance scope exceeded safety cap of %d nodes", maxClusterMaintenanceBFSNodes)
			}
			visited[nid] = struct{}{}
			nextFrontier = append(nextFrontier, nid)
		}
		slices.Sort(nextFrontier)
		frontier = nextFrontier
	}

	allVisited := make([]uint64, 0, len(visited))
	for id := range visited {
		allVisited = append(allVisited, id)
	}
	slices.Sort(allVisited)

	args := make([]any, 0, len(allVisited))
	for _, id := range allVisited {
		args = append(args, id)
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id, resource_type, archived_at
		FROM resources
		WHERE id IN (`+buildInClause(len(allVisited))+`)
		ORDER BY id ASC
	`, args...)
	if err != nil {
		return ClusterMaintenanceScope{}, fmt.Errorf("classify cluster maintenance scope resources: %w", err)
	}
	defer rows.Close()

	clusterIDs := make([]uint64, 0, 2)
	memberIDs := make([]uint64, 0, len(allVisited))
	allNodes := make([]uint64, 0, len(allVisited))
	targetIsCluster := false
	targetSeen := false
	for rows.Next() {
		var (
			id         uint64
			resType    string
			archivedAt sql.NullTime
		)
		if scanErr := rows.Scan(&id, &resType, &archivedAt); scanErr != nil {
			return ClusterMaintenanceScope{}, scanErr
		}
		if archivedAt.Valid && id != targetResourceID {
			continue
		}
		if id == targetResourceID {
			targetSeen = true
		}
		allNodes = append(allNodes, id)
		if resType == string(model.ResourceTypeDatabaseCluster) {
			clusterIDs = append(clusterIDs, id)
			if id == targetResourceID {
				targetIsCluster = true
			}
		} else {
			memberIDs = append(memberIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return ClusterMaintenanceScope{}, err
	}
	if !targetSeen {
		allNodes = append(allNodes, targetResourceID)
		memberIDs = append(memberIDs, targetResourceID)
	} else if !targetIsCluster && !slices.Contains(memberIDs, targetResourceID) {
		memberIDs = append(memberIDs, targetResourceID)
	}
	slices.Sort(clusterIDs)
	slices.Sort(memberIDs)
	slices.Sort(allNodes)

	scope := ClusterMaintenanceScope{
		MemberResourceIDs: memberIDs,
		AllNodeIDs:        allNodes,
	}
	switch {
	case len(clusterIDs) > 0:
		scope.ClusterLockKey = fmt.Sprintf("cluster:%d", clusterIDs[0])
		scope.ClusterKeySource = model.ClusterKeySourceDatabaseCluster
	case len(memberIDs) >= 2:
		scope.ClusterLockKey = fmt.Sprintf("topo:%d", memberIDs[0])
		scope.ClusterKeySource = model.ClusterKeySourceReplicationTopology
	default:
		scope.ClusterLockKey = fmt.Sprintf("instance:%d", targetResourceID)
		scope.ClusterKeySource = model.ClusterKeySourceStandaloneInstance
	}
	return scope, nil
}

func expandClusterMaintenanceNeighborsQ(
	ctx context.Context,
	q sqlQuerier,
	frontier []uint64,
	targetResourceID uint64,
) ([]uint64, error) {
	if len(frontier) == 0 {
		return nil, nil
	}
	inClause := buildInClause(len(frontier))
	neighborSet := make(map[uint64]struct{})

	// 1 & 2. Bidirectional resource_relations member_of (DB cluster/instance) and replicates_to.
	relArgs := make([]any, 0, len(frontier)*4+4)
	for _, id := range frontier {
		relArgs = append(relArgs, id)
	}
	relArgs = append(relArgs, targetResourceID)
	for _, id := range frontier {
		relArgs = append(relArgs, id)
	}
	relArgs = append(relArgs, targetResourceID)
	for _, id := range frontier {
		relArgs = append(relArgs, id)
	}
	relArgs = append(relArgs, targetResourceID)
	for _, id := range frontier {
		relArgs = append(relArgs, id)
	}
	relArgs = append(relArgs, targetResourceID)

	relRows, err := q.QueryContext(ctx, `
		SELECT DISTINCT neighbor_id
		FROM (
			SELECT rr.to_resource_id AS neighbor_id
			FROM resource_relations rr
			JOIN resources r ON r.id = rr.to_resource_id
			WHERE rr.from_resource_id IN (`+inClause+`)
			  AND rr.relation_type = 'member_of'
			  AND r.resource_type IN ('database_cluster','database_instance')
			  AND (r.archived_at IS NULL OR r.id = ?)
			UNION
			SELECT rr.from_resource_id AS neighbor_id
			FROM resource_relations rr
			JOIN resources r ON r.id = rr.from_resource_id
			WHERE rr.to_resource_id IN (`+inClause+`)
			  AND rr.relation_type = 'member_of'
			  AND r.resource_type IN ('database_cluster','database_instance')
			  AND (r.archived_at IS NULL OR r.id = ?)
			UNION
			SELECT rr.to_resource_id AS neighbor_id
			FROM resource_relations rr
			JOIN resources r ON r.id = rr.to_resource_id
			WHERE rr.from_resource_id IN (`+inClause+`)
			  AND rr.relation_type = 'replicates_to'
			  AND (r.archived_at IS NULL OR r.id = ?)
			UNION
			SELECT rr.from_resource_id AS neighbor_id
			FROM resource_relations rr
			JOIN resources r ON r.id = rr.from_resource_id
			WHERE rr.to_resource_id IN (`+inClause+`)
			  AND rr.relation_type = 'replicates_to'
			  AND (r.archived_at IS NULL OR r.id = ?)
		) rel_neighbors
		ORDER BY neighbor_id ASC
	`, relArgs...)
	if err != nil {
		return nil, fmt.Errorf("expand cluster relation neighbors: %w", err)
	}
	for relRows.Next() {
		var nid uint64
		if scanErr := relRows.Scan(&nid); scanErr != nil {
			_ = relRows.Close()
			return nil, scanErr
		}
		if nid > 0 {
			neighborSet[nid] = struct{}{}
		}
	}
	if err := relRows.Err(); err != nil {
		_ = relRows.Close()
		return nil, err
	}
	_ = relRows.Close()

	// 3a. Forward db_diagnostic_targets.monitored_replica_resource_ids_json.
	fwdArgs := make([]any, 0, len(frontier))
	for _, id := range frontier {
		fwdArgs = append(fwdArgs, id)
	}
	fwdRows, err := q.QueryContext(ctx, `
		SELECT monitored_replica_resource_ids_json
		FROM db_diagnostic_targets
		WHERE resource_id IN (`+inClause+`)
		  AND monitored_replica_resource_ids_json IS NOT NULL
	`, fwdArgs...)
	if err != nil {
		return nil, fmt.Errorf("expand cluster monitored replica forward neighbors: %w", err)
	}
	candReplicas := make([]uint64, 0)
	for fwdRows.Next() {
		var raw []byte
		if scanErr := fwdRows.Scan(&raw); scanErr != nil {
			_ = fwdRows.Close()
			return nil, scanErr
		}
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var ids []uint64
		if json.Unmarshal(raw, &ids) == nil {
			for _, rid := range ids {
				if rid > 0 {
					candReplicas = append(candReplicas, rid)
				}
			}
		}
	}
	if err := fwdRows.Err(); err != nil {
		_ = fwdRows.Close()
		return nil, err
	}
	_ = fwdRows.Close()

	if len(candReplicas) > 0 {
		slices.Sort(candReplicas)
		candReplicas = slices.Compact(candReplicas)
		verArgs := make([]any, 0, len(candReplicas)+1)
		for _, rid := range candReplicas {
			verArgs = append(verArgs, rid)
		}
		verArgs = append(verArgs, targetResourceID)
		verRows, vErr := q.QueryContext(ctx, `
			SELECT id FROM resources
			WHERE id IN (`+buildInClause(len(candReplicas))+`)
			  AND (archived_at IS NULL OR id = ?)
		`, verArgs...)
		if vErr != nil {
			return nil, fmt.Errorf("verify monitored replica neighbors: %w", vErr)
		}
		for verRows.Next() {
			var rid uint64
			if scanErr := verRows.Scan(&rid); scanErr != nil {
				_ = verRows.Close()
				return nil, scanErr
			}
			neighborSet[rid] = struct{}{}
		}
		if err := verRows.Err(); err != nil {
			_ = verRows.Close()
			return nil, err
		}
		_ = verRows.Close()
	}

	// 3b. Reverse db_diagnostic_targets.monitored_replica_resource_ids_json.
	revConds := make([]string, 0, len(frontier))
	revArgs := make([]any, 0, len(frontier)+1)
	for _, id := range frontier {
		revConds = append(revConds, `JSON_CONTAINS(t.monitored_replica_resource_ids_json, CAST(? AS JSON))`)
		revArgs = append(revArgs, fmt.Sprintf("%d", id))
	}
	revArgs = append(revArgs, targetResourceID)
	revRows, err := q.QueryContext(ctx, `
		SELECT DISTINCT t.resource_id
		FROM db_diagnostic_targets t
		JOIN resources r ON r.id = t.resource_id
		WHERE t.monitored_replica_resource_ids_json IS NOT NULL
		  AND (`+strings.Join(revConds, " OR ")+`)
		  AND (r.archived_at IS NULL OR r.id = ?)
	`, revArgs...)
	if err != nil {
		return nil, fmt.Errorf("expand cluster monitored replica reverse neighbors: %w", err)
	}
	for revRows.Next() {
		var rid uint64
		if scanErr := revRows.Scan(&rid); scanErr != nil {
			_ = revRows.Close()
			return nil, scanErr
		}
		if rid > 0 {
			neighborSet[rid] = struct{}{}
		}
	}
	if err := revRows.Err(); err != nil {
		_ = revRows.Close()
		return nil, err
	}
	_ = revRows.Close()

	out := make([]uint64, 0, len(neighborSet))
	for id := range neighborSet {
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// checkClusterMaintenanceLockConflictTx enforces cluster-wide mutual exclusion
// under locked component resource rows (canonical order: sql_rollout_runs ->
// change_requests -> resources ORDER BY id ASC FOR UPDATE ->
// db_cluster_maintenance_locks -> change_sql_executions).
//
// It checks BOTH db_cluster_maintenance_locks (matching cluster_lock_key OR
// member-resource-ID overlap) AND any active/unknown change_sql_executions rows
// on component member resources.
func checkClusterMaintenanceLockConflictTx(
	ctx context.Context,
	tx *sql.Tx,
	scope ClusterMaintenanceScope,
	excludeExecID uint64,
	excludeChangeID uint64,
) error {
	memberJSON, err := json.Marshal(scope.MemberResourceIDs)
	if err != nil {
		return err
	}

	lockArgs := make([]any, 0, len(scope.MemberResourceIDs)+3)
	lockArgs = append(lockArgs, excludeExecID, scope.ClusterLockKey, string(memberJSON))
	var targetPred string
	if len(scope.MemberResourceIDs) > 0 {
		targetPred = ` OR holder_target_resource_id IN (` + buildInClause(len(scope.MemberResourceIDs)) + `)`
		for _, id := range scope.MemberResourceIDs {
			lockArgs = append(lockArgs, id)
		}
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, holder_execution_id, cluster_lock_key, lock_state
		FROM db_cluster_maintenance_locks
		WHERE holder_execution_id <> ?
		  AND (
		      cluster_lock_key = ?
		      OR JSON_OVERLAPS(member_resource_ids_json, CAST(? AS JSON))`+targetPred+`
		  )
		ORDER BY id ASC
		FOR UPDATE
	`, lockArgs...)
	if err != nil {
		return fmt.Errorf("check cluster maintenance lock conflict: %w", err)
	}
	type lockedLockRow struct {
		id           uint64
		holderExecID uint64
		lockKey      string
		lockState    string
	}
	var lockedLocks []lockedLockRow
	for rows.Next() {
		var row lockedLockRow
		if scanErr := rows.Scan(&row.id, &row.holderExecID, &row.lockKey, &row.lockState); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan cluster maintenance lock conflict: %w", scanErr)
		}
		lockedLocks = append(lockedLocks, row)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return rowsErr
	}

	if len(lockedLocks) > 0 {
		// P1-08: Lock holder executions in canonical order (db_cluster_maintenance_locks
		// -> change_sql_executions ORDER BY id ASC FOR UPDATE) and safely reconcile ONLY
		// lock rows whose holder execution is ALREADY in a proven terminal status
		// (succeeded | failed | cancelled | rolled_back — e.g. finalized by an N-1 v1.23
		// worker during rolling upgrade). NEVER reconcile active or unknown holders!
		holderIDs := make([]uint64, 0, len(lockedLocks))
		for _, row := range lockedLocks {
			holderIDs = append(holderIDs, row.holderExecID)
		}
		slices.Sort(holderIDs)
		holderIDs = slices.Compact(holderIDs)

		holderArgs := make([]any, 0, len(holderIDs))
		for _, id := range holderIDs {
			holderArgs = append(holderArgs, id)
		}
		holderRows, hErr := tx.QueryContext(ctx, `
			SELECT id, status
			FROM change_sql_executions
			WHERE id IN (`+buildInClause(len(holderIDs))+`)
			ORDER BY id ASC
			FOR UPDATE
		`, holderArgs...)
		if hErr != nil {
			return fmt.Errorf("inspect cluster maintenance lock holder executions: %w", hErr)
		}
		holderStatus := make(map[uint64]string, len(holderIDs))
		for holderRows.Next() {
			var hid uint64
			var hstat string
			if scanErr := holderRows.Scan(&hid, &hstat); scanErr != nil {
				_ = holderRows.Close()
				return fmt.Errorf("scan cluster maintenance lock holder status: %w", scanErr)
			}
			holderStatus[hid] = hstat
		}
		hRowsErr := holderRows.Err()
		_ = holderRows.Close()
		if hRowsErr != nil {
			return hRowsErr
		}

		var hasActiveOrUnknown bool
		var staleRows []lockedLockRow
		for _, row := range lockedLocks {
			st, found := holderStatus[row.holderExecID]
			if found && isProvenTerminalSQLExecStatus(st) {
				staleRows = append(staleRows, row)
			} else {
				hasActiveOrUnknown = true
			}
		}
		if hasActiveOrUnknown {
			return service.ErrSQLExecTargetBusy
		}
		for _, row := range staleRows {
			if _, delErr := tx.ExecContext(ctx, `DELETE FROM db_cluster_maintenance_locks WHERE id = ? AND holder_execution_id = ?`, row.id, row.holderExecID); delErr != nil {
				return fmt.Errorf("reconcile stale terminal cluster maintenance lock %d: %w", row.id, delErr)
			}
			slog.Warn("reconciled stale terminal cluster maintenance lock row",
				"lock_id", row.id,
				"cluster_lock_key", row.lockKey,
				"holder_execution_id", row.holderExecID,
				"holder_status", holderStatus[row.holderExecID],
				"previous_lock_state", row.lockState,
			)
		}
	}

	if len(scope.MemberResourceIDs) > 0 {
		execArgs := make([]any, 0, len(scope.MemberResourceIDs)+2)
		execArgs = append(execArgs, excludeExecID, excludeChangeID)
		for _, id := range scope.MemberResourceIDs {
			execArgs = append(execArgs, id)
		}
		var activeCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM change_sql_executions
			WHERE id <> ?
			  AND change_request_id <> ?
			  AND target_resource_id IN (`+buildInClause(len(scope.MemberResourceIDs))+`)
			  AND status IN ('queued','running','paused','awaiting_cutover','unknown')
		`, execArgs...).Scan(&activeCount); err != nil {
			return fmt.Errorf("check active executions across cluster scope: %w", err)
		}
		if activeCount > 0 {
			return service.ErrSQLExecTargetBusy
		}
	}
	return nil
}

func insertClusterMaintenanceLockTx(
	ctx context.Context,
	tx *sql.Tx,
	scope ClusterMaintenanceScope,
	execID, changeID, targetResourceID uint64,
	execMode, dbNowStr string,
) error {
	memberJSON, err := json.Marshal(scope.MemberResourceIDs)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO db_cluster_maintenance_locks (
			cluster_lock_key, holder_execution_id, holder_change_request_id,
			holder_target_resource_id, execution_mode, lock_state,
			member_resource_ids_json, acquired_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'active', ?, ?, ?)
	`, scope.ClusterLockKey, execID, changeID, targetResourceID, execMode, string(memberJSON), dbNowStr, dbNowStr); err != nil {
		if mapped := classifySQLExecInsertError(err); mapped != nil {
			return mapped
		}
		return fmt.Errorf("insert cluster maintenance lock: %w", err)
	}
	return nil
}

// markClusterMaintenanceLockUnknownTx transitions an active cluster maintenance
// lock to 'unknown_held' and NEVER releases it. If an execution was admitted
// prior to migration 00076 and has no lock row yet, it materializes an
// 'unknown_held' lock row fail-safely.
func markClusterMaintenanceLockUnknownTx(
	ctx context.Context,
	tx *sql.Tx,
	execID, changeID, targetResourceID uint64,
	execMode, dbNowStr string,
) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE db_cluster_maintenance_locks
		SET lock_state = 'unknown_held', updated_at = ?
		WHERE holder_execution_id = ?
	`, dbNowStr, execID)
	if err != nil {
		return fmt.Errorf("mark cluster maintenance lock unknown_held: %w", err)
	}
	affected, aErr := res.RowsAffected()
	if aErr == nil && affected > 0 {
		return nil
	}
	// Check if row already existed with identical lock_state & updated_at.
	var existing int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM db_cluster_maintenance_locks WHERE holder_execution_id = ?`, execID).Scan(&existing); err == nil && existing > 0 {
		return nil
	}
	scope, sErr := ResolveClusterMaintenanceScopeTx(ctx, tx, targetResourceID)
	if sErr != nil {
		return sErr
	}
	memberJSON, _ := json.Marshal(scope.MemberResourceIDs)
	if _, err := tx.ExecContext(ctx, `
		INSERT IGNORE INTO db_cluster_maintenance_locks (
			cluster_lock_key, holder_execution_id, holder_change_request_id,
			holder_target_resource_id, execution_mode, lock_state,
			member_resource_ids_json, acquired_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'unknown_held', ?, ?, ?)
	`, scope.ClusterLockKey, execID, changeID, targetResourceID, execMode, string(memberJSON), dbNowStr, dbNowStr); err != nil {
		return fmt.Errorf("materialize unknown_held cluster maintenance lock: %w", err)
	}
	return nil
}

// releaseClusterMaintenanceLockTx deletes the cluster maintenance lock row for
// holder_execution_id strictly on proven/reconciled terminal states.
func releaseClusterMaintenanceLockTx(ctx context.Context, tx *sql.Tx, execID uint64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM db_cluster_maintenance_locks WHERE holder_execution_id = ?`, execID); err != nil {
		return fmt.Errorf("release cluster maintenance lock: %w", err)
	}
	return nil
}

func queryClusterMaintenanceLockStatusQ(
	ctx context.Context,
	q sqlQuerier,
	targetResourceID uint64,
	excludeChangeID uint64,
) (model.DBClusterMaintenanceLockResponse, error) {
	scope, err := ResolveClusterMaintenanceScopeTx(ctx, q, targetResourceID)
	if err != nil {
		return model.DBClusterMaintenanceLockResponse{}, err
	}
	memberIDs := scope.MemberResourceIDs
	if memberIDs == nil {
		memberIDs = []uint64{}
	}
	resp := model.DBClusterMaintenanceLockResponse{
		ResourceID:        targetResourceID,
		ClusterLockKey:    scope.ClusterLockKey,
		ClusterKeySource:  scope.ClusterKeySource,
		MemberResourceIDs: memberIDs,
		Locked:            false,
		Lock:              nil,
	}

	memberJSON, err := json.Marshal(memberIDs)
	if err != nil {
		return model.DBClusterMaintenanceLockResponse{}, err
	}
	args := make([]any, 0, len(memberIDs)+3)
	args = append(args, excludeChangeID, scope.ClusterLockKey, string(memberJSON))
	var targetPred string
	if len(memberIDs) > 0 {
		targetPred = ` OR l.holder_target_resource_id IN (` + buildInClause(len(memberIDs)) + `)`
		for _, id := range memberIDs {
			args = append(args, id)
		}
	}

	var (
		lockID              uint64
		lockKey             string
		lockState           string
		execMode            string
		holderExecID        uint64
		holderExecKey       string
		holderChangeID      uint64
		holderChangeKey     string
		holderTargetID      uint64
		holderTargetDisplay string
		acquiredAt          sql.NullTime
		updatedAt           sql.NullTime
		changeEnvID         sql.Null[uint64]
		changeOwnerID       sql.Null[uint64]
		changeTeamID        sql.Null[uint64]
		targetEnvID         sql.Null[uint64]
		targetOwnerID       sql.Null[uint64]
	)
	err = q.QueryRowContext(ctx, `
		SELECT l.id, l.cluster_lock_key, l.lock_state, l.execution_mode,
		       l.holder_execution_id, e.execution_key,
		       l.holder_change_request_id, c.change_key,
		       l.holder_target_resource_id, COALESCE(NULLIF(r.display_name, ''), r.name),
		       l.acquired_at, l.updated_at,
		       c.scope_environment_id, c.scope_owner_id, c.owning_team_id,
		       r.environment_id, r.owner_id
		FROM db_cluster_maintenance_locks l
		JOIN change_sql_executions e ON e.id = l.holder_execution_id
		JOIN change_requests c ON c.id = l.holder_change_request_id
		JOIN resources r ON r.id = l.holder_target_resource_id
		WHERE l.holder_change_request_id <> ?
		  AND (
		      l.cluster_lock_key = ?
		      OR JSON_OVERLAPS(l.member_resource_ids_json, CAST(? AS JSON))`+targetPred+`
		  )
		ORDER BY (l.lock_state = 'unknown_held') DESC, l.acquired_at ASC, l.id ASC
		LIMIT 1
	`, args...).Scan(
		&lockID, &lockKey, &lockState, &execMode,
		&holderExecID, &holderExecKey,
		&holderChangeID, &holderChangeKey,
		&holderTargetID, &holderTargetDisplay,
		&acquiredAt, &updatedAt,
		&changeEnvID, &changeOwnerID, &changeTeamID,
		&targetEnvID, &targetOwnerID,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return resp, nil
		}
		return model.DBClusterMaintenanceLockResponse{}, fmt.Errorf("query cluster maintenance lock status: %w", err)
	}

	view := &model.DBClusterMaintenanceLockView{
		ID:             lockID,
		ClusterLockKey: lockKey,
		LockState:      lockState,
		ExecutionMode:  execMode,
		AcquiredAt:     acquiredAt.Time.UTC(),
		UpdatedAt:      updatedAt.Time.UTC(),
	}

	visible := true
	if accessScope, hasScope := model.AccessScopeFromContext(ctx); hasScope && !accessScope.Unrestricted {
		changeVisible := denormalizedScopeAllows(accessScope, nullUint64ToPtr(changeEnvID), nullUint64ToPtr(changeOwnerID), nullUint64ToPtr(changeTeamID))
		targetVisible := liveResourceNameVisible(ctx, targetEnvID, targetOwnerID)
		visible = changeVisible && targetVisible
	}
	if visible {
		eid := holderExecID
		ek := holderExecKey
		cid := holderChangeID
		ck := holderChangeKey
		tid := holderTargetID
		td := holderTargetDisplay
		view.HolderExecutionID = &eid
		view.HolderExecutionKey = &ek
		view.HolderChangeRequestID = &cid
		view.HolderChangeKey = &ck
		view.HolderTargetResourceID = &tid
		view.HolderTargetDisplayName = &td
		view.HolderRestricted = false
	} else {
		view.HolderRestricted = true
	}

	resp.Locked = true
	resp.Lock = view
	return resp, nil
}

// GetClusterMaintenanceLockForPreflight implements service.PreflightClusterLockReader.
func (r *ChangePreflightRepository) GetClusterMaintenanceLockForPreflight(
	ctx context.Context,
	excludeChangeID uint64,
	targetResourceID uint64,
) (model.DBClusterMaintenanceLockResponse, error) {
	return queryClusterMaintenanceLockStatusQ(ctx, r.db, targetResourceID, excludeChangeID)
}

// DBMaintenanceRepository provides scoped cluster lock reads and active gh-ost
// execution checks for DBMaintenanceService and SQLExecPlanService.
type DBMaintenanceRepository struct {
	db *sql.DB
}

// NewDBMaintenanceRepository constructs a MySQL-backed DBMaintenanceRepository.
func NewDBMaintenanceRepository(db *sql.DB) *DBMaintenanceRepository {
	return &DBMaintenanceRepository{db: db}
}

// GetScopedDatabaseResourceInfo resolves resourceID strictly under the
// caller's live AccessScope, returning (nil, nil) when absent or out of scope.
func (r *DBMaintenanceRepository) GetScopedDatabaseResourceInfo(ctx context.Context, resourceID uint64) (*service.DBExecLiveResourceInfo, error) {
	query := `
		select r.id, r.name, r.resource_type, r.archived_at,
		       r.environment_id, e.name, e.tier, r.owner_id,
		       (select t.id from teams t where t.owner_id = r.owner_id and t.archived_at is null order by t.id asc limit 1),
		       p.engine, p.host, p.port
		from resources r
		join environments e on e.id = r.environment_id
		left join resource_profiles_database_instance p on p.resource_id = r.id
		where r.id = ?
	`
	args := []any{resourceID}
	if scopeSQL, scopeArgs, applied := accessScopePredicate(ctx, "r"); applied {
		query += " and " + scopeSQL
		args = append(args, scopeArgs...)
	}
	var (
		info       service.DBExecLiveResourceInfo
		archivedAt sql.NullTime
		ownerID    sql.Null[uint64]
		teamID     sql.Null[uint64]
		profEngine sql.NullString
		profHost   sql.NullString
		profPort   sql.NullInt64
	)
	err := r.db.QueryRowContext(ctx, query, args...).Scan(
		&info.ResourceID, &info.ResourceName, &info.ResourceType, &archivedAt,
		&info.EnvironmentID, &info.EnvironmentName, &info.EnvironmentTier, &ownerID, &teamID,
		&profEngine, &profHost, &profPort,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get scoped database maintenance resource info: %w", err)
	}
	info.Archived = archivedAt.Valid
	info.OwnerID = nullUint64ToPtr(ownerID)
	info.OwningTeamID = nullUint64ToPtr(teamID)
	if profEngine.Valid {
		info.ProfileEngine = profEngine.String
	}
	if profHost.Valid {
		info.ProfileHost = profHost.String
	}
	if profPort.Valid {
		info.ProfilePort = int(profPort.Int64)
	}
	return &info, nil
}

func isProvenTerminalSQLExecStatus(status string) bool {
	switch status {
	case model.SQLExecStatusSucceeded,
		model.SQLExecStatusFailed,
		model.SQLExecStatusCancelled,
		model.SQLExecStatusRolledBack:
		return true
	default:
		return false
	}
}

// GetClusterMaintenanceLockStatus returns the resolved cluster lock key, member
// list, and active/unknown_held lock holder redacted by caller's live AccessScope.
func (r *DBMaintenanceRepository) GetClusterMaintenanceLockStatus(ctx context.Context, resourceID uint64) (model.DBClusterMaintenanceLockResponse, error) {
	return queryClusterMaintenanceLockStatusQ(ctx, r.db, resourceID, 0)
}

// ResolveClusterMaintenanceScope resolves the connected component and key for resourceID.
func (r *DBMaintenanceRepository) ResolveClusterMaintenanceScope(ctx context.Context, resourceID uint64) (string, []uint64, error) {
	scope, err := ResolveClusterMaintenanceScopeTx(ctx, r.db, resourceID)
	if err != nil {
		return "", nil, err
	}
	return scope.ClusterLockKey, scope.MemberResourceIDs, nil
}

// ListActiveGhostExecutionsOnCluster returns the (databaseName, baseTableName)
// targets of any active or unreconciled unknown ControlHub mysql_ghost executions
// across all member resources in the cluster component.
func (r *DBMaintenanceRepository) ListActiveGhostExecutionsOnCluster(ctx context.Context, memberResourceIDs []uint64) ([]service.ActiveGhostExecutionRef, error) {
	if len(memberResourceIDs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(memberResourceIDs))
	for _, id := range memberResourceIDs {
		args = append(args, id)
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT e.execution_key, p.database_name, p.rendered_steps_json
		FROM change_sql_executions e
		JOIN change_sql_execution_plans p ON p.id = e.plan_id
		WHERE e.target_resource_id IN (`+buildInClause(len(memberResourceIDs))+`)
		  AND e.execution_mode = 'mysql_ghost'
		  AND e.status IN ('queued','running','paused','awaiting_cutover','unknown')
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list active mysql_ghost executions on cluster: %w", err)
	}
	defer rows.Close()

	out := make([]service.ActiveGhostExecutionRef, 0)
	for rows.Next() {
		var (
			execKey  string
			dbName   string
			stepsRaw []byte
		)
		if scanErr := rows.Scan(&execKey, &dbName, &stepsRaw); scanErr != nil {
			return nil, scanErr
		}
		var steps []model.SQLExecPlanStep
		if len(stepsRaw) > 0 {
			_ = json.Unmarshal(stepsRaw, &steps)
		}
		if len(steps) == 0 {
			out = append(out, service.ActiveGhostExecutionRef{
				ExecutionKey: execKey,
				DatabaseName: dbName,
			})
			continue
		}
		for _, st := range steps {
			d := strings.TrimSpace(st.DatabaseName)
			if d == "" {
				d = dbName
			}
			out = append(out, service.ActiveGhostExecutionRef{
				ExecutionKey: execKey,
				DatabaseName: d,
				TableName:    strings.TrimSpace(st.TableName),
			})
		}
	}
	return out, rows.Err()
}
