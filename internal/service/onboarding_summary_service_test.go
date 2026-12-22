package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeOnboardingSummaryStore struct {
	assets          model.OnboardingAssetSummary
	assetsErr       error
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

func (f *fakeOnboardingSummaryStore) GetOnboardingIntegrationSummary(_ context.Context, nowUTC time.Time) (model.OnboardingIntegrationSummary, error) {
	f.lastNowUTC = nowUTC
	if f.integrationsErr != nil {
		return model.OnboardingIntegrationSummary{}, f.integrationsErr
	}
	return f.integrations, nil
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
			ReadySQLQueryTargets:     3,
			ManagedWorkbookEngines:   3,
			EnabledDiagnosticTargets: 2,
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

	svc := NewOnboardingSummaryService(store, OnboardingSummaryConfig{
		ServerVersion:   "v1.20.0",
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
	}, onboardingFixedClock{now: now})

	got, err := svc.GetSummary(context.Background())
	if err != nil {
		t.Fatalf("GetSummary: %v", err)
	}
	if got.ServerVersion != "v1.20.0" {
		t.Fatalf("ServerVersion = %q, want v1.20.0", got.ServerVersion)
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
	if got.Assets != store.assets {
		t.Fatalf("Assets = %+v, want %+v", got.Assets, store.assets)
	}
	if got.Integrations != store.integrations {
		t.Fatalf("Integrations = %+v, want %+v", got.Integrations, store.integrations)
	}
	if store.lastNowUTC.Location() != time.UTC || !store.lastNowUTC.Equal(now.UTC()) {
		t.Fatalf("clock passed to store = %v (%s), want UTC %v", store.lastNowUTC, store.lastNowUTC.Location(), now.UTC())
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
		{"unknown environment fails closed to production", "v1.20.0-rc1", "staging", "v1.20.0-rc1", model.EnvironmentModeProduction},
		{"explicit nonproduction preserved", "v1.20.0", "nonproduction", "v1.20.0", model.EnvironmentModeNonProduction},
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
