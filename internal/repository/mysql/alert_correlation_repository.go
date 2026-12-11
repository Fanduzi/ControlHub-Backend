package mysql

import (
	"context"
	"database/sql"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type correlatedCI struct {
	ID            uint64
	DisplayName   string
	EnvironmentID uint64
	OwnerID       uint64
}

type envLookupRow struct {
	ID   uint64
	Slug string
	Tier string
}

type teamLookupRow struct {
	ID      uint64
	Slug    string
	OwnerID *uint64
}

// CorrelateAlertBatch resolves CMDB resources, environments, tiers, teams, and
// immutable denormalized scope columns for an entire alert batch using constant
// batched IN queries (NO N+1 queries per alert, [W1-P0-6]).
//
// Security invariants enforced here:
//   - [W1-P0-4]: external_system scoping on resource_external_identifiers;
//     alias lookup fails closed if ambiguous without environment; matched CI
//     outside allowed_environment_id / allowed_owner_id is discarded (uncorrelated);
//     developer-controlled "team" label NEVER overrides resources.owner_id -> teams.owner_id.
//   - ADR-2: scope_environment_id & scope_owner_id denormalized from correlated
//     resource, else integration default_environment_id & default_team_id -> teams.owner_id.
func (r *AlertIntegrationRepository) CorrelateAlertBatch(
	ctx context.Context,
	integration model.AlertIntegrationRecord,
	alerts []service.NormalizedAlert,
) ([]service.AlertCorrelation, error) {
	if len(alerts) == 0 {
		return nil, nil
	}

	var snapshotVer uint64
	if r.readModel != nil {
		snapshotVer = r.readModel.Version()
	}

	envSlugs := make([]string, 0)
	extValues := make([]string, 0)
	aliases := make([]string, 0)
	ciNames := make([]string, 0)
	for _, a := range alerts {
		if a.EnvironmentSlug != "" {
			envSlugs = append(envSlugs, a.EnvironmentSlug)
		}
		extValues = append(extValues, uniqueNonEmptyStrings(a.ResourceRef, a.Labels["external_id"], a.Labels["instance_id"], a.Labels["resource_id"])...)
		aliases = append(aliases, uniqueNonEmptyLowerStrings(a.ResourceAlias, a.Labels["ci_alias"], a.Labels["alias"], a.ResourceRef)...)
		ciNames = append(ciNames, uniqueNonEmptyStrings(a.CIName, a.Labels["ci_name"], a.Labels["service"], a.Labels["resource"], a.Labels["host"], a.ResourceRef)...)
	}
	envSlugs = uniqueNonEmptyLowerStrings(envSlugs...)
	extValues = uniqueNonEmptyStrings(extValues...)
	aliases = uniqueNonEmptyLowerStrings(aliases...)
	ciNames = uniqueNonEmptyStrings(ciNames...)

	envBySlug, envByID, err := r.batchLoadEnvironments(ctx, envSlugs, integration.DefaultEnvironmentID, integration.AllowedEnvironmentID)
	if err != nil {
		return nil, err
	}

	extSystem := ""
	if integration.ExternalSystem != nil {
		extSystem = *integration.ExternalSystem
	}
	extMatches, err := r.batchLoadExternalIdentifiers(ctx, extSystem, extValues)
	if err != nil {
		return nil, err
	}

	aliasMatches, err := r.batchLoadAliases(ctx, aliases)
	if err != nil {
		return nil, err
	}

	nameMatches, err := r.batchLoadResourcesByName(ctx, ciNames)
	if err != nil {
		return nil, err
	}

	ownerIDSet := make(map[uint64]struct{})
	for _, list := range extMatches {
		for _, ci := range list {
			ownerIDSet[ci.OwnerID] = struct{}{}
		}
	}
	for _, list := range aliasMatches {
		for _, ci := range list {
			ownerIDSet[ci.OwnerID] = struct{}{}
		}
	}
	for _, list := range nameMatches {
		for _, ci := range list {
			ownerIDSet[ci.OwnerID] = struct{}{}
		}
	}
	ownerIDs := make([]uint64, 0, len(ownerIDSet))
	for oid := range ownerIDSet {
		ownerIDs = append(ownerIDs, oid)
	}
	teamByOwner, defaultTeam, err := r.batchLoadTeamsForCorrelation(ctx, ownerIDs, integration.DefaultTeamID)
	if err != nil {
		return nil, err
	}

	missingEnvIDs := make([]uint64, 0)
	collectMissingEnv := func(envID uint64) {
		if envID > 0 {
			if _, ok := envByID[envID]; !ok {
				missingEnvIDs = append(missingEnvIDs, envID)
			}
		}
	}
	for _, list := range extMatches {
		for _, ci := range list {
			collectMissingEnv(ci.EnvironmentID)
		}
	}
	for _, list := range aliasMatches {
		for _, ci := range list {
			collectMissingEnv(ci.EnvironmentID)
		}
	}
	if len(missingEnvIDs) > 0 {
		if err := r.fillEnvironmentsByID(ctx, missingEnvIDs, envByID); err != nil {
			return nil, err
		}
	}

	out := make([]service.AlertCorrelation, len(alerts))
	for i, a := range alerts {
		var candidateEnvID *uint64
		if a.EnvironmentSlug != "" {
			if envRow, ok := envBySlug[a.EnvironmentSlug]; ok {
				id := envRow.ID
				candidateEnvID = &id
			}
		}
		if candidateEnvID == nil && integration.DefaultEnvironmentID != nil {
			id := *integration.DefaultEnvironmentID
			candidateEnvID = &id
		}

		matched, ok := resolveSingleAlertCI(a, candidateEnvID, extMatches, aliasMatches, nameMatches)
		if ok {
			if integration.AllowedEnvironmentID != nil && matched.EnvironmentID != *integration.AllowedEnvironmentID {
				ok = false
			}
			if integration.AllowedOwnerID != nil && matched.OwnerID != *integration.AllowedOwnerID {
				ok = false
			}
		}

		corr := service.AlertCorrelation{CorrelationSnapshotVersion: snapshotVer}
		if ok {
			rid := matched.ID
			envID := matched.EnvironmentID
			ownID := matched.OwnerID
			corr.ResourceID = &rid
			corr.ResourceDisplayName = matched.DisplayName
			corr.ScopeEnvironmentID = &envID
			corr.ScopeOwnerID = &ownID
			if envRow, hasEnv := envByID[envID]; hasEnv {
				corr.EnvironmentSlug = envRow.Slug
				corr.EnvironmentTier = envRow.Tier
			}
			if t, hasTeam := teamByOwner[ownID]; hasTeam {
				tid := t.ID
				corr.OwningTeamID = &tid
				corr.OwningTeamSlug = t.Slug
			}
			// Do NOT apply integration defaultTeam to a correlated CI whose owner has
			// no team: that could expose the CI's name to an unrelated team's webhook.
		} else {
			if integration.DefaultEnvironmentID != nil {
				envID := *integration.DefaultEnvironmentID
				corr.ScopeEnvironmentID = &envID
				if envRow, hasEnv := envByID[envID]; hasEnv {
					corr.EnvironmentSlug = envRow.Slug
					corr.EnvironmentTier = envRow.Tier
				}
			}
			if defaultTeam != nil {
				tid := defaultTeam.ID
				corr.OwningTeamID = &tid
				corr.OwningTeamSlug = defaultTeam.Slug
				if defaultTeam.OwnerID != nil {
					oid := *defaultTeam.OwnerID
					corr.ScopeOwnerID = &oid
				}
			}
		}
		out[i] = corr
	}
	return out, nil
}

func resolveSingleAlertCI(
	a service.NormalizedAlert,
	candidateEnvID *uint64,
	extMatches map[string][]correlatedCI,
	aliasMatches map[string][]correlatedCI,
	nameMatches map[string][]correlatedCI,
) (correlatedCI, bool) {
	for _, extVal := range uniqueNonEmptyStrings(a.ResourceRef, a.Labels["external_id"], a.Labels["instance_id"], a.Labels["resource_id"]) {
		list := extMatches[extVal]
		if ci, ok := pickUniqueCI(list, candidateEnvID); ok {
			return ci, true
		}
	}
	for _, alias := range uniqueNonEmptyLowerStrings(a.ResourceAlias, a.Labels["ci_alias"], a.Labels["alias"], a.ResourceRef) {
		list := aliasMatches[alias]
		if ci, ok := pickUniqueCI(list, candidateEnvID); ok {
			return ci, true
		}
	}
	if candidateEnvID != nil {
		for _, ciName := range uniqueNonEmptyStrings(a.CIName, a.Labels["ci_name"], a.Labels["service"], a.Labels["resource"], a.Labels["host"], a.ResourceRef) {
			list := nameMatches[ciName]
			if ci, ok := pickUniqueCIInEnv(list, *candidateEnvID); ok {
				return ci, true
			}
		}
	}
	return correlatedCI{}, false
}

func pickUniqueCI(list []correlatedCI, preferredEnvID *uint64) (correlatedCI, bool) {
	if len(list) == 0 {
		return correlatedCI{}, false
	}
	if preferredEnvID != nil {
		if ci, ok := pickUniqueCIInEnv(list, *preferredEnvID); ok {
			return ci, true
		}
	}
	seen := make(map[uint64]correlatedCI, len(list))
	for _, ci := range list {
		seen[ci.ID] = ci
	}
	if len(seen) == 1 {
		for _, ci := range seen {
			return ci, true
		}
	}
	return correlatedCI{}, false
}

func pickUniqueCIInEnv(list []correlatedCI, envID uint64) (correlatedCI, bool) {
	var found correlatedCI
	count := 0
	for _, ci := range list {
		if ci.EnvironmentID == envID {
			if count > 0 && found.ID == ci.ID {
				continue
			}
			found = ci
			count++
		}
	}
	return found, count == 1
}

func (r *AlertIntegrationRepository) batchLoadEnvironments(ctx context.Context, slugs []string, extraIDs ...*uint64) (map[string]envLookupRow, map[uint64]envLookupRow, error) {
	bySlug := make(map[string]envLookupRow)
	byID := make(map[uint64]envLookupRow)

	var conds []string
	var args []any
	if len(slugs) > 0 {
		conds = append(conds, "lower(slug) in ("+buildInClause(len(slugs))+")")
		for _, s := range slugs {
			args = append(args, s)
		}
	}
	ids := make([]uint64, 0, len(extraIDs))
	for _, p := range extraIDs {
		if p != nil && *p > 0 {
			ids = append(ids, *p)
		}
	}
	if len(ids) > 0 {
		conds = append(conds, "id in ("+buildInClause(len(ids))+")")
		for _, id := range ids {
			args = append(args, id)
		}
	}
	if len(conds) == 0 {
		return bySlug, byID, nil
	}

	rows, err := r.db.QueryContext(ctx, `select id, slug, tier from environments where `+strings.Join(conds, " or "), args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row envLookupRow
		if err := rows.Scan(&row.ID, &row.Slug, &row.Tier); err != nil {
			return nil, nil, err
		}
		bySlug[strings.ToLower(row.Slug)] = row
		byID[row.ID] = row
	}
	return bySlug, byID, rows.Err()
}

func (r *AlertIntegrationRepository) fillEnvironmentsByID(ctx context.Context, ids []uint64, byID map[uint64]envLookupRow) error {
	uniq := make([]any, 0, len(ids))
	seen := make(map[uint64]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	if len(uniq) == 0 {
		return nil
	}
	rows, err := r.db.QueryContext(ctx, `select id, slug, tier from environments where id in (`+buildInClause(len(uniq))+`)`, uniq...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row envLookupRow
		if err := rows.Scan(&row.ID, &row.Slug, &row.Tier); err != nil {
			return err
		}
		byID[row.ID] = row
	}
	return rows.Err()
}

func (r *AlertIntegrationRepository) batchLoadExternalIdentifiers(ctx context.Context, extSystem string, values []string) (map[string][]correlatedCI, error) {
	out := make(map[string][]correlatedCI)
	if len(values) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(values)+1)
	query := `
		select rei.external_value, r.id, r.display_name, r.environment_id, r.owner_id
		from resource_external_identifiers rei
		join resources r on r.id = rei.resource_id
		where r.archived_at is null and rei.external_value in (` + buildInClause(len(values)) + `)
	`
	for _, v := range values {
		args = append(args, v)
	}
	if extSystem != "" {
		query += ` and rei.external_system = ?`
		args = append(args, extSystem)
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var val string
		var ci correlatedCI
		if err := rows.Scan(&val, &ci.ID, &ci.DisplayName, &ci.EnvironmentID, &ci.OwnerID); err != nil {
			return nil, err
		}
		out[val] = append(out[val], ci)
	}
	return out, rows.Err()
}

func (r *AlertIntegrationRepository) batchLoadAliases(ctx context.Context, aliases []string) (map[string][]correlatedCI, error) {
	out := make(map[string][]correlatedCI)
	if len(aliases) == 0 {
		return out, nil
	}
	args := make([]any, len(aliases))
	for i, a := range aliases {
		args[i] = a
	}
	rows, err := r.db.QueryContext(ctx, `
		select ra.alias, r.id, r.display_name, r.environment_id, r.owner_id
		from resource_aliases ra
		join resources r on r.id = ra.resource_id
		where r.archived_at is null and ra.alias in (`+buildInClause(len(aliases))+`)
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var alias string
		var ci correlatedCI
		if err := rows.Scan(&alias, &ci.ID, &ci.DisplayName, &ci.EnvironmentID, &ci.OwnerID); err != nil {
			return nil, err
		}
		out[alias] = append(out[alias], ci)
	}
	return out, rows.Err()
}

func (r *AlertIntegrationRepository) batchLoadResourcesByName(ctx context.Context, names []string) (map[string][]correlatedCI, error) {
	out := make(map[string][]correlatedCI)
	if len(names) == 0 {
		return out, nil
	}
	args := make([]any, len(names))
	for i, n := range names {
		args[i] = n
	}
	rows, err := r.db.QueryContext(ctx, `
		select name, id, display_name, environment_id, owner_id
		from resources
		where archived_at is null and name in (`+buildInClause(len(names))+`)
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var ci correlatedCI
		if err := rows.Scan(&name, &ci.ID, &ci.DisplayName, &ci.EnvironmentID, &ci.OwnerID); err != nil {
			return nil, err
		}
		out[name] = append(out[name], ci)
	}
	return out, rows.Err()
}

func (r *AlertIntegrationRepository) batchLoadTeamsForCorrelation(ctx context.Context, ownerIDs []uint64, defaultTeamID *uint64) (map[uint64]teamLookupRow, *teamLookupRow, error) {
	byOwner := make(map[uint64]teamLookupRow)
	var defTeam *teamLookupRow

	var conds []string
	var args []any
	if len(ownerIDs) > 0 {
		conds = append(conds, "owner_id in ("+buildInClause(len(ownerIDs))+")")
		for _, oid := range ownerIDs {
			args = append(args, oid)
		}
	}
	if defaultTeamID != nil && *defaultTeamID > 0 {
		conds = append(conds, "id = ?")
		args = append(args, *defaultTeamID)
	}
	if len(conds) == 0 {
		return byOwner, nil, nil
	}

	rows, err := r.db.QueryContext(ctx, `
		select id, slug, owner_id
		from teams
		where archived_at is null and (`+strings.Join(conds, " or ")+`)
	`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row teamLookupRow
		var ownerID sql.Null[uint64]
		if err := rows.Scan(&row.ID, &row.Slug, &ownerID); err != nil {
			return nil, nil, err
		}
		row.OwnerID = nullUint64ToPtr(ownerID)
		if row.OwnerID != nil {
			byOwner[*row.OwnerID] = row
		}
		if defaultTeamID != nil && row.ID == *defaultTeamID {
			cp := row
			defTeam = &cp
		}
	}
	return byOwner, defTeam, rows.Err()
}

func uniqueNonEmptyStrings(values ...string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func uniqueNonEmptyLowerStrings(values ...string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
