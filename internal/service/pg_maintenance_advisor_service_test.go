package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fakePGAdvisorCollector struct {
	mu         sync.Mutex
	calls      int
	lastDSN    string
	lastPin    dbdiag.TargetPin
	lastPolicy dbdiag.DSNPolicy
	res        dbdiag.PGMaintenanceAdvisorResult
	err        error
}

func (f *fakePGAdvisorCollector) CollectPGMaintenanceAdvisor(
	_ context.Context,
	rawDSN string,
	policy dbdiag.DSNPolicy,
	pin dbdiag.TargetPin,
) (dbdiag.PGMaintenanceAdvisorResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastDSN = rawDSN
	f.lastPin = pin
	f.lastPolicy = policy
	if f.err != nil {
		return dbdiag.PGMaintenanceAdvisorResult{}, f.err
	}
	return f.res, nil
}

func newTestPGAdvisorService(t *testing.T, engine, tier string) (*DBDiagnosticsService, *fakeDBDiagRepo, *fakePGAdvisorCollector) {
	t.Helper()
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	kr, err := credvault.NewDerivedKeyring("pg-advisor-test-secret", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring: %v", err)
	}
	repo := newFakeDBDiagRepo()
	col := &fakePGAdvisorCollector{}

	secretRef := "abcdef0123456789abcdef0123456789"
	dsn := "postgres://diag_ro:pw@10.0.0.20:5432/orders_pg?sslmode=disable"
	port := 5432
	if engine == model.DBDiagEngineMySQL {
		dsn = "diag_ro:pw@tcp(10.0.0.20:3306)/orders?tls=false"
		port = 3306
	}
	ct, keyID, err := kr.EncryptContext(context.Background(), DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, secretRef), dsn)
	if err != nil {
		t.Fatalf("EncryptContext: %v", err)
	}
	repo.creds[1] = model.DBDiagCredentialRecord{
		DBDiagCredential: model.DBDiagCredential{
			ID:             1,
			Name:           "pg-ro",
			Engine:         engine,
			CredentialKind: model.DBDiagCredKindDiagnosticRO,
			KeyID:          keyID,
			Version:        1,
		},
		SecretRef:     secretRef,
		DSNCiphertext: ct,
	}
	repo.resources[101] = DBDiagLiveResourceInfo{
		ResourceID:      101,
		ResourceName:    "orders_pg",
		ResourceType:    "database_instance",
		EnvironmentID:   1,
		EnvironmentName: tier,
		EnvironmentSlug: tier,
		EnvironmentTier: tier,
		ProfileEngine:   engine,
		ProfileHost:     "10.0.0.20",
		ProfilePort:     port,
	}
	repo.targets[1] = model.DBDiagTarget{
		ID:               1,
		ResourceID:       101,
		TargetGeneration: 1,
		Engine:           engine,
		BoundHost:        "10.0.0.20",
		BoundPort:        port,
		DiagCredentialID: 1,
		Enabled:          true,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	svc := NewDBDiagnosticsService(repo, kr, &fakeDBDiagCollector{}, config.DBDiagnosticsConfig{
		AllowPrivate:  true,
		AllowLoopback: true,
	}, fixedClock{now: now}).
		WithPGMaintenanceAdvisorCollector(col)
	return svc, repo, col
}

func TestGetPGMaintenanceAdvisor_SuccessAndScopedRedaction(t *testing.T) {
	svc, _, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "staging")
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	ts := now.Add(-30 * time.Minute)
	col.res = dbdiag.PGMaintenanceAdvisorResult{
		CollectedAt: now,
		Tables: []dbdiag.RawPGTableMaintenance{
			{
				SchemaName:       "public",
				TableName:        "orders",
				LiveTuples:       25000,
				DeadTuples:       15000,
				TableSizeBytes:   16777216,
				SeqScan:          12,
				IdxScan:          800,
				LastAutovacuumAt: &ts,
				LastAnalyzeAt:    &ts,
			},
			{
				SchemaName:     "public",
				TableName:      "events",
				LiveTuples:     40000,
				DeadTuples:     0,
				TableSizeBytes: 8388608,
				SeqScan:        300,
				IdxScan:        10,
				LastVacuumAt:   &ts,
				LastAnalyzeAt:  &ts,
			},
		},
		UnusedIndexes: []dbdiag.RawPGUnusedIndex{
			{
				SchemaName:     "public",
				TableName:      "orders",
				IndexName:      "idx_orders_legacy",
				IndexSizeBytes: 52428800,
				IdxScan:        0,
			},
		},
	}

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	resp, err := svc.GetPGMaintenanceAdvisor(context.Background(), admin, 101)
	if err != nil {
		t.Fatalf("GetPGMaintenanceAdvisor(admin): %v", err)
	}
	if resp.DetailRedactedByScope {
		t.Fatal("admin response must not be scope-redacted")
	}
	if resp.DatabaseID != 101 || resp.DatabaseName != "orders_pg" || resp.Engine != model.DBDiagEnginePostgreSQL {
		t.Fatalf("unexpected header: %+v", resp)
	}
	if resp.Summary.TablesAnalyzed != 2 || resp.Summary.BloatCriticalCount != 1 || resp.Summary.BloatWarningCount != 0 ||
		resp.Summary.UnusedIndexCount != 1 || resp.Summary.UnusedIndexReclaimableBytes != 52428800 || resp.Summary.SeqScanHotspotCount != 1 {
		t.Fatalf("unexpected summary: %+v", resp.Summary)
	}
	if len(resp.Tables) != 2 || resp.Tables[0].SuggestedSQL != `VACUUM (ANALYZE) "public"."orders";` {
		t.Fatalf("unexpected tables: %+v", resp.Tables)
	}
	if len(resp.UnusedIndexes) != 1 || resp.UnusedIndexes[0].SuggestedSQL != `DROP INDEX CONCURRENTLY IF EXISTS "public"."idx_orders_legacy";` {
		t.Fatalf("unexpected unusedIndexes: %+v", resp.UnusedIndexes)
	}
	if len(resp.SeqScanHotspots) != 1 || resp.SeqScanHotspots[0].TableName != "events" {
		t.Fatalf("unexpected seqScanHotspots: %+v", resp.SeqScanHotspots)
	}
	if col.lastPin.Host != "10.0.0.20" || col.lastPin.Port != 5432 {
		t.Fatalf("unexpected pin: %+v", col.lastPin)
	}

	// Global viewer (unrestricted) receives full advisor detail.
	globalViewer := AuthenticatedUser{ID: 2, Role: "viewer", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	viewerResp, err := svc.GetPGMaintenanceAdvisor(context.Background(), globalViewer, 101)
	if err != nil {
		t.Fatalf("GetPGMaintenanceAdvisor(globalViewer): %v", err)
	}
	if viewerResp.DetailRedactedByScope || len(viewerResp.Tables) != 2 {
		t.Fatalf("global viewer should receive full tables, got %+v", viewerResp)
	}

	// Scoped non-admin caller gets aggregate summary counts with instance-wide detail arrays redacted.
	scopedViewer := AuthenticatedUser{ID: 7, Role: "viewer", AccessMode: model.AccessModeScoped, AccessScope: model.AccessScope{Unrestricted: false}}
	scopedResp, err := svc.GetPGMaintenanceAdvisor(context.Background(), scopedViewer, 101)
	if err != nil {
		t.Fatalf("GetPGMaintenanceAdvisor(scopedViewer): %v", err)
	}
	if !scopedResp.DetailRedactedByScope {
		t.Fatal("scoped viewer must have DetailRedactedByScope=true")
	}
	if scopedResp.Summary.BloatCriticalCount != 1 || scopedResp.Summary.UnusedIndexCount != 1 || scopedResp.Summary.SeqScanHotspotCount != 1 {
		t.Fatalf("scoped summary counts must remain intact, got %+v", scopedResp.Summary)
	}
	if scopedResp.Tables == nil || len(scopedResp.Tables) != 0 ||
		scopedResp.UnusedIndexes == nil || len(scopedResp.UnusedIndexes) != 0 ||
		scopedResp.SeqScanHotspots == nil || len(scopedResp.SeqScanHotspots) != 0 {
		t.Fatalf("scoped detail slices must be empty non-nil arrays: %+v", scopedResp)
	}
}

func TestGetPGMaintenanceAdvisor_ValidationErrorsAndSecurityGates(t *testing.T) {
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	t.Run("zero database id returns validation_failed", func(t *testing.T) {
		svc, _, _ := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "staging")
		_, err := svc.GetPGMaintenanceAdvisor(context.Background(), admin, 0)
		if !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("err = %v, want ErrValidationFailed", err)
		}
	})

	t.Run("non-postgresql target returns validation_failed without touching collector", func(t *testing.T) {
		svc, _, col := newTestPGAdvisorService(t, model.DBDiagEngineMySQL, "staging")
		_, err := svc.GetPGMaintenanceAdvisor(context.Background(), admin, 101)
		if !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("err = %v, want ErrValidationFailed", err)
		}
		if col.calls != 0 {
			t.Fatalf("collector should not be called for non-PG engine, calls=%d", col.calls)
		}
	})

	t.Run("unconfigured target returns ErrDBDiagTargetNotFound", func(t *testing.T) {
		svc, _, _ := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "staging")
		_, err := svc.GetPGMaintenanceAdvisor(context.Background(), admin, 999)
		if !errors.Is(err, ErrDBDiagTargetNotFound) {
			t.Fatalf("err = %v, want ErrDBDiagTargetNotFound", err)
		}
	})

	t.Run("out-of-scope target returns ErrDBDiagTargetNotFound", func(t *testing.T) {
		svc, repo, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "staging")
		repo.outScope = true
		_, err := svc.GetPGMaintenanceAdvisor(context.Background(), admin, 101)
		if !errors.Is(err, ErrDBDiagTargetNotFound) {
			t.Fatalf("err = %v, want ErrDBDiagTargetNotFound", err)
		}
		if col.calls != 0 {
			t.Fatalf("collector should not be called for out-of-scope target, calls=%d", col.calls)
		}
	})

	t.Run("production MFA required fail-closed", func(t *testing.T) {
		svc, _, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "production")
		prodCtx := WithActorMFAState(context.Background(), false, true)
		_, err := svc.GetPGMaintenanceAdvisor(prodCtx, admin, 101)
		if !errors.Is(err, ErrMFAEnrollmentRequired) {
			t.Fatalf("err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if col.calls != 0 {
			t.Fatalf("collector should not be called when prod MFA fails, calls=%d", col.calls)
		}
	})

	t.Run("endpoint drift returns ErrDBDiagTargetDrift", func(t *testing.T) {
		svc, repo, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "staging")
		live := repo.resources[101]
		live.ProfilePort = 5433
		repo.resources[101] = live
		_, err := svc.GetPGMaintenanceAdvisor(context.Background(), admin, 101)
		if !errors.Is(err, ErrDBDiagTargetDrift) {
			t.Fatalf("err = %v, want ErrDBDiagTargetDrift", err)
		}
		if col.calls != 0 {
			t.Fatalf("collector should not be called on drift, calls=%d", col.calls)
		}
	})

	t.Run("unreachable PG returns ErrDBDiagUnreachable", func(t *testing.T) {
		svc, _, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "staging")
		col.err = dbdiag.ErrTargetUnreachable
		_, err := svc.GetPGMaintenanceAdvisor(context.Background(), admin, 101)
		if !errors.Is(err, ErrDBDiagUnreachable) {
			t.Fatalf("err = %v, want ErrDBDiagUnreachable", err)
		}
	})

	t.Run("overprivileged PG credential in production returns ErrDBDiagCredentialOverprivileged", func(t *testing.T) {
		svc, _, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "production")
		svc.cfg.IsProduction = false
		col.err = dbdiag.ErrCredentialOverprivileged
		prodCtx := WithActorMFAState(context.Background(), true, true)
		_, err := svc.GetPGMaintenanceAdvisor(prodCtx, admin, 101)
		if !errors.Is(err, ErrDBDiagCredentialOverprivileged) {
			t.Fatalf("err = %v, want ErrDBDiagCredentialOverprivileged", err)
		}
		if !col.lastPolicy.IsProduction {
			t.Fatal("expected policy.IsProduction=true for production target even when cfg.IsProduction=false")
		}
	})

	t.Run("policy.IsProduction follows target tier when deployment cfg.IsProduction is false", func(t *testing.T) {
		cases := []struct {
			name           string
			cfgIsProd      bool
			tier           string
			wantPolicyProd bool
			wantTimeout    time.Duration
		}{
			{
				name:           "nonprod deployment + production tier enforces production policy",
				cfgIsProd:      false,
				tier:           "production",
				wantPolicyProd: true,
				wantTimeout:    dbDiagProdTimeout,
			},
			{
				name:           "nonprod deployment + missing tier fails closed to production policy",
				cfgIsProd:      false,
				tier:           "",
				wantPolicyProd: true,
				wantTimeout:    dbDiagProdTimeout,
			},
			{
				name:           "nonprod deployment + staging tier uses nonproduction policy",
				cfgIsProd:      false,
				tier:           "staging",
				wantPolicyProd: false,
				wantTimeout:    dbDiagNonProdTimeout,
			},
			{
				name:           "production deployment + staging tier keeps production policy",
				cfgIsProd:      true,
				tier:           "staging",
				wantPolicyProd: true,
				wantTimeout:    dbDiagProdTimeout,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				svc, _, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, tc.tier)
				svc.cfg.IsProduction = tc.cfgIsProd
				ctx := WithActorMFAState(context.Background(), true, true)
				if _, err := svc.GetPGMaintenanceAdvisor(ctx, admin, 101); err != nil {
					t.Fatalf("GetPGMaintenanceAdvisor: %v", err)
				}
				if col.calls != 1 {
					t.Fatalf("collector calls = %d, want 1", col.calls)
				}
				if col.lastPolicy.IsProduction != tc.wantPolicyProd {
					t.Fatalf("policy.IsProduction = %v, want %v", col.lastPolicy.IsProduction, tc.wantPolicyProd)
				}
				if col.lastPolicy.MaxTimeout != tc.wantTimeout {
					t.Fatalf("policy.MaxTimeout = %v, want %v", col.lastPolicy.MaxTimeout, tc.wantTimeout)
				}
			})
		}
	})

	t.Run("plaintext DSN rejected for production target when cfg.IsProduction is false", func(t *testing.T) {
		svc, _, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "production")
		svc.cfg.IsProduction = false
		col.err = dbdiag.ErrDSNTLSRequired
		prodCtx := WithActorMFAState(context.Background(), true, true)
		_, err := svc.GetPGMaintenanceAdvisor(prodCtx, admin, 101)
		if !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("err = %v, want ErrValidationFailed", err)
		}
		if !col.lastPolicy.IsProduction {
			t.Fatal("expected policy.IsProduction=true when target tier is production")
		}
	})
}
