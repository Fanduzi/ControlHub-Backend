package model

import (
	"context"
	"fmt"
	"strings"
)

// Explicit fail-closed visibility modes stored on users.access_mode.
// A non-admin user with AccessModeScoped and zero active team scope rows sees
// nothing — restriction is never inferred from whether rows exist.
const (
	AccessModeGlobal = "global"
	AccessModeScoped = "scoped"
)

// ValidateAccessMode canonicalizes and validates a user access mode.
func ValidateAccessMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AccessModeGlobal:
		return AccessModeGlobal, nil
	case AccessModeScoped:
		return AccessModeScoped, nil
	default:
		return "", fmt.Errorf("accessMode must be global or scoped")
	}
}

// AccessScopeRule represents one team_scopes binding row.
// Within a single rule, non-nil columns are ANDed: (env AND owner).
// Across rules and teams, rules are ORed.
type AccessScopeRule struct {
	EnvironmentID *uint64
	OwnerID       *uint64
}

// AccessScope is the single enforcement seam resolved live in auth middleware
// for human operators, personal machine tokens, and service principals.
// Zero-value AccessScope{} is fail-closed (Unrestricted=false, Rules=nil -> deny all).
// TeamIDs lists the active non-archived team memberships for a scoped user so
// team-owned operational entities (incidents, alert silences) can enforce both
// correlated resource scope AND direct owning-team membership while keeping
// uncorrelated rows fail-closed.
type AccessScope struct {
	Unrestricted bool
	DenyAll      bool
	Rules        []AccessScopeRule
	TeamIDs      []uint64
}

// UnrestrictedAccessScope returns a scope granting global resource visibility
// (admins, global-mode users, and non-personal service machine principals).
func UnrestrictedAccessScope() AccessScope {
	return AccessScope{Unrestricted: true}
}

// DenyAllAccessScope returns a fail-closed scope that hides all resources.
func DenyAllAccessScope() AccessScope {
	return AccessScope{DenyAll: true}
}

// ScopedAccessScope constructs a restricted scope from active team_scopes rules.
// An empty rule slice always fails closed to DenyAll.
func ScopedAccessScope(rules []AccessScopeRule) AccessScope {
	valid := make([]AccessScopeRule, 0, len(rules))
	for _, r := range rules {
		if (r.EnvironmentID == nil || *r.EnvironmentID == 0) && (r.OwnerID == nil || *r.OwnerID == 0) {
			continue
		}
		var cp AccessScopeRule
		if r.EnvironmentID != nil && *r.EnvironmentID > 0 {
			v := *r.EnvironmentID
			cp.EnvironmentID = &v
		}
		if r.OwnerID != nil && *r.OwnerID > 0 {
			v := *r.OwnerID
			cp.OwnerID = &v
		}
		valid = append(valid, cp)
	}
	if len(valid) == 0 {
		return DenyAllAccessScope()
	}
	return AccessScope{Rules: valid}
}

// WithTeamIDs returns a copy of s carrying deduplicated positive active team IDs.
func (s AccessScope) WithTeamIDs(teamIDs []uint64) AccessScope {
	if len(teamIDs) == 0 {
		s.TeamIDs = nil
		return s
	}
	seen := make(map[uint64]struct{}, len(teamIDs))
	dedup := make([]uint64, 0, len(teamIDs))
	for _, id := range teamIDs {
		if id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		dedup = append(dedup, id)
	}
	s.TeamIDs = dedup
	return s
}

// HasTeam reports whether s includes active membership in teamID (or is unrestricted).
func (s AccessScope) HasTeam(teamID uint64) bool {
	if s.Unrestricted {
		return true
	}
	if teamID == 0 {
		return false
	}
	for _, id := range s.TeamIDs {
		if id == teamID {
			return true
		}
	}
	return false
}

// AllowsOperationalEntity reports whether an incident or alert silence with
// optional correlated resource (envID, ownerID) and optional owningTeamID is
// visible under s. Uncorrelated rows (both resource and owningTeamID absent)
// are hidden from restricted scopes (fail-closed).
func (s AccessScope) AllowsOperationalEntity(resourceEnvID, resourceOwnerID, owningTeamID *uint64) bool {
	if s.Unrestricted {
		return true
	}
	if resourceEnvID != nil && resourceOwnerID != nil && *resourceEnvID > 0 && *resourceOwnerID > 0 {
		if s.Allows(*resourceEnvID, *resourceOwnerID) {
			return true
		}
	}
	if owningTeamID != nil && *owningTeamID > 0 && s.HasTeam(*owningTeamID) {
		return true
	}
	return false
}

// DenormalizedScopeSQLPredicate renders a parameterized MySQL WHERE fragment
// over immutable denormalized scope columns (<envCol>, <ownerCol>) OR active
// team membership on <teamCol>. It NEVER joins live resources, preserving
// immutable audit scope if a CI later changes owner/environment. Rows where
// all three columns are NULL fail closed and are hidden from scoped callers.
func (s AccessScope) DenormalizedScopeSQLPredicate(envCol, ownerCol, teamCol string) (string, []any, bool) {
	if s.Unrestricted {
		return "", nil, false
	}
	var branches []string
	var args []any

	if !s.DenyAll && len(s.Rules) > 0 && strings.TrimSpace(envCol) != "" && strings.TrimSpace(ownerCol) != "" {
		envC := strings.TrimSpace(envCol)
		ownC := strings.TrimSpace(ownerCol)
		ruleClauses := make([]string, 0, len(s.Rules))
		for _, r := range s.Rules {
			switch {
			case r.EnvironmentID != nil && r.OwnerID != nil:
				ruleClauses = append(ruleClauses, "("+envC+" = ? and "+ownC+" = ?)")
				args = append(args, *r.EnvironmentID, *r.OwnerID)
			case r.EnvironmentID != nil:
				ruleClauses = append(ruleClauses, "("+envC+" = ?)")
				args = append(args, *r.EnvironmentID)
			case r.OwnerID != nil:
				ruleClauses = append(ruleClauses, "("+ownC+" = ?)")
				args = append(args, *r.OwnerID)
			}
		}
		if len(ruleClauses) > 0 {
			branches = append(branches, "("+strings.Join(ruleClauses, " or ")+")")
		}
	}
	if len(s.TeamIDs) > 0 && strings.TrimSpace(teamCol) != "" {
		placeholders := make([]string, len(s.TeamIDs))
		for i, id := range s.TeamIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		branches = append(branches, "("+strings.TrimSpace(teamCol)+" in ("+strings.Join(placeholders, ",")+"))")
	}
	if len(branches) == 0 {
		return "1 = 0", nil, true
	}
	return "(" + strings.Join(branches, " or ") + ")", args, true
}

// OperationalEntitySQLPredicate renders a parameterized MySQL WHERE fragment
// for incidents or alert_silences joined LEFT JOIN resources <resAlias>.
// Restricted callers match rows whose correlated resource satisfies team_scopes
// OR whose <teamCol> belongs to the caller's active TeamIDs. Rows with both
// NULL resource and NULL team fail closed and are hidden from scoped callers.
func (s AccessScope) OperationalEntitySQLPredicate(resAlias, teamCol string) (string, []any, bool) {
	if s.Unrestricted {
		return "", nil, false
	}
	resPrefix := ""
	if strings.TrimSpace(resAlias) != "" {
		resPrefix = strings.TrimSpace(resAlias) + "."
	}
	var branches []string
	var args []any

	if !s.DenyAll && len(s.Rules) > 0 {
		resPred, resArgs, applied := s.ResourceSQLPredicate(resAlias)
		if applied && resPred != "1 = 0" {
			branches = append(branches, "("+resPrefix+"id is not null and "+resPred+")")
			args = append(args, resArgs...)
		}
	}
	if len(s.TeamIDs) > 0 && strings.TrimSpace(teamCol) != "" {
		placeholders := make([]string, len(s.TeamIDs))
		for i, id := range s.TeamIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		branches = append(branches, "("+strings.TrimSpace(teamCol)+" in ("+strings.Join(placeholders, ",")+"))")
	}
	if len(branches) == 0 {
		return "1 = 0", nil, true
	}
	return "(" + strings.Join(branches, " or ") + ")", args, true
}

// IsRestricted reports whether this scope restricts visibility to specific bindings.
func (s AccessScope) IsRestricted() bool {
	return !s.Unrestricted
}

// Allows reports whether a resource with (environmentID, ownerID) is visible
// under this scope. Fails closed when restricted with zero rules.
func (s AccessScope) Allows(environmentID, ownerID uint64) bool {
	if s.Unrestricted {
		return true
	}
	if s.DenyAll || len(s.Rules) == 0 {
		return false
	}
	for _, r := range s.Rules {
		envOK := r.EnvironmentID == nil || *r.EnvironmentID == environmentID
		ownerOK := r.OwnerID == nil || *r.OwnerID == ownerID
		if envOK && ownerOK {
			return true
		}
	}
	return false
}

// AllowsExplicitScopeDimensions strictly verifies that a target scoped only by
// (envID, ownerID) is completely contained inside the caller's AccessScope
// rules (used after resolving any team/resource-derived dimensions, [W1-P0-3]).
func (s AccessScope) AllowsExplicitScopeDimensions(envID, ownerID *uint64) bool {
	if s.Unrestricted {
		return true
	}
	if s.DenyAll || len(s.Rules) == 0 {
		return false
	}
	if envID != nil && ownerID != nil {
		return s.Allows(*envID, *ownerID)
	}
	for _, r := range s.Rules {
		if envID != nil && ownerID == nil && r.EnvironmentID != nil && *r.EnvironmentID == *envID && r.OwnerID == nil {
			return true
		}
		if ownerID != nil && envID == nil && r.OwnerID != nil && *r.OwnerID == *ownerID && r.EnvironmentID == nil {
			return true
		}
	}
	return false
}

// MayAllowScopeDimensions performs pre-lookup scope validation when a caller
// specifies scopeEnvironmentId and/or scopeOwnerId alongside a teamId or
// resourceId whose complementary dimension will be resolved in the transaction.
// It fails closed whenever no active scope rule can satisfy the supplied fields.
func (s AccessScope) MayAllowScopeDimensions(envID, ownerID *uint64) bool {
	if s.Unrestricted {
		return true
	}
	if s.DenyAll || len(s.Rules) == 0 {
		return false
	}
	if envID != nil && ownerID != nil {
		return s.Allows(*envID, *ownerID)
	}
	for _, r := range s.Rules {
		if envID != nil && (r.EnvironmentID == nil || *r.EnvironmentID == *envID) {
			return true
		}
		if ownerID != nil && (r.OwnerID == nil || *r.OwnerID == *ownerID) {
			return true
		}
	}
	return false
}

// AllowsDenormalizedScope reports whether an operational row carrying
// denormalized (envID, ownerID, teamID) is visible under this AccessScope,
// mirroring DenormalizedScopeSQLPredicate.
func (s AccessScope) AllowsDenormalizedScope(envID, ownerID, teamID *uint64) bool {
	if s.Unrestricted {
		return true
	}
	if teamID != nil && s.HasTeam(*teamID) {
		return true
	}
	if s.DenyAll || len(s.Rules) == 0 {
		return false
	}
	for _, r := range s.Rules {
		switch {
		case r.EnvironmentID != nil && r.OwnerID != nil:
			if envID != nil && ownerID != nil && *envID == *r.EnvironmentID && *ownerID == *r.OwnerID {
				return true
			}
		case r.EnvironmentID != nil:
			if envID != nil && *envID == *r.EnvironmentID {
				return true
			}
		case r.OwnerID != nil:
			if ownerID != nil && *ownerID == *r.OwnerID {
				return true
			}
		}
	}
	return false
}

// ResourceSQLPredicate renders a parameterized MySQL WHERE fragment over
// `<alias>.environment_id` and `<alias>.owner_id` (or bare column names when
// alias is empty). Returns applied=false when Unrestricted.
func (s AccessScope) ResourceSQLPredicate(alias string) (string, []any, bool) {
	if s.Unrestricted {
		return "", nil, false
	}
	if s.DenyAll || len(s.Rules) == 0 {
		return "1 = 0", nil, true
	}
	prefix := ""
	if strings.TrimSpace(alias) != "" {
		prefix = strings.TrimSpace(alias) + "."
	}
	clauses := make([]string, 0, len(s.Rules))
	args := make([]any, 0, len(s.Rules)*2)
	for _, r := range s.Rules {
		switch {
		case r.EnvironmentID != nil && r.OwnerID != nil:
			clauses = append(clauses, "("+prefix+"environment_id = ? and "+prefix+"owner_id = ?)")
			args = append(args, *r.EnvironmentID, *r.OwnerID)
		case r.EnvironmentID != nil:
			clauses = append(clauses, "("+prefix+"environment_id = ?)")
			args = append(args, *r.EnvironmentID)
		case r.OwnerID != nil:
			clauses = append(clauses, "("+prefix+"owner_id = ?)")
			args = append(args, *r.OwnerID)
		}
	}
	if len(clauses) == 0 {
		return "1 = 0", nil, true
	}
	return "(" + strings.Join(clauses, " or ") + ")", args, true
}

type accessScopeContextKey struct{}

// WithAccessScope attaches a live-resolved AccessScope to ctx.
func WithAccessScope(ctx context.Context, scope AccessScope) context.Context {
	return context.WithValue(ctx, accessScopeContextKey{}, scope)
}

// AccessScopeFromContext extracts the AccessScope stored in ctx, if present.
func AccessScopeFromContext(ctx context.Context) (AccessScope, bool) {
	if ctx == nil {
		return AccessScope{}, false
	}
	scope, ok := ctx.Value(accessScopeContextKey{}).(AccessScope)
	return scope, ok
}
