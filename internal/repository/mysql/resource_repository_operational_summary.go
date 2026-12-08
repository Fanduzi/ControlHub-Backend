package mysql

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/fan/controlhub/internal/model"
)

// attachDatabaseOperationalSummaries batch-fetches cluster member rollups for
// database_cluster resources in the given list. Member-health rollup failure
// is fail-closed so ListResources cannot look calm with missing counts.
func (r *ResourceRepository) attachDatabaseOperationalSummaries(ctx context.Context, items []model.Resource) error {
	var clusterIDs []uint64
	for _, item := range items {
		if item.ResourceType == model.ResourceTypeDatabaseCluster {
			clusterIDs = append(clusterIDs, item.ID)
		}
	}
	if len(clusterIDs) == 0 {
		return nil
	}

	summaries, err := r.fetchDatabaseOperationalSummaries(ctx, clusterIDs)
	if err != nil {
		return err
	}
	for i := range items {
		if s, ok := summaries[items[i].ID]; ok {
			items[i].DatabaseOperationalSummary = s
		}
	}
	return nil
}

// fetchDatabaseOperationalSummaries computes operational rollups for the given
// cluster IDs in a single batch query. Role counts stay optional; member
// health and observation attachment are required.
func (r *ResourceRepository) fetchDatabaseOperationalSummaries(ctx context.Context, clusterIDs []uint64) (map[uint64]*model.DatabaseOperationalSummary, error) {
	if len(clusterIDs) == 0 {
		return map[uint64]*model.DatabaseOperationalSummary{}, nil
	}
	ph := buildInClause(len(clusterIDs))
	args := make([]any, len(clusterIDs))
	for i, id := range clusterIDs {
		args[i] = id
	}

	memberQuery := `SELECT
		rr.to_resource_id AS cluster_id,
		child.id,
		child.display_name,
		child.resource_type,
		child.lifecycle_status,
		child.health_status
	FROM resource_relations rr
	JOIN resources child ON child.id = rr.from_resource_id
	WHERE rr.relation_type = 'member_of'
	  AND rr.to_resource_id IN (` + ph + `)`

	rows, err := r.db.QueryContext(ctx, memberQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("fetch database operational summaries: %w", err)
	}

	type counts struct {
		memberCount         int64
		criticalMemberCount int64
		warningMemberCount  int64
		stoppedMemberCount  int64
		degradedMemberCount int64
	}
	type member struct {
		clusterID uint64
		resource  model.Resource
	}
	type worstInfo struct {
		id            int64
		name          string
		status        string
		healthRank    int
		lifecycleRank int
	}
	members := make([]member, 0)
	healthResources := make([]model.Resource, 0)
	countMap := make(map[uint64]*counts)
	for rows.Next() {
		var item member
		var manualHealth sql.NullString
		if err := rows.Scan(
			&item.clusterID,
			&item.resource.ID,
			&item.resource.DisplayName,
			&item.resource.ResourceType,
			&item.resource.LifecycleStatus,
			&manualHealth,
		); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan database operational summaries: %w", err)
		}
		setManualHealthOverride(&item.resource, manualHealth)
		members = append(members, item)
		healthResources = append(healthResources, item.resource)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read database operational summaries: %w", err)
	}
	rows.Close()
	if err := r.attachHealthObservations(ctx, healthResources); err != nil {
		return nil, fmt.Errorf("attach cluster member health observations: %w", err)
	}
	worstMap := make(map[uint64]*worstInfo)
	for i, item := range members {
		resource := healthResources[i]
		c := countMap[item.clusterID]
		if c == nil {
			c = &counts{}
			countMap[item.clusterID] = c
		}
		c.memberCount++
		switch resource.HealthStatus {
		case string(model.HealthStatusCritical):
			c.criticalMemberCount++
		case string(model.HealthStatusWarning):
			c.warningMemberCount++
		}
		if resource.LifecycleStatus == "stopped" {
			c.stoppedMemberCount++
		} else if resource.LifecycleStatus == "degraded" {
			c.degradedMemberCount++
		}

		healthRank := 1
		switch resource.HealthStatus {
		case string(model.HealthStatusCritical):
			healthRank = 4
		case string(model.HealthStatusWarning):
			healthRank = 3
		case string(model.HealthStatusUnknown):
			healthRank = 2
		}
		lifecycleRank := 0
		status := resource.HealthStatus
		if resource.LifecycleStatus == "stopped" {
			lifecycleRank = 2
			if status == "healthy" || status == "" {
				status = "stopped"
			}
		} else if resource.LifecycleStatus == "degraded" {
			lifecycleRank = 1
			if status == "healthy" || status == "" {
				status = "degraded"
			}
		}
		current := worstMap[item.clusterID]
		if current == nil || healthRank > current.healthRank ||
			(healthRank == current.healthRank && lifecycleRank > current.lifecycleRank) ||
			(healthRank == current.healthRank && lifecycleRank == current.lifecycleRank && resource.DisplayName < current.name) {
			worstMap[item.clusterID] = &worstInfo{
				id:            int64(resource.ID),
				name:          resource.DisplayName,
				status:        status,
				healthRank:    healthRank,
				lifecycleRank: lifecycleRank,
			}
		}
	}

	// Fetch role counts from instance profiles.
	roleQuery := `SELECT
		rr.to_resource_id AS cluster_id,
		SUM(CASE WHEN LOWER(pi.role) IN ('primary','master','writer') THEN 1 ELSE 0 END) AS primary_count,
		SUM(CASE WHEN LOWER(pi.role) IN ('replica','secondary','reader') THEN 1 ELSE 0 END) AS replica_count,
		SUM(CASE WHEN pi.role IS NULL OR pi.role = '' THEN 1 ELSE 0 END) AS unknown_role_count
	FROM resource_relations rr
	JOIN resources child ON child.id = rr.from_resource_id
	LEFT JOIN resource_profiles_database_instance pi ON pi.resource_id = child.id
	WHERE rr.relation_type = 'member_of'
	  AND rr.to_resource_id IN (` + ph + `)
	GROUP BY rr.to_resource_id`

	roleRows, err := r.db.QueryContext(ctx, roleQuery, args...)
	if err != nil {
		// Non-fatal: role data is optional.
		roleRows = nil
	}
	type roleCounts struct {
		primaryCount     int64
		replicaCount     int64
		unknownRoleCount int64
	}
	roleMap := make(map[uint64]*roleCounts)
	if roleRows != nil {
		for roleRows.Next() {
			var cid uint64
			var rc roleCounts
			if err := roleRows.Scan(&cid, &rc.primaryCount, &rc.replicaCount, &rc.unknownRoleCount); err != nil {
				break
			}
			roleMap[cid] = &rc
		}
		roleRows.Close()
	}

	result := make(map[uint64]*model.DatabaseOperationalSummary, len(clusterIDs))
	for _, cid := range clusterIDs {
		c, ok := countMap[cid]
		if !ok {
			continue
		}
		s := &model.DatabaseOperationalSummary{
			MemberCount:         c.memberCount,
			CriticalMemberCount: c.criticalMemberCount,
			WarningMemberCount:  c.warningMemberCount,
			StoppedMemberCount:  c.stoppedMemberCount,
			DegradedMemberCount: c.degradedMemberCount,
		}
		if rc, ok := roleMap[cid]; ok {
			s.PrimaryMemberCount = rc.primaryCount
			s.ReplicaMemberCount = rc.replicaCount
			s.UnknownRoleCount = rc.unknownRoleCount
		}
		if w, ok := worstMap[cid]; ok {
			s.WorstMemberID = &w.id
			s.WorstMemberName = w.name
			s.WorstMemberStatus = w.status
		}
		result[cid] = s
	}
	return result, nil
}

// buildDatabaseOperationalSummary computes a rollup for a single cluster.
func (r *ResourceRepository) buildDatabaseOperationalSummary(ctx context.Context, clusterID uint64) (*model.DatabaseOperationalSummary, error) {
	summaries, err := r.fetchDatabaseOperationalSummaries(ctx, []uint64{clusterID})
	if err != nil {
		return nil, err
	}
	return summaries[clusterID], nil
}
