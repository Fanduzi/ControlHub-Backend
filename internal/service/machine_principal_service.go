// Package service implements business logic for resource management.
package service

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

var (
	ErrMachinePrincipalForbidden         = errors.New("machine principal administration forbidden")
	ErrPersonalCredentialRotateForbidden = fmt.Errorf("%w: personal credentials cannot be rotated by an administrator", ErrMachinePrincipalForbidden)
	ErrPersonalQueryDisabled             = errors.New("personal query tokens are not enabled")
	ErrMachinePrincipalValidation        = errors.New("machine principal validation failed")
	ErrMachineCredentialNotFound         = errors.New("machine credential not found")
	ErrMachineCredentialInvalid          = errors.New("invalid machine credential")
	ErrMachineCredentialExpired          = errors.New("machine credential expired")
	ErrMachineCredentialRevoked          = errors.New("machine credential revoked")
	ErrMachineScopeDenied                = errors.New("machine credential scope denied")
)

type MachineCredentialInsert struct {
	LookupID                string
	SecretHash              [sha256.Size]byte
	Scopes                  []model.MachineScope
	ExpiresAt               time.Time
	CreatedAt               time.Time
	RotatedFromCredentialID *uint64
}

type MachineCredentialAuthentication struct {
	Principal  model.MachinePrincipal
	Credential model.MachineCredential
	SecretHash [sha256.Size]byte
	// Owner lifecycle facts for a personal token (OwnerUserID != nil). They
	// are read at authentication time, never trusted from the credential.
	OwnerActive                      bool
	OwnerCurrentAuthorizationVersion uint64
	OwnerRole                        string
	OwnerAccessMode                  string
	OwnerMFAEnrolled                 bool
	OwnerSecurityPolicy              model.SecurityPolicy
	OwnerAccessScope                 model.AccessScope
}

type MachinePrincipalRepository interface {
	List(context.Context) ([]model.MachinePrincipalListItem, error)
	ListOwned(context.Context, uint64) ([]model.MachinePrincipalListItem, error)
	OwnerOfCredential(context.Context, uint64) (*uint64, error)
	Create(context.Context, uint64, string, MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error)
	CreateOwned(context.Context, uint64, string, MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error)
	Rotate(context.Context, uint64, uint64, MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error)
	Revoke(context.Context, uint64, uint64, time.Time) error
	RevokeOwned(context.Context, uint64, uint64, time.Time) error
	FindCredential(context.Context, string) (MachineCredentialAuthentication, error)
	MarkUsed(context.Context, uint64, time.Time) error
}

func (s *MachinePrincipalService) List(ctx context.Context, actor AuthenticatedUser) ([]model.MachinePrincipalListItem, error) {
	if err := requireMachinePrincipalAdmin(actor); err != nil {
		return nil, err
	}
	return s.repo.List(ctx)
}

// ListOwn returns only the personal tokens this user issued.
func (s *MachinePrincipalService) ListOwn(ctx context.Context, actor AuthenticatedUser) ([]model.MachinePrincipalListItem, error) {
	if actor.ID == 0 {
		return nil, ErrMachinePrincipalForbidden
	}
	return s.repo.ListOwned(ctx, actor.ID)
}

// CreateOwn issues a token owned by the calling person. When scopes are
// omitted it defaults to governed-select for backward compatibility; otherwise
// it enforces the closed personal-token allowlist.
func (s *MachinePrincipalService) CreateOwn(ctx context.Context, actor AuthenticatedUser, req model.PersonalMachinePrincipalCreateRequest) (model.MachineCredentialIssue, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.MachineCredentialIssue{}, ErrMachinePrincipalForbidden
	}
	if actor.RequiresMFAEnrollment() {
		return model.MachineCredentialIssue{}, ErrMFAEnrollmentRequired
	}
	if !s.personalQueries {
		return model.MachineCredentialIssue{}, ErrPersonalQueryDisabled
	}
	requestedScopes := req.Scopes
	if len(requestedScopes) == 0 {
		requestedScopes = []model.MachineScope{model.MachineScopeGovernedSelect}
	}
	scopes, err := model.NormalizePersonalMachineScopes(requestedScopes)
	if err != nil {
		return model.MachineCredentialIssue{}, fmt.Errorf("%w: %v", ErrMachinePrincipalValidation, err)
	}
	name, err := normalizeMachinePrincipalName(req.Name)
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	now := s.now().UTC()
	expiresAt, err := req.Expiry(now)
	if err != nil {
		return model.MachineCredentialIssue{}, fmt.Errorf("%w: %v", ErrMachinePrincipalValidation, err)
	}
	material, err := generateMachineCredential()
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	principal, credential, err := s.repo.CreateOwned(ctx, actor.ID, name, MachineCredentialInsert{
		LookupID: material.LookupID, SecretHash: material.Hash, Scopes: scopes,
		ExpiresAt: expiresAt, CreatedAt: now,
	})
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	return model.MachineCredentialIssue{Principal: principal, Credential: credential, Secret: material.Token}, nil
}

// RevokeOwn revokes a credential only when the caller owns its principal.
// A foreign credential resolves to not-found so the caller cannot probe ids.
func (s *MachinePrincipalService) RevokeOwn(ctx context.Context, actor AuthenticatedUser, credentialID uint64) error {
	if actor.ID == 0 {
		return ErrMachinePrincipalForbidden
	}
	if credentialID == 0 {
		return fmt.Errorf("%w: credential id must be positive", ErrMachinePrincipalValidation)
	}
	if err := s.repo.RevokeOwned(ctx, actor.ID, credentialID, s.now().UTC()); errors.Is(err, sql.ErrNoRows) {
		return ErrMachineCredentialNotFound
	} else {
		return err
	}
}

func (s *MachinePrincipalService) Rotate(ctx context.Context, actor AuthenticatedUser, oldCredentialID uint64, req model.MachineCredentialRotateRequest) (model.MachineCredentialIssue, error) {
	if err := requireMachinePrincipalAdmin(actor); err != nil {
		return model.MachineCredentialIssue{}, err
	}
	if oldCredentialID == 0 {
		return model.MachineCredentialIssue{}, fmt.Errorf("%w: credential id must be positive", ErrMachinePrincipalValidation)
	}
	now := s.now().UTC()
	// Personal tokens belong exclusively to their human owner; administrators
	// retain Revoke as an emergency kill-switch but must never mint a replacement
	// secret that can act as another user.
	owner, err := s.repo.OwnerOfCredential(ctx, oldCredentialID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.MachineCredentialIssue{}, ErrMachineCredentialNotFound
	}
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	if owner != nil {
		return model.MachineCredentialIssue{}, ErrPersonalCredentialRotateForbidden
	}
	scopes, err := model.NormalizeMachineScopes(req.Scopes)
	if err != nil {
		return model.MachineCredentialIssue{}, fmt.Errorf("%w: %v", ErrMachinePrincipalValidation, err)
	}
	for _, scope := range scopes {
		if model.IsPersonalOnlyMachineScope(scope) {
			return model.MachineCredentialIssue{}, fmt.Errorf("%w: scope %s is only permitted for personal tokens", ErrMachinePrincipalValidation, scope)
		}
	}
	expiresAt, err := model.ResolveMachineCredentialExpiry(now, req.ExpiresAt)
	if err != nil {
		return model.MachineCredentialIssue{}, fmt.Errorf("%w: %v", ErrMachinePrincipalValidation, err)
	}
	material, err := generateMachineCredential()
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	principal, credential, err := s.repo.Rotate(ctx, actor.ID, oldCredentialID, MachineCredentialInsert{
		LookupID: material.LookupID, SecretHash: material.Hash, Scopes: scopes,
		ExpiresAt: expiresAt, CreatedAt: now, RotatedFromCredentialID: &oldCredentialID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return model.MachineCredentialIssue{}, ErrMachineCredentialNotFound
	}
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	return model.MachineCredentialIssue{Principal: principal, Credential: credential, Secret: material.Token}, nil
}

func (s *MachinePrincipalService) Revoke(ctx context.Context, actor AuthenticatedUser, credentialID uint64) error {
	if err := requireMachinePrincipalAdmin(actor); err != nil {
		return err
	}
	if credentialID == 0 {
		return fmt.Errorf("%w: credential id must be positive", ErrMachinePrincipalValidation)
	}
	if err := s.repo.Revoke(ctx, actor.ID, credentialID, s.now().UTC()); errors.Is(err, sql.ErrNoRows) {
		return ErrMachineCredentialNotFound
	} else {
		return err
	}
}

func (s *MachinePrincipalService) Authenticate(ctx context.Context, token string, requiredScope model.MachineScope) (model.MachinePrincipalIdentity, error) {
	if _, err := model.NormalizeMachineScopes([]model.MachineScope{requiredScope}); err != nil {
		return model.MachinePrincipalIdentity{}, ErrMachineScopeDenied
	}
	lookupID, hash, err := parseMachineCredential(token)
	if err != nil {
		return model.MachinePrincipalIdentity{}, ErrMachineCredentialInvalid
	}
	auth, err := s.repo.FindCredential(ctx, lookupID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.MachinePrincipalIdentity{}, ErrMachineCredentialInvalid
	}
	if err != nil {
		return model.MachinePrincipalIdentity{}, err
	}
	if subtle.ConstantTimeCompare(auth.SecretHash[:], hash[:]) != 1 {
		return model.MachinePrincipalIdentity{}, ErrMachineCredentialInvalid
	}
	now := s.now().UTC()
	if auth.Credential.RevokedAt != nil {
		return model.MachinePrincipalIdentity{}, ErrMachineCredentialRevoked
	}
	if !now.Before(auth.Credential.ExpiresAt) {
		return model.MachinePrincipalIdentity{}, ErrMachineCredentialExpired
	}
	if !machineCredentialHasScope(auth.Credential.Scopes, requiredScope) {
		return model.MachinePrincipalIdentity{}, ErrMachineScopeDenied
	}
	// A personal token lives only while its owner stays the same active person
	// and may only exercise scopes in the personal allowlist. Deactivation and
	// role changes bump authorization_version, so re-enabling the account never
	// resurrects credentials issued before it.
	if auth.Principal.OwnerUserID != nil {
		if !s.personalQueries {
			return model.MachinePrincipalIdentity{}, ErrMachineScopeDenied
		}
		if strings.EqualFold(strings.TrimSpace(auth.OwnerRole), "viewer") {
			return model.MachinePrincipalIdentity{}, ErrMachineScopeDenied
		}
		if _, err := model.NormalizePersonalMachineScopes([]model.MachineScope{requiredScope}); err != nil {
			return model.MachinePrincipalIdentity{}, ErrMachineScopeDenied
		}
		if !auth.OwnerActive || auth.Principal.OwnerAuthorizationVersion == nil ||
			*auth.Principal.OwnerAuthorizationVersion != auth.OwnerCurrentAuthorizationVersion {
			return model.MachinePrincipalIdentity{}, ErrMachineCredentialRevoked
		}
		// M4: personal tokens must not bypass workspace admin/all-users MFA
		// enforcement policies. Non-compliant owners fail closed as revoked (401).
		if auth.OwnerSecurityPolicy.RequiresMFAForRole(auth.OwnerRole) && !auth.OwnerMFAEnrolled {
			return model.MachinePrincipalIdentity{}, ErrMachineCredentialRevoked
		}
	} else if model.IsPersonalOnlyMachineScope(requiredScope) {
		return model.MachinePrincipalIdentity{}, ErrMachineScopeDenied
	}
	if err := s.repo.MarkUsed(ctx, auth.Credential.ID, now); errors.Is(err, sql.ErrNoRows) {
		return model.MachinePrincipalIdentity{}, ErrMachineCredentialInvalid
	} else if err != nil {
		return model.MachinePrincipalIdentity{}, err
	}
	var ownerID uint64
	scope := model.UnrestrictedAccessScope()
	if auth.Principal.OwnerUserID != nil {
		ownerID = *auth.Principal.OwnerUserID
		if auth.OwnerRole != "admin" && auth.OwnerAccessMode == model.AccessModeScoped {
			scope = auth.OwnerAccessScope
		}
	}
	return model.MachinePrincipalIdentity{
		PersonalOwnerID:            ownerID,
		ID:                         auth.Principal.ID,
		Name:                       auth.Principal.Name,
		CredentialID:               auth.Credential.ID,
		Scopes:                     append([]model.MachineScope(nil), auth.Credential.Scopes...),
		AccessScope:                scope,
		OwnerRole:                  auth.OwnerRole,
		OwnerMFAEnrolled:           auth.OwnerMFAEnrolled,
		PolicyRequireMFAProdAccess: auth.OwnerSecurityPolicy.RequireMFAForProductionAccess,
	}, nil
}

func machineCredentialHasScope(scopes []model.MachineScope, required model.MachineScope) bool {
	for _, scope := range scopes {
		if scope == required {
			return true
		}
	}
	return false
}

type MachinePrincipalService struct {
	repo            MachinePrincipalRepository
	now             func() time.Time
	personalQueries bool
}

// WithPersonalQueries is a construction-time capability. Issuance and use
// are both closed by default; listing and revoking remain available.
func (s *MachinePrincipalService) WithPersonalQueries() *MachinePrincipalService {
	s.personalQueries = true
	return s
}

func NewMachinePrincipalService(repo MachinePrincipalRepository) *MachinePrincipalService {
	return &MachinePrincipalService{repo: repo, now: time.Now}
}

func (s *MachinePrincipalService) WithClock(now func() time.Time) *MachinePrincipalService {
	s.now = now
	return s
}

func (s *MachinePrincipalService) Create(ctx context.Context, actor AuthenticatedUser, req model.MachinePrincipalCreateRequest) (model.MachineCredentialIssue, error) {
	if err := requireMachinePrincipalAdmin(actor); err != nil {
		return model.MachineCredentialIssue{}, err
	}
	name, err := normalizeMachinePrincipalName(req.Name)
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	now := s.now().UTC()
	scopes, err := model.NormalizeMachineScopes(req.Scopes)
	if err != nil {
		return model.MachineCredentialIssue{}, fmt.Errorf("%w: %v", ErrMachinePrincipalValidation, err)
	}
	for _, scope := range scopes {
		if model.IsPersonalOnlyMachineScope(scope) {
			return model.MachineCredentialIssue{}, fmt.Errorf("%w: scope %s is only permitted for personal tokens", ErrMachinePrincipalValidation, scope)
		}
	}
	expiresAt, err := model.ResolveMachineCredentialExpiry(now, req.ExpiresAt)
	if err != nil {
		return model.MachineCredentialIssue{}, fmt.Errorf("%w: %v", ErrMachinePrincipalValidation, err)
	}
	material, err := generateMachineCredential()
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	principal, credential, err := s.repo.Create(ctx, actor.ID, name, MachineCredentialInsert{
		LookupID: material.LookupID, SecretHash: material.Hash, Scopes: scopes,
		ExpiresAt: expiresAt, CreatedAt: now,
	})
	if err != nil {
		return model.MachineCredentialIssue{}, err
	}
	return model.MachineCredentialIssue{Principal: principal, Credential: credential, Secret: material.Token}, nil
}

func requireMachinePrincipalAdmin(actor AuthenticatedUser) error {
	if actor.ID == 0 || actor.Role != "admin" {
		return ErrMachinePrincipalForbidden
	}
	return nil
}

func normalizeMachinePrincipalName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 120 {
		return "", fmt.Errorf("%w: name must contain 1 to 120 characters", ErrMachinePrincipalValidation)
	}
	for _, r := range name {
		if r < 32 {
			return "", fmt.Errorf("%w: name contains control characters", ErrMachinePrincipalValidation)
		}
	}
	return name, nil
}
