package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	overviewAttentionFetchChunk = 500
	overviewCacheMaxTTL         = 5 * time.Second
)

type cachedOverviewSummary struct {
	summary    *model.OverviewSummary
	validUntil time.Time
}

func cloneOverviewSummary(src *model.OverviewSummary) *model.OverviewSummary {
	if src == nil {
		return nil
	}
	cp := *src
	cp.AttentionResources = make([]model.Resource, len(src.AttentionResources))
	copy(cp.AttentionResources, src.AttentionResources)
	cp.Environments = make([]model.Environment, len(src.Environments))
	copy(cp.Environments, src.Environments)
	cp.Owners = make([]model.Owner, len(src.Owners))
	copy(cp.Owners, src.Owners)
	return &cp
}

// GetOverviewSummary aggregates overview posture counts, missing health
// observation guidance, and the actionable attention queue in bounded queries.
// Heavy identity/profile/collector attachments run only for the actionable subset.
// When a readModel is attached, results are cached per (readModel.Version, envID)
// with a bounded freshness TTL so repeated reads serve in sub-microsecond RAM
// while any inventory/health/relation mutation invalidates immediately.
func (r *ResourceRepository) GetOverviewSummary(ctx context.Context, environmentID *uint64) (*model.OverviewSummary, error) {
	basePred, basePredArgs, restrictedScope := accessScopePredicate(ctx, "")
	obsPred, obsPredArgs, _ := accessScopePredicate(ctx, "r")
	var envKey uint64
	if environmentID != nil {
		envKey = *environmentID
	}
	var currentVer uint64
	if r.readModel != nil && !restrictedScope {
		// Ensure lazy snapshot initialization has occurred so Version() is synced.
		_, _ = r.readModel.Snapshot(ctx)
		currentVer = r.readModel.Version()
		r.overviewMu.RLock()
		if r.overviewVersion == currentVer {
			if entry, ok := r.overviewCache[envKey]; ok && time.Now().Before(entry.validUntil) {
				cp := cloneOverviewSummary(entry.summary)
				r.overviewMu.RUnlock()
				return cp, nil
			}
		}
		r.overviewMu.RUnlock()
	}
	baseQuery := `select id, resource_type, lifecycle_status, health_status
		from resources where archived_at is null`
	obsQuery := `select o.resource_id, o.health_status, o.observed_at, o.observer
		from resource_health_observations o
		join resources r on r.id = o.resource_id
		where r.archived_at is null`
	var baseArgs, obsArgs []any
	if environmentID != nil {
		baseQuery += " and environment_id = ?"
		obsQuery += " and r.environment_id = ?"
		baseArgs = append(baseArgs, *environmentID)
		obsArgs = append(obsArgs, *environmentID)
	}
	if restrictedScope {
		baseQuery += " and (" + basePred + ")"
		obsQuery += " and (" + obsPred + ")"
		baseArgs = append(baseArgs, basePredArgs...)
		obsArgs = append(obsArgs, obsPredArgs...)
	}

	type overviewRow struct {
		id              uint64
		resourceType    model.ResourceType
		lifecycleStatus string
		manualOverride  *model.HealthStatus
	}

	rows, err := r.db.QueryContext(ctx, baseQuery, baseArgs...)
	if err != nil {
		return nil, fmt.Errorf("overview summary resources: %w", err)
	}
	items := make([]overviewRow, 0)
	for rows.Next() {
		var (
			row          overviewRow
			manualHealth sql.NullString
		)
		if err := rows.Scan(&row.id, &row.resourceType, &row.lifecycleStatus, &manualHealth); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan overview summary resource: %w", err)
		}
		if manualHealth.Valid {
			override := model.HealthStatus(manualHealth.String)
			row.manualOverride = &override
		}
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate overview summary resources: %w", err)
	}
	rows.Close()

	if len(items) == 0 {
		return &model.OverviewSummary{
			AttentionResources: []model.Resource{},
			Environments:       []model.Environment{},
			Owners:             []model.Owner{},
		}, nil
	}

	obsByID := make(map[uint64][]model.HealthObservation)
	obsRows, err := r.db.QueryContext(ctx, obsQuery, obsArgs...)
	if err != nil {
		return nil, fmt.Errorf("overview summary health observations: %w", err)
	}
	for obsRows.Next() {
		var resourceID uint64
		var obs model.HealthObservation
		if err := obsRows.Scan(&resourceID, &obs.Status, &obs.ObservedAt, &obs.Observer); err != nil {
			obsRows.Close()
			return nil, fmt.Errorf("scan overview summary health observation: %w", err)
		}
		obsByID[resourceID] = append(obsByID[resourceID], obs)
	}
	if err := obsRows.Err(); err != nil {
		obsRows.Close()
		return nil, fmt.Errorf("iterate overview summary health observations: %w", err)
	}
	obsRows.Close()

	now := time.Now()
	metrics := model.OverviewMetrics{Total: len(items)}
	hasMissingHealth := false
	attentionIDs := make([]uint64, 0)
	candidateClusterIDs := make([]uint64, 0)

	for _, row := range items {
		status, _, _, _ := model.ResolveHealth(
			now,
			r.healthThresholds.For(row.resourceType),
			row.manualOverride,
			obsByID[row.id],
		)
		healthStr := string(status)
		switch status {
		case model.HealthStatusCritical:
			metrics.Critical++
		case model.HealthStatusWarning:
			metrics.Warning++
		}
		if !hasMissingHealth && model.IsMissingCollectorHealthObservation(healthStr, row.lifecycleStatus) {
			hasMissingHealth = true
		}
		if status == model.HealthStatusCritical || status == model.HealthStatusWarning || row.lifecycleStatus != string(model.LifecycleStatusRunning) {
			attentionIDs = append(attentionIDs, row.id)
		} else if row.resourceType == model.ResourceTypeDatabaseCluster {
			candidateClusterIDs = append(candidateClusterIDs, row.id)
		}
	}

	if len(candidateClusterIDs) > 0 {
		summaries, err := r.fetchDatabaseOperationalSummaries(ctx, candidateClusterIDs)
		if err != nil {
			return nil, err
		}
		for _, cid := range candidateClusterIDs {
			if model.IsDatabaseClusterActionable(summaries[cid]) {
				attentionIDs = append(attentionIDs, cid)
			}
		}
	}

	attentionResources := make([]model.Resource, 0, len(attentionIDs))
	for start := 0; start < len(attentionIDs); start += overviewAttentionFetchChunk {
		end := min(start+overviewAttentionFetchChunk, len(attentionIDs))
		batch, err := r.GetResourcesByIDsContext(ctx, attentionIDs[start:end])
		if err != nil {
			return nil, err
		}
		for _, id := range attentionIDs[start:end] {
			if res, ok := batch[id]; ok && res != nil && !res.IsArchived() {
				attentionResources = append(attentionResources, *res)
			}
		}
	}

	sort.Slice(attentionResources, func(i, j int) bool {
		if attentionResources[i].Name != attentionResources[j].Name {
			return attentionResources[i].Name < attentionResources[j].Name
		}
		return attentionResources[i].ID < attentionResources[j].ID
	})
	metrics.Pending = len(attentionResources)

	out := &model.OverviewSummary{
		Metrics:                     metrics,
		HasMissingHealthObservation: hasMissingHealth,
		AttentionResources:          attentionResources,
		Environments:                []model.Environment{},
		Owners:                      []model.Owner{},
	}
	if r.readModel != nil && !restrictedScope && r.readModel.Version() == currentVer {
		r.overviewMu.Lock()
		if r.overviewVersion != currentVer || r.overviewCache == nil {
			r.overviewVersion = currentVer
			r.overviewCache = make(map[uint64]cachedOverviewSummary)
		}
		r.overviewCache[envKey] = cachedOverviewSummary{
			summary:    cloneOverviewSummary(out),
			validUntil: time.Now().Add(overviewCacheMaxTTL),
		}
		r.overviewMu.Unlock()
	}
	return out, nil
}
