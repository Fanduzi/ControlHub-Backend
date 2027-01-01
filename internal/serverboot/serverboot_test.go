package serverboot

import (
	"bytes"
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/pgsql"
)

func TestBuild_DefaultClosedProductionGates(t *testing.T) {
	deps, parts := Build(nil, config.Config{
		JWTSecret: "test-signing-secret-must-be-at-least-32-bytes",
	})
	defer parts.Close()

	if deps.ResourceService == nil || deps.AuthService == nil || deps.QueryExecutionService == nil || deps.QueryDisclosureService == nil || deps.QueryAccessRequestService == nil {
		t.Fatal("expected core production services to be wired")
	}
	if deps.PresenceService == nil || deps.AIProxyService == nil || parts.AIProxyService == nil {
		t.Fatal("expected v1.13.0 PresenceService and AIProxyService to be wired")
	}
	if parts.QueryExecutionService == nil || parts.QueryTargetService == nil || parts.MachinePrincipals == nil {
		t.Fatal("expected Parts concrete services to be populated")
	}
	if deps.DeploymentService != nil {
		t.Fatal("expected DeploymentService nil when DeploymentInvestigation is false")
	}
	if deps.GitServiceCatalogService != nil {
		t.Fatal("expected GitServiceCatalogService nil when CatalogCollectorID is 0")
	}
	if deps.WorkbookEngineConfigService == nil {
		t.Fatal("expected WorkbookEngineConfigService wired for DB-managed workbook configs")
	}
	if deps.OnboardingSummaryService == nil {
		t.Fatal("expected OnboardingSummaryService wired for admin onboarding hub")
	}
	if deps.CHPreview == nil || deps.RedisWorksheet == nil || deps.MongoWorksheet == nil {
		t.Fatal("expected workbook engines wired with DB-managed store even when file paths are empty")
	}
	if deps.CHPreview.Diagnostics().Mode != "disabled" || deps.RedisWorksheet.Diagnostics().Mode != "disabled" || deps.MongoWorksheet.Diagnostics().Mode != "disabled" {
		t.Fatal("expected workbook engines to report disabled mode when neither file paths nor DB configs are present")
	}
	if pgsql.IsInitialized() {
		t.Fatal("default-closed Build must not eagerly compile the PostgreSQL WASM parser when PGHTTPEntries is false")
	}
}

func TestBuild_NonProductionOptionalGatesEnabled(t *testing.T) {
	deps, parts := Build(nil, config.Config{
		JWTSecret:               "test-signing-secret-must-be-at-least-32-bytes",
		PGHTTPEntries:           true,
		PGLockEvidence:          true,
		DeploymentInvestigation: true,
		PersonalQueryTokens:     true,
		CatalogCollectorID:      42,
	})
	defer parts.Close()

	if deps.DeploymentService == nil {
		t.Fatal("expected DeploymentService wired when DeploymentInvestigation is true")
	}
	if deps.GitServiceCatalogService == nil {
		t.Fatal("expected GitServiceCatalogService wired when CatalogCollectorID is set")
	}
	if !pgsql.IsInitialized() {
		t.Fatal("expected Build to prewarm PostgreSQL WASM parser when PGHTTPEntries is true")
	}
}

func TestBuildVaultKeyring_SelectionModes(t *testing.T) {
	ctx := context.Background()

	t.Run("nil when both key and jwt secret empty", func(t *testing.T) {
		if kr := buildVaultKeyring(config.Config{}); kr != nil {
			kr.Close()
			t.Fatal("expected nil keyring when both CredentialEncryptionKey and JWTSecret are empty")
		}
	})

	t.Run("local primary and legacy keys", func(t *testing.T) {
		primaryKey := bytes.Repeat([]byte{0x11}, credvault.KeySizeBytes)
		legacyKey := bytes.Repeat([]byte{0x22}, credvault.KeySizeBytes)

		kr := buildVaultKeyring(config.Config{
			CredentialEncryptionKey:   primaryKey,
			CredentialEncryptionKeyID: "k-primary",
			CredentialEncryptionLegacyKeys: map[string][]byte{
				"k-legacy": legacyKey,
			},
		})
		if kr == nil {
			t.Fatal("expected non-nil keyring for explicit local key")
		}
		defer kr.Close()

		if kr.IsDerivedFallback() {
			t.Fatal("expected explicit local key not to report derived fallback")
		}
		if got := kr.PrimaryKeyID(); got != "k-primary" {
			t.Fatalf("PrimaryKeyID() = %q, want %q", got, "k-primary")
		}
		if got := kr.LocalLegacyKeyCount(); got != 1 {
			t.Fatalf("LocalLegacyKeyCount() = %d, want 1", got)
		}

		ct, keyID, err := kr.EncryptContext(ctx, "target:primary", "mysql-secret-dsn")
		if err != nil {
			t.Fatalf("EncryptContext failed: %v", err)
		}
		if keyID != "k-primary" {
			t.Fatalf("EncryptContext keyID = %q, want %q", keyID, "k-primary")
		}
		got, err := kr.DecryptContext(ctx, "target:primary", ct)
		if err != nil {
			t.Fatalf("DecryptContext failed: %v", err)
		}
		if got != "mysql-secret-dsn" {
			t.Fatalf("DecryptContext = %q, want %q", got, "mysql-secret-dsn")
		}

		legacyOnly, err := credvault.NewKeyring("k-legacy", legacyKey, nil)
		if err != nil {
			t.Fatalf("NewKeyring legacy: %v", err)
		}
		defer legacyOnly.Close()
		legacyCT, _, err := legacyOnly.EncryptContext(ctx, "target:legacy", "legacy-secret-dsn")
		if err != nil {
			t.Fatalf("legacy EncryptContext failed: %v", err)
		}
		gotLegacy, err := kr.DecryptContext(ctx, "target:legacy", legacyCT)
		if err != nil {
			t.Fatalf("DecryptContext for legacy ciphertext failed: %v", err)
		}
		if gotLegacy != "legacy-secret-dsn" {
			t.Fatalf("DecryptContext legacy = %q, want %q", gotLegacy, "legacy-secret-dsn")
		}
		if !kr.NeedsRewrap(legacyCT) {
			t.Fatal("expected legacy ciphertext to require rewrap under primary key")
		}
	})

	t.Run("jwt secret derived fallback", func(t *testing.T) {
		kr := buildVaultKeyring(config.Config{
			JWTSecret: "test-signing-secret-must-be-at-least-32-bytes",
		})
		if kr == nil {
			t.Fatal("expected non-nil derived keyring when JWTSecret is set")
		}
		defer kr.Close()

		if !kr.IsDerivedFallback() {
			t.Fatal("expected JWT-only keyring to report derived fallback")
		}
		if got := kr.PrimaryKeyID(); got != credvault.DerivedKeyID {
			t.Fatalf("PrimaryKeyID() = %q, want %q", got, credvault.DerivedKeyID)
		}

		ct, keyID, err := kr.EncryptContext(ctx, "target:fallback", "fallback-secret-dsn")
		if err != nil {
			t.Fatalf("EncryptContext failed: %v", err)
		}
		if keyID != credvault.DerivedKeyID {
			t.Fatalf("EncryptContext keyID = %q, want %q", keyID, credvault.DerivedKeyID)
		}
		got, err := kr.DecryptContext(ctx, "target:fallback", ct)
		if err != nil {
			t.Fatalf("DecryptContext failed: %v", err)
		}
		if got != "fallback-secret-dsn" {
			t.Fatalf("DecryptContext = %q, want %q", got, "fallback-secret-dsn")
		}
	})
}

func TestBuild_SQLSubsystemsAndOpsWiringWithStubDB(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	deps, parts := Build(db, config.Config{
		JWTSecret:                 "test-signing-secret-must-be-at-least-32-bytes",
		CredentialEncryptionKey:   bytes.Repeat([]byte{0x33}, credvault.KeySizeBytes),
		CredentialEncryptionKeyID: credvault.DefaultPrimaryKeyID,
		MetricsEnabled:            true,
		PGHTTPEntries:             false,
		Scheduler:                 config.SchedulerConfig{Enabled: false},
		SQLExec:                   config.SQLExecConfig{WorkerEnabled: false},
	})

	// Ensure cleanup runs even if an assertion below fails.
	closed := false
	defer func() {
		if !closed {
			parts.Close()
		}
	}()

	nonNilChecks := []struct {
		name string
		val  any
	}{
		{"deps.IncidentForensicsService", deps.IncidentForensicsService},
		{"parts.IncidentForensicsService", parts.IncidentForensicsService},
		{"deps.ChangePreflightService", deps.ChangePreflightService},
		{"deps.ApprovalWorkflowService", deps.ApprovalWorkflowService},
		{"deps.DBDiagnosticsService", deps.DBDiagnosticsService},
		{"parts.DBDiagnosticsService", parts.DBDiagnosticsService},
		{"deps.DBMaintenanceService", deps.DBMaintenanceService},
		{"parts.DBMaintenanceService", parts.DBMaintenanceService},
		{"deps.SQLExecPlanService", deps.SQLExecPlanService},
		{"deps.SQLExecService", deps.SQLExecService},
		{"parts.SQLExecService", parts.SQLExecService},
		{"deps.DBDDLRunnerService", deps.DBDDLRunnerService},
		{"parts.DBDDLRunnerService", parts.DBDDLRunnerService},
		{"deps.DataExportService", deps.DataExportService},
		{"parts.DataExportWorker", parts.DataExportWorker},
		{"deps.SQLAuditRuleService", deps.SQLAuditRuleService},
		{"deps.DataDictionaryService", deps.DataDictionaryService},
		{"deps.SchemaDiffService", deps.SchemaDiffService},
		{"deps.MetricsRegistry", deps.MetricsRegistry},
		{"deps.ReadinessChecker", deps.ReadinessChecker},
		{"parts.ScheduledChangeExecWorker", parts.ScheduledChangeExecWorker},
		{"deps.AIProxyService", deps.AIProxyService},
		{"parts.AIProxyService", parts.AIProxyService},
		{"parts.VaultKeyring", parts.VaultKeyring},
	}
	for _, tc := range nonNilChecks {
		if isNilValue(tc.val) {
			t.Fatalf("expected %s to be non-nil when stub DB and keyring are configured", tc.name)
		}
	}

	if parts.SQLExecWorker != nil {
		t.Fatal("expected parts.SQLExecWorker nil when SQLExec.WorkerEnabled is false")
	}
	if parts.BuiltinScheduler != nil {
		t.Fatal("expected parts.BuiltinScheduler nil when Scheduler.Enabled is false")
	}

	// Verify shutdown is panic-free, idempotent, and completes promptly under -race.
	done := make(chan struct{})
	go func() {
		parts.Close()
		parts.Close()
		close(done)
	}()
	select {
	case <-done:
		closed = true
	case <-time.After(5 * time.Second):
		t.Fatal("parts.Close() did not complete within 5s")
	}
}

func TestPartsClose_ZeroValueSafe(t *testing.T) {
	(Parts{}).Close()
}

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Func, reflect.Map, reflect.Slice, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}
