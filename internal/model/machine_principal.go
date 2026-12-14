// Package model provides domain entities for the resource management system.
package model

import (
	"fmt"
	"time"
)

type MachineScope string

const (
	MachineScopeInventoryRead       MachineScope = "inventory:read"
	MachineScopeRelationsRead       MachineScope = "relations:read"
	MachineScopeGovernedSelect      MachineScope = "governed-select"
	MachineScopeAuditRead           MachineScope = "audit:read"
	MachineScopeNamedViewsRead      MachineScope = "named-views:read"
	MachineScopeInventoryIngest     MachineScope = "inventory:ingest"
	MachineScopeHealthWrite         MachineScope = "health:write"
	MachineScopeCatalogSync         MachineScope = "inventory:catalog-sync"
	MachineScopeDeploymentsWrite    MachineScope = "deployments:write"
	MachineScopeInvestigationsRead  MachineScope = "investigations:read"
	MachineScopeInvestigationsDraft MachineScope = "investigations:draft"
	MachineScopeOpsRead             MachineScope = "ops:read"
	MachineScopePostmortemDraft     MachineScope = "postmortem:draft"
	MachineScopeSQLChangeDraft      MachineScope = "sql_change:draft"
	MachineScopeQueryAccessRequest  MachineScope = "query_access:request"

	DefaultMachineCredentialLifetime = 30 * 24 * time.Hour
	MaxMachineCredentialLifetime     = 90 * 24 * time.Hour
)

var machineScopes = []MachineScope{
	MachineScopeInventoryRead,
	MachineScopeRelationsRead,
	MachineScopeGovernedSelect,
	MachineScopeAuditRead,
	MachineScopeNamedViewsRead,
	MachineScopeInventoryIngest,
	MachineScopeHealthWrite,
	MachineScopeCatalogSync,
	MachineScopeDeploymentsWrite,
	MachineScopeInvestigationsRead,
	MachineScopeInvestigationsDraft,
	MachineScopeOpsRead,
	MachineScopePostmortemDraft,
	MachineScopeSQLChangeDraft,
	MachineScopeQueryAccessRequest,
}

var personalMachineScopes = []MachineScope{
	MachineScopeInventoryRead,
	MachineScopeRelationsRead,
	MachineScopeGovernedSelect,
	MachineScopeInvestigationsRead,
	MachineScopeInvestigationsDraft,
	MachineScopeOpsRead,
	MachineScopePostmortemDraft,
	MachineScopeSQLChangeDraft,
	MachineScopeQueryAccessRequest,
}

type MachinePrincipal struct {
	ID              uint64 `json:"id"`
	Name            string `json:"name"`
	CreatedByUserID uint64 `json:"createdByUserId"`
	// OwnerUserID marks a token issued by a person for their own AI client.
	// Administrator service principals leave it nil.
	OwnerUserID *uint64 `json:"ownerUserId,omitempty"`
	// OwnerAuthorizationVersion is internal lifecycle evidence: a personal
	// token dies when its owner's authorization_version moves on.
	OwnerAuthorizationVersion *uint64   `json:"-"`
	CreatedAt                 time.Time `json:"createdAt"`
}

// MachinePrincipalListItem is the administrator list projection. It exposes
// only the credential lifecycle fields needed to rotate or revoke after reload.
type MachinePrincipalListItem struct {
	ID               uint64                       `json:"id"`
	Name             string                       `json:"name"`
	CreatedByUserID  uint64                       `json:"createdByUserId"`
	OwnerUserID      *uint64                      `json:"ownerUserId,omitempty"`
	CreatedAt        time.Time                    `json:"createdAt"`
	OwnerInvalidated bool                         `json:"ownerInvalidated,omitempty"`
	Credentials      []MachineCredentialLifecycle `json:"credentials"`
}

type MachineCredentialLifecycle struct {
	ID         uint64         `json:"id"`
	Scopes     []MachineScope `json:"scopes,omitempty"`
	CreatedAt  time.Time      `json:"createdAt"`
	ExpiresAt  time.Time      `json:"expiresAt"`
	LastUsedAt *time.Time     `json:"lastUsedAt"`
	RevokedAt  *time.Time     `json:"revokedAt"`
}

type MachineCredential struct {
	ID                      uint64         `json:"id"`
	MachinePrincipalID      uint64         `json:"machinePrincipalId"`
	LookupID                string         `json:"-"`
	Scopes                  []MachineScope `json:"scopes"`
	ExpiresAt               time.Time      `json:"expiresAt"`
	LastUsedAt              *time.Time     `json:"lastUsedAt"`
	RevokedAt               *time.Time     `json:"revokedAt"`
	RotatedFromCredentialID *uint64        `json:"rotatedFromCredentialId"`
	CreatedAt               time.Time      `json:"createdAt"`
}

type MachinePrincipalCreateRequest struct {
	Name      string         `json:"name"`
	Scopes    []MachineScope `json:"scopes"`
	ExpiresAt *time.Time     `json:"expiresAt,omitempty"`
}

type PersonalMachinePrincipalCreateRequest struct {
	Name         string         `json:"name"`
	Scopes       []MachineScope `json:"scopes,omitempty"`
	ExpiresAt    *time.Time     `json:"expiresAt,omitempty"`
	LifetimeDays *int           `json:"lifetimeDays,omitempty"`
}

func (r PersonalMachinePrincipalCreateRequest) Expiry(now time.Time) (time.Time, error) {
	if r.LifetimeDays == nil {
		return ResolveMachineCredentialExpiry(now, r.ExpiresAt)
	}
	if r.ExpiresAt != nil || *r.LifetimeDays < 1 || *r.LifetimeDays > int(MaxMachineCredentialLifetime/(24*time.Hour)) {
		return time.Time{}, fmt.Errorf("specify either expiresAt or a lifetime of 1–90 days")
	}
	return now.UTC().Add(time.Duration(*r.LifetimeDays) * 24 * time.Hour), nil
}

type MachineCredentialRotateRequest struct {
	Scopes    []MachineScope `json:"scopes"`
	ExpiresAt *time.Time     `json:"expiresAt,omitempty"`
}

type MachineCredentialIssue struct {
	Principal  MachinePrincipal  `json:"principal"`
	Credential MachineCredential `json:"credential"`
	Secret     string            `json:"secret"`
}

type MachinePrincipalIdentity struct {
	PersonalOwnerID            uint64         `json:"-"`
	ID                         uint64         `json:"id"`
	Name                       string         `json:"name"`
	CredentialID               uint64         `json:"credentialId"`
	Scopes                     []MachineScope `json:"scopes"`
	AccessScope                AccessScope    `json:"-"`
	OwnerRole                  string         `json:"-"`
	OwnerMFAEnrolled           bool           `json:"-"`
	PolicyRequireMFAProdAccess bool           `json:"-"`
}

func NormalizeMachineScopes(scopes []MachineScope) ([]MachineScope, error) {
	if len(scopes) == 0 {
		return nil, fmt.Errorf("at least one scope is required")
	}
	if len(scopes) > 1 {
		for _, scope := range scopes {
			if scope == MachineScopeCatalogSync {
				return nil, fmt.Errorf("catalog sync must be the only scope on its credential")
			}
		}
	}
	requested := make(map[MachineScope]struct{}, len(scopes))
	for _, scope := range scopes {
		if _, exists := requested[scope]; exists {
			return nil, fmt.Errorf("duplicate scope %q", scope)
		}
		requested[scope] = struct{}{}
	}
	normalized := make([]MachineScope, 0, len(scopes))
	for _, scope := range machineScopes {
		if _, exists := requested[scope]; exists {
			normalized = append(normalized, scope)
			delete(requested, scope)
		}
	}
	if len(requested) != 0 {
		return nil, fmt.Errorf("unknown machine scope")
	}
	return normalized, nil
}

// NormalizePersonalMachineScopes validates and orders the closed allowlist of
// scopes permitted on personally owned machine tokens. Duplicates, unknown
// scopes, and administrative/collector/audit scopes are rejected.
func NormalizePersonalMachineScopes(scopes []MachineScope) ([]MachineScope, error) {
	if len(scopes) == 0 {
		return nil, fmt.Errorf("at least one scope is required")
	}
	requested := make(map[MachineScope]struct{}, len(scopes))
	for _, scope := range scopes {
		if _, exists := requested[scope]; exists {
			return nil, fmt.Errorf("duplicate scope %q", scope)
		}
		requested[scope] = struct{}{}
	}
	normalized := make([]MachineScope, 0, len(scopes))
	for _, scope := range personalMachineScopes {
		if _, exists := requested[scope]; exists {
			normalized = append(normalized, scope)
			delete(requested, scope)
		}
	}
	if len(requested) != 0 {
		return nil, fmt.Errorf("scope is not permitted for personal machine tokens")
	}
	return normalized, nil
}

// IsPersonalOnlyMachineScope reports whether a scope is human-owner-bound and
// therefore forbidden on non-personal administrator service principals.
func IsPersonalOnlyMachineScope(scope MachineScope) bool {
	return scope == MachineScopeInvestigationsRead ||
		scope == MachineScopeInvestigationsDraft ||
		scope == MachineScopeOpsRead ||
		scope == MachineScopePostmortemDraft ||
		scope == MachineScopeSQLChangeDraft ||
		scope == MachineScopeQueryAccessRequest
}

func ResolveMachineCredentialExpiry(now time.Time, requested *time.Time) (time.Time, error) {
	now = now.UTC()
	if requested == nil {
		return now.Add(DefaultMachineCredentialLifetime), nil
	}
	expiresAt := requested.UTC()
	if !expiresAt.After(now) || expiresAt.After(now.Add(MaxMachineCredentialLifetime)) {
		return time.Time{}, fmt.Errorf("expiry must be after now and within 90 days")
	}
	return expiresAt, nil
}
