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
type AccessScope struct {
	Unrestricted bool
	DenyAll      bool
	Rules        []AccessScopeRule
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
