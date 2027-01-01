package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/version"
)

type fakeOnboardingSummaryStore struct {
	assets          model.OnboardingAssetSummary
	assetsErr       error
	sqlBindings     []model.OnboardingSQLTargetBinding
	sqlBindingsErr  error
	integrations    model.OnboardingIntegrationSummary
	integrationsErr error
	lastNowUTC      time.Time
}

func (f *fakeOnboardingSummaryStore) GetOnboardingAssetSummary(context.Context) (model.OnboardingAssetSummary, error) {
	if f.assetsErr != nil {
		return model.OnboardingAssetSummary{}, f.assetsErr
	}
	return f.assets, nil
}

func (f *fakeOnboardingSummaryStore) ListEnabledSQLQueryTargetBindings(context.Context) ([]model.OnboardingSQLTargetBinding, error) {
	if f.sqlBindingsErr != nil {
		return nil, f.sqlBindingsErr
	}
	return f.sqlBindings, nil
}

func (f *fakeOnboardingSummaryStore) GetOnboardingIntegrationSummary(_ context.Context, nowUTC time.Time) (model.OnboardingIntegrationSummary, error) {
	f.lastNowUTC = nowUTC
	if f.integrationsErr != nil {
		return model.OnboardingIntegrationSummary{}, f.integrationsErr
	}
	return f.integrations, nil
}

type onboardingMapResolver map[string]string

func (m onboardingMapResolver) Resolve(_ context.Context, ref string) (string, error) {
	dsn, ok := m[ref]
	if !ok || dsn == "" {
		return "", errors.New("secret not found")
	}
	return dsn, nil
}

type onboardingFixedClock struct {
	now time.Time
}

func (c onboardingFixedClock) Now() time.Time { return c.now }

func TestOnboardingSummaryService_GetSummary(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 30, 0, 0, time.FixedZone("CST", 8*3600))
	store := &fakeOnboardingSummaryStore{
		assets: model.OnboardingAssetSummary{
			TotalActiveResources: 25,
			ByOrigin: model.OnboardingAssetOriginCounts{
				Manual: 7,
				K8s:    8,
				Cloud:  4,
				Host:   3,
				Git:    2,
				Other:  1,
			},
			ActiveDatabaseInstances:  6,
			ManagedWorkbookEngines:   3,
			EnabledDiagnosticTargets: 2,
		},
		sqlBindings: []model.OnboardingSQLTargetBinding{
			{
				Target: model.QueryTarget{
					ResourceID:      101,
					EnvironmentSlug: "staging",
					EnvironmentTier: "staging",
					ConnectionContext: model.QueryTargetConnectionContext{
						Engine: "mysql",
						Host:   "mysql-01.internal",
						Port:   3306,
					},
				},
				Credential: model.QueryCredentialMetadata{
					ResourceID:        101,
					Engine:            "mysql",
					CredentialRef:     "MYSQL_01_RO",
					Enabled:           true,
					EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
				},
			},
			// PostgreSQL target with two ready databases MUST be counted once.
			{
				Target: model.QueryTarget{
					ResourceID:      102,
					EnvironmentSlug: "staging",
					EnvironmentTier: "staging",
					ConnectionContext: model.QueryTargetConnectionContext{
						Engine: "postgresql",
						Host:   "pg-01.internal",
						Port:   5432,
					},
				},
				Credential: model.QueryCredentialMetadata{
					ResourceID:        102,
					DatabaseName:      "app_a",
					DefaultSchema:     "public",
					Engine:            "postgresql",
					CredentialRef:     "PG_01_A_RO",
					Enabled:           true,
					EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
				},
			},
			{
				Target: model.QueryTarget{
					ResourceID:      102,
					EnvironmentSlug: "staging",
					EnvironmentTier: "staging",
					ConnectionContext: model.QueryTargetConnectionContext{
						Engine: "postgresql",
						Host:   "pg-01.internal",
						Port:   5432,
					},
				},
				Credential: model.QueryCredentialMetadata{
					ResourceID:        102,
					DatabaseName:      "app_b",
					DefaultSchema:     "public",
					Engine:            "postgresql",
					CredentialRef:     "PG_01_B_RO",
					Enabled:           true,
					EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
				},
			},
			// Unprovisioned metadata row (secret missing) MUST NOT be counted.
			{
				Target: model.QueryTarget{
					ResourceID:      103,
					EnvironmentSlug: "staging",
					EnvironmentTier: "staging",
					ConnectionContext: model.QueryTargetConnectionContext{
						Engine: "mysql",
						Host:   "mysql-02.internal",
						Port:   3306,
					},
				},
				Credential: model.QueryCredentialMetadata{
					ResourceID:        103,
					Engine:            "mysql",
					CredentialRef:     "MYSQL_02_MISSING_SECRET",
					Enabled:           true,
					EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
				},
			},
			// File-backed Redis row MUST NOT be counted even if secret resolves.
			{
				Target: model.QueryTarget{
					ResourceID:      104,
					EnvironmentSlug: "staging",
					EnvironmentTier: "staging",
					ConnectionContext: model.QueryTargetConnectionContext{
						Engine: "redis",
						Host:   "redis-01.internal",
						Port:   6379,
					},
				},
				Credential: model.QueryCredentialMetadata{
					ResourceID:        104,
					Engine:            "redis",
					CredentialRef:     "REDIS_01_RO",
					Enabled:           true,
					EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
				},
			},
			// Policy-blocked production target with non_prod_only MUST NOT be counted.
			{
				Target: model.QueryTarget{
					ResourceID:      105,
					EnvironmentSlug: "prod",
					EnvironmentTier: "production",
					ConnectionContext: model.QueryTargetConnectionContext{
						Engine: "mysql",
						Host:   "mysql-prod.internal",
						Port:   3306,
					},
				},
				Credential: model.QueryCredentialMetadata{
					ResourceID:        105,
					Engine:            "mysql",
					CredentialRef:     "MYSQL_PROD_RO",
					Enabled:           true,
					EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
				},
			},
			// Host/port binding mismatch MUST NOT be counted.
			{
				Target: model.QueryTarget{
					ResourceID:      106,
					EnvironmentSlug: "staging",
					EnvironmentTier: "staging",
					ConnectionContext: model.QueryTargetConnectionContext{
						Engine: "tidb",
						Host:   "tidb-01.internal",
						Port:   4000,
					},
				},
				Credential: model.QueryCredentialMetadata{
					ResourceID:        106,
					Engine:            "tidb",
					CredentialRef:     "TIDB_MISMATCH_RO",
					Enabled:           true,
					EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
				},
			},
		},
		integrations: model.OnboardingIntegrationSummary{
			ActiveAlertIntegrations: 2,
			ActiveIMCallbacks:       1,
			ActiveWebhooks:          3,
			ActiveDDLRunners:        1,
			ActiveMachinePrincipals: 4,
			ActiveSchedules:         5,
		},
	}

	resolver := onboardingMapResolver{
		"MYSQL_01_RO":      "ch_ro:pw@tcp(mysql-01.internal:3306)/shop",
		"PG_01_A_RO":       "postgres://ch_ro:pw@pg-01.internal:5432/app_a?sslmode=disable",
		"PG_01_B_RO":       "postgres://ch_ro:pw@pg-01.internal:5432/app_b?sslmode=disable",
		"REDIS_01_RO":      "rediss://ch_ro:pw@redis-01.internal:6379/0",
		"MYSQL_PROD_RO":    "ch_ro:pw@tcp(mysql-prod.internal:3306)/prod",
		"TIDB_MISMATCH_RO": "ch_ro:pw@tcp(wrong-host.internal:4000)/ledger",
	}

	svc := NewOnboardingSummaryService(store, OnboardingSummaryConfig{
		ServerVersion:   version.Tag(),
		EnvironmentMode: model.EnvironmentModeNonProduction,
		RuntimeFlags: model.OnboardingRuntimeFlags{
			PGHTTPEntries:              true,
			MetricsEnabled:             true,
			DeploymentInvestigation:    true,
			BuiltinScheduler:           true,
			PersonalQueryTokens:        true,
			CatalogCollectorConfigured: true,
			OIDCConfigured:             true,
		},
	}, onboardingFixedClock{now: now}).WithCredentialResolver(resolver)

	got, err := svc.GetSummary(context.Background())
	if err != nil {
		t.Fatalf("GetSummary: %v", err)
	}
	if got.ServerVersion != version.Tag() {
		t.Fatalf("ServerVersion = %q, want %q", got.ServerVersion, version.Tag())
	}
	if got.EnvironmentMode != model.EnvironmentModeNonProduction {
		t.Fatalf("EnvironmentMode = %q, want nonproduction", got.EnvironmentMode)
	}
	if !got.RuntimeFlags.PGHTTPEntries || !got.RuntimeFlags.MetricsEnabled ||
		!got.RuntimeFlags.DeploymentInvestigation || !got.RuntimeFlags.BuiltinScheduler ||
		!got.RuntimeFlags.PersonalQueryTokens || !got.RuntimeFlags.CatalogCollectorConfigured ||
		!got.RuntimeFlags.OIDCConfigured {
		t.Fatalf("unexpected RuntimeFlags: %+v", got.RuntimeFlags)
	}
	wantAssets := store.assets
	wantAssets.ReadySQLQueryTargets = 2 // resource 101 (mysql) + resource 102 (postgresql deduped across 2 DBs)
	if got.Assets != wantAssets {
		t.Fatalf("Assets = %+v, want %+v", got.Assets, wantAssets)
	}
	if got.Integrations != store.integrations {
		t.Fatalf("Integrations = %+v, want %+v", got.Integrations, store.integrations)
	}
	if store.lastNowUTC.Location() != time.UTC || !store.lastNowUTC.Equal(now.UTC()) {
		t.Fatalf("clock passed to store = %v (%s), want UTC %v", store.lastNowUTC, store.lastNowUTC.Location(), now.UTC())
	}

	// When PGHTTPEntries is false, PostgreSQL bindings MUST be excluded from readySqlQueryTargets.
	svcNoPG := NewOnboardingSummaryService(store, OnboardingSummaryConfig{
		ServerVersion:   version.Tag(),
		EnvironmentMode: model.EnvironmentModeProduction,
		RuntimeFlags: model.OnboardingRuntimeFlags{
			PGHTTPEntries: false,
		},
	}, onboardingFixedClock{now: now}).WithCredentialResolver(resolver)
	gotNoPG, err := svcNoPG.GetSummary(context.Background())
	if err != nil {
		t.Fatalf("GetSummary (PG off): %v", err)
	}
	if gotNoPG.Assets.ReadySQLQueryTargets != 1 {
		t.Fatalf("ReadySQLQueryTargets with PGHTTPEntries=false = %d, want 1", gotNoPG.Assets.ReadySQLQueryTargets)
	}

	// Without a credential resolver wired, readySqlQueryTargets fails closed to 0.
	svcNoResolver := NewOnboardingSummaryService(store, OnboardingSummaryConfig{
		RuntimeFlags: model.OnboardingRuntimeFlags{PGHTTPEntries: true},
	}, onboardingFixedClock{now: now})
	gotNoResolver, err := svcNoResolver.GetSummary(context.Background())
	if err != nil {
		t.Fatalf("GetSummary (nil resolver): %v", err)
	}
	if gotNoResolver.Assets.ReadySQLQueryTargets != 0 {
		t.Fatalf("ReadySQLQueryTargets without resolver = %d, want 0", gotNoResolver.Assets.ReadySQLQueryTargets)
	}
}

func TestOnboardingSummaryService_NormalizesDefaultsAndErrors(t *testing.T) {
	store := &fakeOnboardingSummaryStore{}

	for _, tc := range []struct {
		name        string
		rawVer      string
		rawEnv      string
		wantVer     string
		wantEnvMode string
	}{
		{"empty defaults", "", "", DefaultOnboardingServerVersion, model.EnvironmentModeProduction},
		{"dev build falls back to release version", "dev", "production", DefaultOnboardingServerVersion, model.EnvironmentModeProduction},
		{"unknown environment fails closed to production", version.Tag() + "-rc1", "staging", version.Tag() + "-rc1", model.EnvironmentModeProduction},
		{"explicit nonproduction preserved", version.Tag(), "nonproduction", version.Tag(), model.EnvironmentModeNonProduction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewOnboardingSummaryService(store, OnboardingSummaryConfig{
				ServerVersion:   tc.rawVer,
				EnvironmentMode: tc.rawEnv,
			}, nil)
			got, err := svc.GetSummary(context.Background())
			if err != nil {
				t.Fatalf("GetSummary: %v", err)
			}
			if got.ServerVersion != tc.wantVer || got.EnvironmentMode != tc.wantEnvMode {
				t.Fatalf("got (%q, %q), want (%q, %q)", got.ServerVersion, got.EnvironmentMode, tc.wantVer, tc.wantEnvMode)
			}
		})
	}

	t.Run("asset store error propagates", func(t *testing.T) {
		wantErr := errors.New("asset query failed")
		svc := NewOnboardingSummaryService(&fakeOnboardingSummaryStore{assetsErr: wantErr}, OnboardingSummaryConfig{}, nil)
		if _, err := svc.GetSummary(context.Background()); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("sql binding store error propagates", func(t *testing.T) {
		wantErr := errors.New("binding query failed")
		svc := NewOnboardingSummaryService(&fakeOnboardingSummaryStore{sqlBindingsErr: wantErr}, OnboardingSummaryConfig{}, nil).
			WithCredentialResolver(onboardingMapResolver{})
		if _, err := svc.GetSummary(context.Background()); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("integration store error propagates", func(t *testing.T) {
		wantErr := errors.New("integration query failed")
		svc := NewOnboardingSummaryService(&fakeOnboardingSummaryStore{integrationsErr: wantErr}, OnboardingSummaryConfig{}, nil)
		if _, err := svc.GetSummary(context.Background()); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("nil store fails closed", func(t *testing.T) {
		svc := NewOnboardingSummaryService(nil, OnboardingSummaryConfig{}, nil)
		if _, err := svc.GetSummary(context.Background()); err == nil {
			t.Fatal("expected error when store is nil")
		}
	})
}
