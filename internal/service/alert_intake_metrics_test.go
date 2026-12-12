package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type stubAlertIntegrationRepo struct {
	rec *model.AlertIntegrationRecord
}

func (s stubAlertIntegrationRepo) ListAlertIntegrations(context.Context) ([]model.AlertIntegration, error) {
	return nil, nil
}
func (s stubAlertIntegrationRepo) GetAlertIntegrationByID(context.Context, uint64) (*model.AlertIntegration, error) {
	return nil, nil
}
func (s stubAlertIntegrationRepo) GetAlertIntegrationByKey(_ context.Context, key string) (*model.AlertIntegrationRecord, error) {
	if s.rec != nil && s.rec.IntegrationKey == key {
		return s.rec, nil
	}
	return nil, nil
}
func (s stubAlertIntegrationRepo) CreateAlertIntegrationWithAudit(context.Context, uint64, string, model.AlertIntegrationCreateRequest, [32]byte, string) (model.AlertIntegration, error) {
	return model.AlertIntegration{}, nil
}
func (s stubAlertIntegrationRepo) UpdateAlertIntegrationWithAudit(context.Context, uint64, uint64, model.AlertIntegrationUpdateRequest) (model.AlertIntegration, error) {
	return model.AlertIntegration{}, nil
}
func (s stubAlertIntegrationRepo) DeleteAlertIntegrationWithAudit(context.Context, uint64, uint64) error {
	return nil
}
func (s stubAlertIntegrationRepo) RotateAlertIntegrationSecretWithAudit(context.Context, uint64, uint64, [32]byte, string) (model.AlertIntegration, error) {
	return model.AlertIntegration{}, nil
}

type stubAlertIntakeMetricsRepo struct {
	outcome      IngestAlertTxOutcome
	correlateErr error
	silencesErr  error
	txErr        error
}

func (s stubAlertIntakeMetricsRepo) CorrelateAlertBatch(_ context.Context, _ model.AlertIntegrationRecord, alerts []NormalizedAlert) ([]AlertCorrelation, error) {
	if s.correlateErr != nil {
		return nil, s.correlateErr
	}
	out := make([]AlertCorrelation, len(alerts))
	for i := range out {
		out[i].EnvironmentTier = model.EnvironmentTierProduction
	}
	return out, nil
}
func (s stubAlertIntakeMetricsRepo) ListActiveSilencesAt(context.Context, time.Time) ([]model.AlertSilence, error) {
	if s.silencesErr != nil {
		return nil, s.silencesErr
	}
	return nil, nil
}
func (s stubAlertIntakeMetricsRepo) IngestAlertTx(context.Context, IngestAlertTxInput) (IngestAlertTxOutcome, error) {
	return s.outcome, s.txErr
}
func (s stubAlertIntakeMetricsRepo) ListAlertSilences(context.Context, bool, time.Time) ([]model.AlertSilence, error) {
	return nil, nil
}
func (s stubAlertIntakeMetricsRepo) CreateAlertSilenceWithAudit(context.Context, uint64, model.AlertSilenceCreateRequest, time.Time) (model.AlertSilence, error) {
	return model.AlertSilence{}, nil
}
func (s stubAlertIntakeMetricsRepo) ExpireAlertSilenceWithAudit(context.Context, uint64, uint64, time.Time) error {
	return nil
}

type failingMaintenanceReader struct{ err error }

func (f failingMaintenanceReader) ListActiveMaintenanceWindowsAt(context.Context, time.Time) ([]model.GovernanceWindow, error) {
	return nil, f.err
}

type failingPagingGate struct{ err error }

func (f failingPagingGate) Decide(context.Context, PagingDecisionInput) (PagingDecision, error) {
	return PagingDecision{}, f.err
}

func TestAlertIntakeService_MetricsOnAutoMitigatePartialResolveAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	const (
		intKey = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"
		secret = "chai_test_secret_material_0123456789abcdef"
	)
	intRepo := stubAlertIntegrationRepo{
		rec: &model.AlertIntegrationRecord{
			AlertIntegration: model.AlertIntegration{
				ID:             11,
				IntegrationKey: intKey,
				Provider:       model.AlertProviderAlertmanager,
				IsActive:       true,
				MaxPriority:    model.IncidentSeverityP1,
			},
			SecretSHA256: sha256.Sum256([]byte(secret)),
		},
	}
	intSvc := NewAlertIntegrationService(intRepo, nil, fixedClock{now: now})
	resolvedWarningPayload := []byte(`{"status":"resolved","alerts":[{"status":"resolved","labels":{"alertname":"DBDown","severity":"warning"},"annotations":{"summary":"recovered"}}]}`)
	firingPayload := []byte(`{"status":"firing","alerts":[{"status":"firing","labels":{"alertname":"DBDown","severity":"critical"},"annotations":{"summary":"down"}}]}`)

	t.Run("full auto-mitigation emits mitigated with persisted incident severity and never resolved", func(t *testing.T) {
		var intakeEvents, incidentEvents []string
		svc := NewAlertIntakeService(intSvc, stubAlertIntakeMetricsRepo{
			outcome: IngestAlertTxOutcome{
				Resolved:          true,
				IncidentUpdated:   true,
				IncidentMitigated: true,
				IncidentSeverity:  model.IncidentSeverityP1,
				IncidentKey:       "INC-20261212-0009",
			},
		}, nil, fixedClock{now: now}).
			WithAlertIntakeObserver(func(provider, result string) {
				intakeEvents = append(intakeEvents, provider+":"+result)
			}).
			WithIncidentObserver(func(severity, action string) {
				incidentEvents = append(incidentEvents, severity+":"+action)
			})

		res, err := svc.Ingest(context.Background(), "203.0.113.10", intKey, secret, "", "", resolvedWarningPayload)
		if err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if res.Resolved != 1 {
			t.Fatalf("Resolved = %d, want 1", res.Resolved)
		}
		if !slices.Equal(intakeEvents, []string{"alertmanager:accepted"}) {
			t.Fatalf("intakeEvents = %v, want [alertmanager:accepted]", intakeEvents)
		}
		if !slices.Equal(incidentEvents, []string{"p1:mitigated"}) {
			t.Fatalf("incidentEvents = %v, want [p1:mitigated]", incidentEvents)
		}
	})

	t.Run("partial alert resolution on multi-alert incident emits zero incident metrics", func(t *testing.T) {
		var intakeEvents, incidentEvents []string
		svc := NewAlertIntakeService(intSvc, stubAlertIntakeMetricsRepo{
			outcome: IngestAlertTxOutcome{
				Resolved:          true,
				IncidentUpdated:   true,
				IncidentMitigated: false,
				IncidentKey:       "INC-20261212-0010",
			},
		}, nil, fixedClock{now: now}).
			WithAlertIntakeObserver(func(provider, result string) {
				intakeEvents = append(intakeEvents, provider+":"+result)
			}).
			WithIncidentObserver(func(severity, action string) {
				incidentEvents = append(incidentEvents, severity+":"+action)
			})

		if _, err := svc.Ingest(context.Background(), "203.0.113.10", intKey, secret, "", "", resolvedWarningPayload); err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if !slices.Equal(intakeEvents, []string{"alertmanager:accepted"}) {
			t.Fatalf("intakeEvents = %v, want [alertmanager:accepted]", intakeEvents)
		}
		if len(incidentEvents) != 0 {
			t.Fatalf("partial resolution must NOT emit incident metric, got %v", incidentEvents)
		}
	})

	t.Run("orphan or already-resolved alert emits zero incident metrics", func(t *testing.T) {
		var intakeEvents, incidentEvents []string
		svc := NewAlertIntakeService(intSvc, stubAlertIntakeMetricsRepo{
			outcome: IngestAlertTxOutcome{
				Resolved: true,
			},
		}, nil, fixedClock{now: now}).
			WithAlertIntakeObserver(func(provider, result string) {
				intakeEvents = append(intakeEvents, provider+":"+result)
			}).
			WithIncidentObserver(func(severity, action string) {
				incidentEvents = append(incidentEvents, severity+":"+action)
			})

		if _, err := svc.Ingest(context.Background(), "203.0.113.10", intKey, secret, "", "", resolvedWarningPayload); err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if !slices.Equal(intakeEvents, []string{"alertmanager:accepted"}) {
			t.Fatalf("intakeEvents = %v, want [alertmanager:accepted]", intakeEvents)
		}
		if len(incidentEvents) != 0 {
			t.Fatalf("incidentEvents = %v, want empty", incidentEvents)
		}
	})

	errorCases := []struct {
		name    string
		repo    stubAlertIntakeMetricsRepo
		maint   ActiveMaintenanceWindowReader
		gate    PagingGate
		payload []byte
		wantErr error
	}{
		{
			name:    "CorrelateAlertBatch error",
			repo:    stubAlertIntakeMetricsRepo{correlateErr: errors.New("correlate db error")},
			payload: firingPayload,
		},
		{
			name:    "ListActiveSilencesAt error",
			repo:    stubAlertIntakeMetricsRepo{silencesErr: errors.New("silences db error")},
			payload: firingPayload,
		},
		{
			name:    "ListActiveMaintenanceWindowsAt error",
			repo:    stubAlertIntakeMetricsRepo{},
			maint:   failingMaintenanceReader{err: errors.New("maint db error")},
			payload: firingPayload,
		},
		{
			name:    "pagingGate.Decide error",
			repo:    stubAlertIntakeMetricsRepo{},
			gate:    failingPagingGate{err: errors.New("gate error")},
			payload: firingPayload,
		},
		{
			name:    "IngestAlertTx DB error",
			repo:    stubAlertIntakeMetricsRepo{txErr: errors.New("deadlock detected")},
			payload: resolvedWarningPayload,
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name+" emits alert_intake rejected", func(t *testing.T) {
			var intakeEvents []string
			svc := NewAlertIntakeService(intSvc, tc.repo, nil, fixedClock{now: now}).
				WithAlertIntakeObserver(func(provider, result string) {
					intakeEvents = append(intakeEvents, provider+":"+result)
				})
			if tc.maint != nil {
				svc.WithMaintenanceWindowReader(tc.maint)
			}
			if tc.gate != nil {
				svc.WithPagingGate(tc.gate)
			}

			if _, err := svc.Ingest(context.Background(), "203.0.113.10", intKey, secret, "", "", tc.payload); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !slices.Equal(intakeEvents, []string{"alertmanager:rejected"}) {
				t.Fatalf("intakeEvents = %v, want [alertmanager:rejected]", intakeEvents)
			}
		})
	}
}
