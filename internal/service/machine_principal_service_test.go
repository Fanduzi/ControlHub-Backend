// Package service implements business logic for resource management.
package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestMachinePrincipalServiceListReturnsReloadableLifecycleMetadata(t *testing.T) {
	createdAt := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	lastUsedAt := createdAt.Add(time.Hour)
	revokedAt := createdAt.Add(2 * time.Hour)
	repo := &fakeMachinePrincipalRepository{list: []model.MachinePrincipalListItem{{
		ID: 10, Name: "inventory agent", CreatedByUserID: 7, CreatedAt: createdAt,
		Credentials: []model.MachineCredentialLifecycle{
			{ID: 20, Scopes: []model.MachineScope{model.MachineScopeInventoryRead}, CreatedAt: createdAt, ExpiresAt: createdAt.Add(30 * 24 * time.Hour), LastUsedAt: &lastUsedAt},
			{ID: 21, Scopes: []model.MachineScope{model.MachineScopeGovernedSelect}, CreatedAt: createdAt.Add(time.Minute), ExpiresAt: createdAt.Add(30 * 24 * time.Hour), RevokedAt: &revokedAt},
		},
	}}}

	items, err := NewMachinePrincipalService(repo).List(t.Context(), AuthenticatedUser{ID: 7, Role: "admin"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 || len(items[0].Credentials) != 2 || items[0].Credentials[0].ID != 20 || items[0].Credentials[1].RevokedAt == nil {
		t.Fatalf("reloadable lifecycle list = %#v", items)
	}
	if !reflect.DeepEqual(items[0].Credentials[0].Scopes, []model.MachineScope{model.MachineScopeInventoryRead}) {
		t.Fatalf("lifecycle scopes = %#v", items[0].Credentials[0].Scopes)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal lifecycle list: %v", err)
	}
	if !strings.Contains(string(raw), `"scopes":["inventory:read"]`) {
		t.Fatalf("lifecycle list missing scopes: %s", raw)
	}
	for _, forbidden := range []string{"secret", "hash", "lookup", "machinePrincipalId", "rotatedFromCredentialId"} {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(forbidden)) {
			t.Fatalf("lifecycle list exposed %q: %s", forbidden, raw)
		}
	}
}

func TestMachinePrincipalServiceListedCredentialDrivesOverlapAndRevoke(t *testing.T) {
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	svc := NewMachinePrincipalService(repo).WithClock(func() time.Time { return now })
	admin := AuthenticatedUser{ID: 7, Role: "admin"}
	oldIssue, err := svc.Create(t.Context(), admin, model.MachinePrincipalCreateRequest{Name: "inventory agent", Scopes: []model.MachineScope{model.MachineScopeInventoryRead}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	repo.list = []model.MachinePrincipalListItem{{ID: oldIssue.Principal.ID, Credentials: []model.MachineCredentialLifecycle{{ID: oldIssue.Credential.ID, CreatedAt: oldIssue.Credential.CreatedAt, ExpiresAt: oldIssue.Credential.ExpiresAt}}}}
	items, err := svc.List(t.Context(), admin)
	if err != nil || len(items) != 1 || len(items[0].Credentials) != 1 {
		t.Fatalf("List = %#v, %v", items, err)
	}
	listedID := items[0].Credentials[0].ID
	newIssue, err := svc.Rotate(t.Context(), admin, listedID, model.MachineCredentialRotateRequest{Scopes: []model.MachineScope{model.MachineScopeInventoryRead}})
	if err != nil {
		t.Fatalf("Rotate listed credential: %v", err)
	}
	for name, secret := range map[string]string{"old": oldIssue.Secret, "new": newIssue.Secret} {
		if _, err := svc.Authenticate(t.Context(), secret, model.MachineScopeInventoryRead); err != nil {
			t.Fatalf("%s credential during overlap: %v", name, err)
		}
	}
	if err := svc.Revoke(t.Context(), admin, listedID); err != nil {
		t.Fatalf("Revoke listed credential: %v", err)
	}
	if _, err := svc.Authenticate(t.Context(), oldIssue.Secret, model.MachineScopeInventoryRead); !errors.Is(err, ErrMachineCredentialRevoked) {
		t.Fatalf("listed credential after revoke = %v, want revoked", err)
	}
	if _, err := svc.Authenticate(t.Context(), newIssue.Secret, model.MachineScopeInventoryRead); err != nil {
		t.Fatalf("replacement credential after listed revoke: %v", err)
	}
}

func TestMachinePrincipalServiceCreateReturnsSecretOnceAndPersistsHashOnly(t *testing.T) {
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	service := NewMachinePrincipalService(repo).WithClock(func() time.Time { return now })

	issued, err := service.Create(t.Context(), AuthenticatedUser{ID: 7, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name:   "  inventory agent  ",
		Scopes: []model.MachineScope{model.MachineScopeAuditRead, model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if issued.Secret == "" {
		t.Fatal("create must return the plaintext credential")
	}
	if issued.Principal.Name != "inventory agent" || issued.Principal.ID == 0 || issued.Credential.ID == 0 {
		t.Fatalf("issued metadata = %+v", issued)
	}
	if repo.created.SecretHash != sha256.Sum256([]byte(issued.Secret)) {
		t.Fatal("repository received anything other than the irreversible credential hash")
	}
	if repo.created.LookupID == "" || repo.created.ExpiresAt != now.Add(model.DefaultMachineCredentialLifetime) {
		t.Fatalf("persisted credential = %+v", repo.created)
	}
	wantScopes := []model.MachineScope{model.MachineScopeInventoryRead, model.MachineScopeAuditRead}
	if !reflect.DeepEqual(repo.created.Scopes, wantScopes) {
		t.Fatalf("persisted scopes = %v, want %v", repo.created.Scopes, wantScopes)
	}
}

func TestMachinePrincipalServiceCreateRequiresAdminAndValidInput(t *testing.T) {
	repo := &fakeMachinePrincipalRepository{}
	service := NewMachinePrincipalService(repo)

	_, err := service.Create(t.Context(), AuthenticatedUser{ID: 8, Role: "editor"}, model.MachinePrincipalCreateRequest{
		Name: "agent", Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if !errors.Is(err, ErrMachinePrincipalForbidden) {
		t.Fatalf("non-admin error = %v, want forbidden", err)
	}
	_, err = service.Create(t.Context(), AuthenticatedUser{ID: 7, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name: "agent", Scopes: []model.MachineScope{"inventory:write"},
	})
	if !errors.Is(err, ErrMachinePrincipalValidation) {
		t.Fatalf("invalid scope error = %v, want validation", err)
	}
	for _, personalOnly := range []model.MachineScope{
		model.MachineScopeInvestigationsRead,
		model.MachineScopeInvestigationsDraft,
	} {
		if _, err := service.Create(t.Context(), AuthenticatedUser{ID: 7, Role: "admin"}, model.MachinePrincipalCreateRequest{
			Name: "service-agent", Scopes: []model.MachineScope{personalOnly},
		}); !errors.Is(err, ErrMachinePrincipalValidation) {
			t.Fatalf("service Create(%s) error = %v, want validation", personalOnly, err)
		}
	}
	if repo.createCalls != 0 {
		t.Fatalf("repository create calls = %d, want 0", repo.createCalls)
	}
}

func TestMachinePrincipalServiceRotateIssuesOverlappingCredential(t *testing.T) {
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	service := NewMachinePrincipalService(repo).WithClock(func() time.Time { return now })

	issued, err := service.Rotate(t.Context(), AuthenticatedUser{ID: 7, Role: "admin"}, 20, model.MachineCredentialRotateRequest{
		Scopes: []model.MachineScope{model.MachineScopeRelationsRead},
	})
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if issued.Secret == "" || issued.Credential.ID != 21 || issued.Credential.MachinePrincipalID != 10 {
		t.Fatalf("rotated credential = %+v", issued)
	}
	if repo.rotated.SecretHash != sha256.Sum256([]byte(issued.Secret)) {
		t.Fatal("rotation must persist only the new credential hash")
	}
	if repo.rotated.RotatedFromCredentialID == nil || *repo.rotated.RotatedFromCredentialID != 20 {
		t.Fatalf("rotated-from id = %v, want 20", repo.rotated.RotatedFromCredentialID)
	}
	if repo.revokeCalls != 0 {
		t.Fatal("rotation must leave the old credential valid for overlap")
	}
}

func TestMachinePrincipalServiceRotateMapsMissingCredential(t *testing.T) {
	repo := &fakeMachinePrincipalRepository{rotateErr: sql.ErrNoRows}
	svc := NewMachinePrincipalService(repo)

	_, err := svc.Rotate(t.Context(), AuthenticatedUser{ID: 7, Role: "admin"}, 23, model.MachineCredentialRotateRequest{
		Scopes: []model.MachineScope{model.MachineScopeAuditRead},
	})
	if !errors.Is(err, ErrMachineCredentialNotFound) {
		t.Fatalf("Rotate missing credential error = %v, want not found", err)
	}
}

func TestMachinePrincipalServiceRotationOverlapsUntilOldCredentialRevoked(t *testing.T) {
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	service := NewMachinePrincipalService(repo).WithClock(func() time.Time { return now })
	admin := AuthenticatedUser{ID: 7, Role: "admin"}

	oldIssue, err := service.Create(t.Context(), admin, model.MachinePrincipalCreateRequest{
		Name: "inventory agent", Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	newIssue, err := service.Rotate(t.Context(), admin, oldIssue.Credential.ID, model.MachineCredentialRotateRequest{
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}

	for name, token := range map[string]string{"old": oldIssue.Secret, "new": newIssue.Secret} {
		t.Run(name+" overlaps", func(t *testing.T) {
			identity, err := service.Authenticate(t.Context(), token, model.MachineScopeInventoryRead)
			if err != nil || identity.ID != oldIssue.Principal.ID {
				t.Fatalf("Authenticate = %+v, %v", identity, err)
			}
		})
	}
	if err := service.Revoke(t.Context(), admin, oldIssue.Credential.ID); err != nil {
		t.Fatalf("Revoke old: %v", err)
	}
	if _, err := service.Authenticate(t.Context(), oldIssue.Secret, model.MachineScopeInventoryRead); !errors.Is(err, ErrMachineCredentialRevoked) {
		t.Fatalf("old credential after revoke = %v, want revoked", err)
	}
	if _, err := service.Authenticate(t.Context(), newIssue.Secret, model.MachineScopeInventoryRead); err != nil {
		t.Fatalf("new credential after old revoke: %v", err)
	}
}

func TestMachinePrincipalServiceAuthenticateRejectsExpiryAndMissingScope(t *testing.T) {
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	service := NewMachinePrincipalService(repo).WithClock(func() time.Time { return now })
	expiresAt := now.Add(time.Hour)
	issued, err := service.Create(t.Context(), AuthenticatedUser{ID: 7, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name: "audit agent", Scopes: []model.MachineScope{model.MachineScopeAuditRead}, ExpiresAt: &expiresAt,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := service.Authenticate(t.Context(), issued.Secret, model.MachineScopeInventoryRead); !errors.Is(err, ErrMachineScopeDenied) {
		t.Fatalf("missing scope error = %v, want scope denied", err)
	}
	now = expiresAt
	if _, err := service.Authenticate(t.Context(), issued.Secret, model.MachineScopeAuditRead); !errors.Is(err, ErrMachineCredentialExpired) {
		t.Fatalf("expiry boundary error = %v, want expired", err)
	}
	if _, err := service.Authenticate(t.Context(), "not-a-credential", model.MachineScopeAuditRead); !errors.Is(err, ErrMachineCredentialInvalid) {
		t.Fatalf("malformed error = %v, want invalid", err)
	}
}

type fakeMachinePrincipalRepository struct {
	list        []model.MachinePrincipalListItem
	createCalls int
	created     MachineCredentialInsert
	rotateCalls int
	rotated     MachineCredentialInsert
	rotateErr   error
	revokeCalls int
	ownCreates  []uint64
	ownRevokes  []uint64
	credentials map[string]MachineCredentialAuthentication
	used        []uint64
}

func (f *fakeMachinePrincipalRepository) List(context.Context) ([]model.MachinePrincipalListItem, error) {
	return f.list, nil
}

func (f *fakeMachinePrincipalRepository) OwnerOfCredential(_ context.Context, credentialID uint64) (*uint64, error) {
	if credentialID == 21 {
		owner := uint64(41)
		return &owner, nil
	}
	if credentialID == 20 {
		return nil, nil
	}
	return nil, sql.ErrNoRows
}

func (f *fakeMachinePrincipalRepository) ListOwned(_ context.Context, ownerUserID uint64) ([]model.MachinePrincipalListItem, error) {
	return f.list, nil
}

func (f *fakeMachinePrincipalRepository) CreateOwned(_ context.Context, ownerUserID uint64, name string, credential MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error) {
	f.ownCreates = append(f.ownCreates, ownerUserID)
	f.created = credential
	version := uint64(1)
	principal := model.MachinePrincipal{ID: 11, Name: name, CreatedByUserID: ownerUserID, OwnerUserID: &ownerUserID,
		OwnerAuthorizationVersion: &version, CreatedAt: credential.CreatedAt}
	stored := model.MachineCredential{ID: 21, MachinePrincipalID: 11, LookupID: credential.LookupID, Scopes: credential.Scopes, ExpiresAt: credential.ExpiresAt, CreatedAt: credential.CreatedAt}
	f.store(principal, stored, credential.SecretHash)
	return principal, stored, nil
}

func (f *fakeMachinePrincipalRepository) RevokeOwned(_ context.Context, ownerUserID, credentialID uint64, _ time.Time) error {
	f.ownRevokes = append(f.ownRevokes, credentialID)
	if credentialID != 21 {
		return sql.ErrNoRows
	}
	return nil
}

func (f *fakeMachinePrincipalRepository) Create(_ context.Context, actorID uint64, name string, credential MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error) {
	f.createCalls++
	f.created = credential
	principal := model.MachinePrincipal{ID: 10, Name: name, CreatedByUserID: actorID, CreatedAt: credential.CreatedAt}
	stored := model.MachineCredential{
		ID: 20, MachinePrincipalID: 10, LookupID: credential.LookupID, Scopes: credential.Scopes,
		ExpiresAt: credential.ExpiresAt, CreatedAt: credential.CreatedAt,
	}
	f.store(principal, stored, credential.SecretHash)
	return principal, stored, nil
}

func (f *fakeMachinePrincipalRepository) Rotate(_ context.Context, _ uint64, oldCredentialID uint64, credential MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error) {
	f.rotateCalls++
	f.rotated = credential
	if f.rotateErr != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, f.rotateErr
	}
	principal := model.MachinePrincipal{ID: 10, Name: "inventory agent"}
	stored := model.MachineCredential{
		ID: 21, MachinePrincipalID: 10, LookupID: credential.LookupID, Scopes: credential.Scopes,
		ExpiresAt: credential.ExpiresAt, RotatedFromCredentialID: &oldCredentialID, CreatedAt: credential.CreatedAt,
	}
	f.store(principal, stored, credential.SecretHash)
	return principal, stored, nil
}

func (f *fakeMachinePrincipalRepository) Revoke(_ context.Context, _ uint64, credentialID uint64, revokedAt time.Time) error {
	f.revokeCalls++
	for lookupID, auth := range f.credentials {
		if auth.Credential.ID == credentialID {
			auth.Credential.RevokedAt = &revokedAt
			f.credentials[lookupID] = auth
			return nil
		}
	}
	return nil
}

func (f *fakeMachinePrincipalRepository) FindCredential(_ context.Context, lookupID string) (MachineCredentialAuthentication, error) {
	auth, ok := f.credentials[lookupID]
	if !ok {
		return MachineCredentialAuthentication{}, errors.New("not found")
	}
	return auth, nil
}

func (f *fakeMachinePrincipalRepository) MarkUsed(_ context.Context, credentialID uint64, _ time.Time) error {
	f.used = append(f.used, credentialID)
	return nil
}

func (f *fakeMachinePrincipalRepository) store(principal model.MachinePrincipal, credential model.MachineCredential, hash [sha256.Size]byte) {
	if f.credentials == nil {
		f.credentials = make(map[string]MachineCredentialAuthentication)
	}
	f.credentials[credential.LookupID] = MachineCredentialAuthentication{Principal: principal, Credential: credential, SecretHash: hash}
}

func TestPersonalTokenIsOwnedByItsIssuerAndEnforcesPersonalAllowlist(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	svc := NewMachinePrincipalService(repo).WithPersonalQueries().WithClock(func() time.Time { return now })
	editor := AuthenticatedUser{ID: 41, Role: "editor"}

	// Omitted scopes default to ["governed-select"] for backward compatibility.
	issue, err := svc.CreateOwn(t.Context(), editor, model.PersonalMachinePrincipalCreateRequest{Name: "my laptop agent"})
	if err != nil {
		t.Fatalf("CreateOwn default: %v", err)
	}
	if issue.Principal.OwnerUserID == nil || *issue.Principal.OwnerUserID != 41 || issue.Principal.CreatedByUserID != 41 {
		t.Fatalf("owner attribution = %#v", issue.Principal)
	}
	if len(repo.created.Scopes) != 1 || repo.created.Scopes[0] != model.MachineScopeGovernedSelect {
		t.Fatalf("personal scopes = %v", repo.created.Scopes)
	}
	if got := repo.created.ExpiresAt; got.Sub(now) != model.DefaultMachineCredentialLifetime {
		t.Fatalf("default lifetime = %v", got.Sub(now))
	}

	// All 5 allowlisted personal scopes are accepted and canonicalized.
	multi, err := svc.CreateOwn(t.Context(), editor, model.PersonalMachinePrincipalCreateRequest{
		Name: "full mcp agent",
		Scopes: []model.MachineScope{
			model.MachineScopeInvestigationsDraft,
			model.MachineScopeGovernedSelect,
			model.MachineScopeRelationsRead,
			model.MachineScopeInventoryRead,
			model.MachineScopeInvestigationsRead,
		},
	})
	if err != nil {
		t.Fatalf("CreateOwn full personal allowlist: %v", err)
	}
	wantAll := []model.MachineScope{
		model.MachineScopeInventoryRead,
		model.MachineScopeRelationsRead,
		model.MachineScopeGovernedSelect,
		model.MachineScopeInvestigationsRead,
		model.MachineScopeInvestigationsDraft,
	}
	if !reflect.DeepEqual(multi.Credential.Scopes, wantAll) {
		t.Fatalf("canonical personal scopes = %v, want %v", multi.Credential.Scopes, wantAll)
	}

	// Non-personal, duplicate, and unknown scopes are rejected.
	for _, scopes := range [][]model.MachineScope{
		{model.MachineScopeAuditRead},
		{model.MachineScopeNamedViewsRead},
		{model.MachineScopeInventoryIngest},
		{model.MachineScopeHealthWrite},
		{model.MachineScopeCatalogSync},
		{model.MachineScopeDeploymentsWrite},
		{model.MachineScopeGovernedSelect, model.MachineScopeAuditRead},
		{model.MachineScopeGovernedSelect, model.MachineScopeGovernedSelect},
		{"unknown:scope"},
	} {
		if _, err := svc.CreateOwn(t.Context(), editor, model.PersonalMachinePrincipalCreateRequest{Name: "sneaky", Scopes: scopes}); !errors.Is(err, ErrMachinePrincipalValidation) {
			t.Fatalf("CreateOwn(%v) err = %v, want validation", scopes, err)
		}
	}
	if len(repo.ownCreates) != 2 {
		t.Fatalf("rejected scopes still created principals: %v", repo.ownCreates)
	}
	if _, err := svc.CreateOwn(t.Context(), AuthenticatedUser{}, model.PersonalMachinePrincipalCreateRequest{Name: "anon"}); !errors.Is(err, ErrMachinePrincipalForbidden) {
		t.Fatalf("anonymous CreateOwn err = %v", err)
	}
}

func TestPersonalTokenOnlyRevokesOwnCredentials(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	svc := NewMachinePrincipalService(repo).WithClock(func() time.Time { return now })
	owner := AuthenticatedUser{ID: 41, Role: "editor"}
	if err := svc.RevokeOwn(t.Context(), owner, 21); err != nil {
		t.Fatalf("RevokeOwn own credential: %v", err)
	}
	if err := svc.RevokeOwn(t.Context(), owner, 99); !errors.Is(err, ErrMachineCredentialNotFound) {
		t.Fatalf("RevokeOwn foreign err = %v, want not found", err)
	}
	if _, err := svc.ListOwn(t.Context(), owner); err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	if _, err := svc.ListOwn(t.Context(), AuthenticatedUser{}); !errors.Is(err, ErrMachinePrincipalForbidden) {
		t.Fatalf("anonymous ListOwn err = %v", err)
	}
}

func TestPersonalTokenDiesWhenItsOwnerIsNotTheSameActivePerson(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	svc := NewMachinePrincipalService(repo).WithPersonalQueries().WithClock(func() time.Time { return now })
	issued, err := svc.CreateOwn(t.Context(), AuthenticatedUser{ID: 41, Role: "editor"}, model.PersonalMachinePrincipalCreateRequest{Name: "my laptop agent"})
	if err != nil {
		t.Fatalf("CreateOwn: %v", err)
	}
	lookupID, _, err := parseMachineCredential(issued.Secret)
	if err != nil {
		t.Fatalf("parse issued secret: %v", err)
	}
	auth, ok := repo.credentials[lookupID]
	if !ok {
		t.Fatal("issued personal credential was not persisted")
	}

	// Healthy: the owner is still active at the captured version.
	auth.OwnerActive, auth.OwnerCurrentAuthorizationVersion = true, 1
	repo.credentials[lookupID] = auth
	if _, err := svc.Authenticate(t.Context(), issued.Secret, model.MachineScopeGovernedSelect); err != nil {
		t.Fatalf("authenticate healthy personal token: %v", err)
	}

	// Deactivated owner: refuse with the revoked class, never a fresh execution.
	auth.OwnerActive = false
	repo.credentials[lookupID] = auth
	if _, err := svc.Authenticate(t.Context(), issued.Secret, model.MachineScopeGovernedSelect); !errors.Is(err, ErrMachineCredentialRevoked) {
		t.Fatalf("inactive owner error = %v, want revoked", err)
	}

	// Re-enabled owner: SetActive bumps authorization_version, so the old token
	// must not come back to life.
	auth.OwnerActive, auth.OwnerCurrentAuthorizationVersion = true, 2
	repo.credentials[lookupID] = auth
	if _, err := svc.Authenticate(t.Context(), issued.Secret, model.MachineScopeGovernedSelect); !errors.Is(err, ErrMachineCredentialRevoked) {
		t.Fatalf("re-enabled owner error = %v, want revoked", err)
	}

	// A service principal has no owner and is unaffected by this rule.
	admin := AuthenticatedUser{ID: 7, Role: "admin"}
	serviceIssued, err := svc.Create(t.Context(), admin, model.MachinePrincipalCreateRequest{Name: "inventory agent", Scopes: []model.MachineScope{model.MachineScopeInventoryRead}})
	if err != nil {
		t.Fatalf("Create service principal: %v", err)
	}
	serviceLookup, _, err := parseMachineCredential(serviceIssued.Secret)
	if err != nil {
		t.Fatalf("parse service secret: %v", err)
	}
	serviceAuth := repo.credentials[serviceLookup]
	serviceAuth.OwnerActive, serviceAuth.OwnerCurrentAuthorizationVersion = false, 99
	repo.credentials[serviceLookup] = serviceAuth
	if _, err := svc.Authenticate(t.Context(), serviceIssued.Secret, model.MachineScopeInventoryRead); err != nil {
		t.Fatalf("service token must ignore owner lifecycle: %v", err)
	}
}

func TestRotationCannotWidenAPersonalTokenScope(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	svc := NewMachinePrincipalService(repo).WithClock(func() time.Time { return now })
	admin := AuthenticatedUser{ID: 7, Role: "admin"}

	// Administrators must NEVER rotate another user's personal credential (21):
	// minting a new secret for a personal principal would let an admin impersonate
	// that user and read their private investigations.
	for _, scopes := range [][]model.MachineScope{
		{model.MachineScopeGovernedSelect},
		{model.MachineScopeInvestigationsRead, model.MachineScopeGovernedSelect},
		{model.MachineScopeAuditRead},
	} {
		if _, err := svc.Rotate(t.Context(), admin, 21, model.MachineCredentialRotateRequest{Scopes: scopes}); !errors.Is(err, ErrMachinePrincipalForbidden) || !errors.Is(err, ErrPersonalCredentialRotateForbidden) {
			t.Fatalf("admin Rotate personal credential(%v) error = %v, want ErrPersonalCredentialRotateForbidden", scopes, err)
		}
	}
	if repo.rotateCalls != 0 {
		t.Fatalf("forbidden personal rotation reached the repository %d times", repo.rotateCalls)
	}
	// Administrators retain Revoke on personal credentials as an emergency kill-switch.
	if err := svc.Revoke(t.Context(), admin, 21); err != nil {
		t.Fatalf("admin emergency Revoke of personal credential failed: %v", err)
	}
	// Service principal credential 20 rejects personal-only investigations scopes.
	for _, personalOnly := range []model.MachineScope{model.MachineScopeInvestigationsRead, model.MachineScopeInvestigationsDraft} {
		if _, err := svc.Rotate(t.Context(), admin, 20, model.MachineCredentialRotateRequest{Scopes: []model.MachineScope{personalOnly}}); !errors.Is(err, ErrMachinePrincipalValidation) {
			t.Fatalf("service rotation(%s) error = %v, want validation", personalOnly, err)
		}
	}
	// Service principal credential 20 can rotate to ordinary service scopes.
	if _, err := svc.Rotate(t.Context(), admin, 20, model.MachineCredentialRotateRequest{Scopes: []model.MachineScope{model.MachineScopeInventoryRead}}); err != nil {
		t.Fatalf("service rotation: %v", err)
	}
}

func TestAuthenticateEnforcesPersonalAndServiceScopeBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	svc := NewMachinePrincipalService(repo).WithPersonalQueries().WithClock(func() time.Time { return now })

	// Personal token with investigations:read authenticates for investigations:read.
	personal, err := svc.CreateOwn(t.Context(), AuthenticatedUser{ID: 41, Role: "editor"}, model.PersonalMachinePrincipalCreateRequest{
		Name:   "inv-reader",
		Scopes: []model.MachineScope{model.MachineScopeInvestigationsRead, model.MachineScopeGovernedSelect},
	})
	if err != nil {
		t.Fatalf("CreateOwn: %v", err)
	}
	lookupID, _, err := parseMachineCredential(personal.Secret)
	if err != nil {
		t.Fatalf("parse personal secret: %v", err)
	}
	auth := repo.credentials[lookupID]
	auth.OwnerActive, auth.OwnerCurrentAuthorizationVersion = true, 1
	// Even if a tampered row carries audit:read on a personal principal, Authenticate refuses it.
	auth.Credential.Scopes = append(auth.Credential.Scopes, model.MachineScopeAuditRead)
	repo.credentials[lookupID] = auth

	id, err := svc.Authenticate(t.Context(), personal.Secret, model.MachineScopeInvestigationsRead)
	if err != nil || id.PersonalOwnerID != 41 {
		t.Fatalf("Authenticate personal investigations:read = %+v, %v", id, err)
	}
	if _, err := svc.Authenticate(t.Context(), personal.Secret, model.MachineScopeAuditRead); !errors.Is(err, ErrMachineScopeDenied) {
		t.Fatalf("personal token authenticating audit:read = %v, want ErrMachineScopeDenied", err)
	}

	// Service principal carrying a tampered investigations:read row is refused by Authenticate.
	svcIssued, err := svc.Create(t.Context(), AuthenticatedUser{ID: 7, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name:   "svc-reader",
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("Create service: %v", err)
	}
	svcLookup, _, err := parseMachineCredential(svcIssued.Secret)
	if err != nil {
		t.Fatalf("parse service secret: %v", err)
	}
	svcAuth := repo.credentials[svcLookup]
	svcAuth.Credential.Scopes = append(svcAuth.Credential.Scopes, model.MachineScopeInvestigationsRead)
	repo.credentials[svcLookup] = svcAuth
	if _, err := svc.Authenticate(t.Context(), svcIssued.Secret, model.MachineScopeInvestigationsRead); !errors.Is(err, ErrMachineScopeDenied) {
		t.Fatalf("service token authenticating investigations:read = %v, want ErrMachineScopeDenied", err)
	}
}

func TestV140PersonalOnlySREScopesAndViewerDefenseInDepth(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	repo := &fakeMachinePrincipalRepository{}
	svc := NewMachinePrincipalService(repo).WithClock(func() time.Time { return now }).WithPersonalQueries()

	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// Service principals MUST NOT obtain ops:read or postmortem:draft.
	for _, scope := range []model.MachineScope{model.MachineScopeOpsRead, model.MachineScopePostmortemDraft} {
		if _, err := svc.Create(t.Context(), admin, model.MachinePrincipalCreateRequest{
			Name:   "svc-sre-" + string(scope),
			Scopes: []model.MachineScope{scope},
		}); !errors.Is(err, ErrMachinePrincipalValidation) {
			t.Fatalf("Create service with %s = %v, want ErrMachinePrincipalValidation", scope, err)
		}
	}

	// Personal non-viewer owner can mint all 7 personal scopes together.
	issued, err := svc.CreateOwn(t.Context(), editor, model.PersonalMachinePrincipalCreateRequest{
		Name: "sre-byoa",
		Scopes: []model.MachineScope{
			model.MachineScopeInventoryRead,
			model.MachineScopeRelationsRead,
			model.MachineScopeGovernedSelect,
			model.MachineScopeInvestigationsRead,
			model.MachineScopeInvestigationsDraft,
			model.MachineScopeOpsRead,
			model.MachineScopePostmortemDraft,
		},
	})
	if err != nil {
		t.Fatalf("CreateOwn with all 7 personal scopes: %v", err)
	}
	lookup, _, err := parseMachineCredential(issued.Secret)
	if err != nil {
		t.Fatalf("parse personal secret: %v", err)
	}
	rec := repo.credentials[lookup]
	rec.OwnerActive = true
	rec.OwnerCurrentAuthorizationVersion = 1
	rec.OwnerRole = "editor"
	repo.credentials[lookup] = rec
	for _, scope := range []model.MachineScope{model.MachineScopeOpsRead, model.MachineScopePostmortemDraft} {
		id, err := svc.Authenticate(t.Context(), issued.Secret, scope)
		if err != nil || id.PersonalOwnerID != editor.ID {
			t.Fatalf("Authenticate personal %s = (%+v, %v), want owner %d", scope, id, err, editor.ID)
		}
	}

	// Defense-in-depth: even if OwnerRole is manually altered to viewer without
	// bumping authorization_version, Authenticate MUST reject with ErrMachineScopeDenied.
	rec = repo.credentials[lookup]
	rec.OwnerRole = "viewer"
	repo.credentials[lookup] = rec
	for _, scope := range []model.MachineScope{model.MachineScopeOpsRead, model.MachineScopePostmortemDraft} {
		if _, err := svc.Authenticate(t.Context(), issued.Secret, scope); !errors.Is(err, ErrMachineScopeDenied) {
			t.Fatalf("viewer personal token Authenticate(%s) = %v, want ErrMachineScopeDenied", scope, err)
		}
	}

	// Tampered service principal carrying ops:read or postmortem:draft is rejected.
	svcIssued, err := svc.Create(t.Context(), admin, model.MachinePrincipalCreateRequest{
		Name:   "svc-tampered-sre",
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("Create service: %v", err)
	}
	svcLookup, _, err := parseMachineCredential(svcIssued.Secret)
	if err != nil {
		t.Fatalf("parse service secret: %v", err)
	}
	svcAuth := repo.credentials[svcLookup]
	svcAuth.Credential.Scopes = append(svcAuth.Credential.Scopes, model.MachineScopeOpsRead, model.MachineScopePostmortemDraft)
	repo.credentials[svcLookup] = svcAuth
	for _, scope := range []model.MachineScope{model.MachineScopeOpsRead, model.MachineScopePostmortemDraft} {
		if _, err := svc.Authenticate(t.Context(), svcIssued.Secret, scope); !errors.Is(err, ErrMachineScopeDenied) {
			t.Fatalf("service token Authenticate(%s) = %v, want ErrMachineScopeDenied", scope, err)
		}
	}
}
