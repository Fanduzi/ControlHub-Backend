// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func TestMachinePrincipalRepositoryCreateCommitsHashAndSafeAudit(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	repo := NewMachinePrincipalRepository(db)
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	expiresAt := now.Add(30 * 24 * time.Hour)
	plaintext := "chmp_abcdefghijklmnop.this-plaintext-must-never-persist"
	hash := sha256.Sum256([]byte(plaintext))

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO machine_principals").
		WithArgs("inventory agent", uint64(7), nil, nil, now).
		WillReturnResult(sqlmock.NewResult(10, 1))
	mock.ExpectExec("INSERT INTO machine_principal_credentials").
		WithArgs(uint64(10), "abcdefghijklmnop", hash[:], `["inventory:read"]`, expiresAt, nil, uint64(7), now).
		WillReturnResult(sqlmock.NewResult(20, 1))
	mock.ExpectExec("INSERT INTO audit_events").
		WithArgs(uint64(7), "machine_principal.created", "success", auditJSONWithout(plaintext)).
		WillReturnResult(sqlmock.NewResult(30, 1))
	mock.ExpectCommit()

	principal, credential, err := repo.Create(t.Context(), 7, "inventory agent", service.MachineCredentialInsert{
		LookupID: "abcdefghijklmnop", SecretHash: hash,
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead}, ExpiresAt: expiresAt, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if principal.ID != 10 || credential.ID != 20 || credential.MachinePrincipalID != 10 {
		t.Fatalf("created principal/credential = %+v / %+v", principal, credential)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestMachinePrincipalRepositoryListAggregatesSafeLifecycleMetadata(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	createdAt := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	lastUsedAt := createdAt.Add(time.Hour)
	revokedAt := createdAt.Add(2 * time.Hour)
	maxCredentialID := ^uint64(0)
	mock.ExpectQuery("SELECT p.id, p.name, p.created_by_user_id, p.owner_user_id, p.created_at").WillReturnRows(sqlmock.NewRows([]string{
		"principal_id", "principal_name", "created_by_user_id", "owner_user_id", "principal_created_at", "credential_id", "credential_created_at", "expires_at", "last_used_at", "revoked_at", "owner_invalidated",
	}).
		AddRow(10, "inventory agent", 7, nil, createdAt, 20, createdAt, createdAt.Add(30*24*time.Hour), lastUsedAt, nil, false).
		AddRow(10, "inventory agent", 7, nil, createdAt, 21, createdAt.Add(time.Minute), createdAt.Add(30*24*time.Hour), nil, revokedAt, false).
		AddRow(11, "max-id agent", 7, nil, createdAt, "18446744073709551615", createdAt, createdAt.Add(30*24*time.Hour), nil, nil, false))

	items, err := NewMachinePrincipalRepository(db).List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 2 || len(items[0].Credentials) != 2 || items[0].Credentials[0].ID != 20 || items[0].Credentials[0].LastUsedAt == nil || items[0].Credentials[1].RevokedAt == nil || items[1].Credentials[0].ID != maxCredentialID {
		t.Fatalf("aggregated lifecycle list = %#v", items)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal lifecycle list: %v", err)
	}
	for _, forbidden := range []string{"secret", "hash", "lookup", "scope", "machinePrincipalId", "rotatedFromCredentialId"} {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(forbidden)) {
			t.Fatalf("list exposed %q: %s", forbidden, raw)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestMachinePrincipalRepositoryCreateRollsBackWhenAuditFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	repo := NewMachinePrincipalRepository(db)
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	hash := sha256.Sum256([]byte("synthetic credential"))

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO machine_principals").WillReturnResult(sqlmock.NewResult(10, 1))
	mock.ExpectExec("INSERT INTO machine_principal_credentials").WillReturnResult(sqlmock.NewResult(20, 1))
	mock.ExpectExec("INSERT INTO audit_events").WillReturnError(sql.ErrConnDone)
	mock.ExpectRollback()

	_, _, err = repo.Create(t.Context(), 7, "inventory agent", service.MachineCredentialInsert{
		LookupID: "abcdefghijklmnop", SecretHash: hash,
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead}, ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	})
	if err == nil {
		t.Fatal("expected audit failure")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestMachinePrincipalRepositoryRotateKeepsOldCredentialAndAudits(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	repo := NewMachinePrincipalRepository(db)
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	hash := sha256.Sum256([]byte("rotated credential"))

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT p.id, p.name, p.created_by_user_id, p.owner_user_id, p.owner_authorization_version, p.created_at").
		WithArgs(model.MachineScopeCatalogSync, uint64(20)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "created_by_user_id", "owner_user_id", "owner_authorization_version", "created_at", "catalog"}).
			AddRow(10, "inventory agent", 7, nil, nil, now.Add(-24*time.Hour), false))
	mock.ExpectExec("INSERT INTO machine_principal_credentials").
		WithArgs(uint64(10), "ponmlkjihgfedcba", hash[:], `["inventory:read"]`, now.Add(30*24*time.Hour), uint64(20), uint64(7), now).
		WillReturnResult(sqlmock.NewResult(21, 1))
	mock.ExpectExec("INSERT INTO audit_events").
		WithArgs(uint64(7), "machine_credential.rotated", "success", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(31, 1))
	mock.ExpectCommit()

	oldID := uint64(20)
	principal, credential, err := repo.Rotate(t.Context(), 7, oldID, service.MachineCredentialInsert{
		LookupID: "ponmlkjihgfedcba", SecretHash: hash,
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead}, ExpiresAt: now.Add(30 * 24 * time.Hour),
		CreatedAt: now, RotatedFromCredentialID: &oldID,
	})
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if principal.ID != 10 || credential.ID != 21 || credential.RotatedFromCredentialID == nil || *credential.RotatedFromCredentialID != 20 {
		t.Fatalf("rotation result = %+v / %+v", principal, credential)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestMachinePrincipalRepositoryRotateRefusesCatalogScopeClassChange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		catalog bool
		scopes  []model.MachineScope
	}{
		{"catalog to generic", true, []model.MachineScope{model.MachineScopeInventoryIngest}},
		{"generic to catalog", false, []model.MachineScope{model.MachineScopeCatalogSync}},
		{"catalog to catalog", false, []model.MachineScope{model.MachineScopeCatalogSync}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()
			repo := NewMachinePrincipalRepository(db)
			now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT p.id, p.name").
				WithArgs(model.MachineScopeCatalogSync, uint64(20)).
				WillReturnRows(sqlmock.NewRows([]string{"id", "name", "created_by_user_id", "owner_user_id", "owner_authorization_version", "created_at", "catalog"}).
					AddRow(10, "collector", 7, nil, nil, now.Add(-time.Hour), tc.catalog))
			mock.ExpectRollback()
			oldID := uint64(20)
			_, _, err = repo.Rotate(t.Context(), 7, oldID, service.MachineCredentialInsert{
				LookupID: "ponmlkjihgfedcba", Scopes: tc.scopes, ExpiresAt: now.Add(time.Hour), CreatedAt: now, RotatedFromCredentialID: &oldID,
			})
			if !errors.Is(err, service.ErrMachinePrincipalValidation) {
				t.Fatalf("rotation scope class change error = %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestMachinePrincipalRepositoryRevokeAndMarkUsedAreStateBounded(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	repo := NewMachinePrincipalRepository(db)
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE machine_principal_credentials SET revoked_at").
		WithArgs(now, uint64(20)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO audit_events").
		WithArgs(uint64(7), "machine_credential.revoked", "success", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(32, 1))
	mock.ExpectCommit()
	if err := repo.Revoke(t.Context(), 7, 20, now); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	mock.ExpectExec("UPDATE machine_principal_credentials SET last_used_at").
		WithArgs(now, uint64(21), now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := repo.MarkUsed(t.Context(), 21, now); err != nil {
		t.Fatalf("MarkUsed: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestMachinePrincipalRepositoryMarkUsedAcceptsSameTimestamp(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	repo := NewMachinePrincipalRepository(db)
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)

	mock.ExpectExec("UPDATE machine_principal_credentials SET last_used_at").
		WithArgs(now, uint64(21), now).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT EXISTS").
		WithArgs(uint64(21), now).
		WillReturnRows(sqlmock.NewRows([]string{"active"}).AddRow(true))

	if err := repo.MarkUsed(t.Context(), 21, now); err != nil {
		t.Fatalf("MarkUsed at unchanged timestamp: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestMachinePrincipalRepositoryFindCredentialReturnsHashAndMetadata(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	repo := NewMachinePrincipalRepository(db)
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	hash := sha256.Sum256([]byte("credential"))
	mock.ExpectQuery("SELECT p.id, p.name, p.created_by_user_id, p.created_at,").
		WithArgs("abcdefghijklmnop").
		WillReturnRows(sqlmock.NewRows([]string{
			"principal_id", "principal_name", "created_by_user_id", "principal_created_at",
			"owner_user_id", "owner_authorization_version", "owner_active", "owner_authorization_version_now",
			"credential_id", "machine_principal_id", "lookup_id", "scopes", "expires_at",
			"last_used_at", "revoked_at", "rotated_from_credential_id", "credential_created_at", "secret_hash",
		}).AddRow(10, "inventory agent", 7, now.Add(-time.Hour), nil, nil, nil, nil, 20, 10, "abcdefghijklmnop", `["inventory:read"]`, now.Add(time.Hour), nil, nil, nil, now, hash[:]))

	auth, err := repo.FindCredential(t.Context(), "abcdefghijklmnop")
	if err != nil {
		t.Fatalf("FindCredential: %v", err)
	}
	if auth.Principal.ID != 10 || auth.Credential.ID != 20 || auth.SecretHash != hash || len(auth.Credential.Scopes) != 1 {
		t.Fatalf("authentication record = %+v", auth)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

type auditJSONWithout string

func (forbidden auditJSONWithout) Match(value driver.Value) bool {
	var raw []byte
	switch value := value.(type) {
	case string:
		raw = []byte(value)
	case []byte:
		raw = value
	default:
		return false
	}
	return json.Valid(raw) && !strings.Contains(string(raw), string(forbidden))
}

func TestMachinePrincipalRepositoryCreateOwnedPersistsOwnerAndRevokeOwnedGuardsIt(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	repo := NewMachinePrincipalRepository(db)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	hash := sha256.Sum256([]byte("chmp_abcdefghijklmnop.personal-secret"))

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT authorization_version FROM users WHERE id = \? AND is_active = 1`).
		WithArgs(uint64(41)).
		WillReturnRows(sqlmock.NewRows([]string{"authorization_version"}).AddRow(uint64(3)))
	// The owner rides as a plain value, never as a *uint64 the driver cannot encode.
	mock.ExpectExec("INSERT INTO machine_principals").
		WithArgs("my laptop agent", uint64(41), uint64(41), uint64(3), now).
		WillReturnResult(sqlmock.NewResult(30, 1))
	mock.ExpectExec("INSERT INTO machine_principal_credentials").
		WithArgs(uint64(30), "abcdefghijklmnop", hash[:], `["governed-select"]`, now.Add(30*24*time.Hour), nil, uint64(41), now).
		WillReturnResult(sqlmock.NewResult(40, 1))
	mock.ExpectExec("INSERT INTO audit_events").
		WithArgs(uint64(41), "machine_principal.created", "success", auditJSONWithout("personal-secret")).
		WillReturnResult(sqlmock.NewResult(50, 1))
	mock.ExpectCommit()

	principal, credential, err := repo.CreateOwned(t.Context(), 41, "my laptop agent", service.MachineCredentialInsert{
		LookupID: "abcdefghijklmnop", SecretHash: hash,
		Scopes: []model.MachineScope{model.MachineScopeGovernedSelect}, ExpiresAt: now.Add(30 * 24 * time.Hour), CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateOwned: %v", err)
	}
	if principal.OwnerUserID == nil || *principal.OwnerUserID != 41 || credential.ID != 40 {
		t.Fatalf("owned principal/credential = %+v / %+v", principal, credential)
	}

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT p.id FROM machine_principal_credentials").
		WithArgs(uint64(40), uint64(41)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(30))
	mock.ExpectExec("UPDATE machine_principal_credentials SET revoked_at").
		WithArgs(now, uint64(40)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO audit_events").
		WithArgs(uint64(41), "machine_credential.revoked", "success", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(51, 1))
	mock.ExpectCommit()
	if err := repo.RevokeOwned(t.Context(), 41, 40, now); err != nil {
		t.Fatalf("RevokeOwned: %v", err)
	}

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT p.id FROM machine_principal_credentials").
		WithArgs(uint64(40), uint64(99)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectRollback()
	if err := repo.RevokeOwned(t.Context(), 99, 40, now); err != sql.ErrNoRows {
		t.Fatalf("foreign RevokeOwned err = %v, want sql.ErrNoRows", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestMachinePrincipalRepositoryReadsOwnerLifecycleForAuthentication(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	hash := sha256.Sum256([]byte("personal credential"))
	mock.ExpectQuery("SELECT p.id, p.name, p.created_by_user_id, p.created_at,").
		WithArgs("abcdefghijklmnop").
		WillReturnRows(sqlmock.NewRows([]string{
			"principal_id", "principal_name", "created_by_user_id", "principal_created_at",
			"owner_user_id", "owner_authorization_version", "owner_active", "owner_authorization_version_now",
			"credential_id", "machine_principal_id", "lookup_id", "scopes", "expires_at",
			"last_used_at", "revoked_at", "rotated_from_credential_id", "credential_created_at", "secret_hash",
		}).AddRow(10, "my laptop agent", 41, now.Add(-time.Hour), 41, 2, false, 3, 20, 10, "abcdefghijklmnop", `["governed-select"]`, now.Add(time.Hour), nil, nil, nil, now, hash[:]))

	auth, err := NewMachinePrincipalRepository(db).FindCredential(t.Context(), "abcdefghijklmnop")
	if err != nil {
		t.Fatalf("FindCredential: %v", err)
	}
	if auth.Principal.OwnerUserID == nil || *auth.Principal.OwnerUserID != 41 {
		t.Fatalf("owner = %#v", auth.Principal.OwnerUserID)
	}
	if auth.Principal.OwnerAuthorizationVersion == nil || *auth.Principal.OwnerAuthorizationVersion != 2 {
		t.Fatalf("captured owner version = %#v", auth.Principal.OwnerAuthorizationVersion)
	}
	// Both facts stay separate so the service can refuse a stale or inactive owner.
	if auth.OwnerActive || auth.OwnerCurrentAuthorizationVersion != 3 {
		t.Fatalf("owner lifecycle = active:%t current:%d", auth.OwnerActive, auth.OwnerCurrentAuthorizationVersion)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
