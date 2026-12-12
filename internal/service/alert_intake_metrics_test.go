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
	outcome IngestAlertTxOutcome
	txErr   error
}

func (s stubAlertIntakeMetricsRepo) CorrelateAlertBatch(_ context.Context, _ model.AlertIntegrationRecord, alerts []NormalizedAlert) ([]AlertCorrelation, error) {
	out := make([]AlertCorrelation, len(alerts))
	for i := range out {
		out[i].EnvironmentTier = model.EnvironmentTierProduction
	}
	return out, nil
}
func (s stubAlertIntakeMetricsRepo) ListActiveSilencesAt(context.Context, time.Time) ([]model.AlertSilence, error) {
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

func TestAlertIntakeService_MetricsOnAutoResolveAndTxError(t *testing.T) {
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
	resolvedPayload := []byte(`{"status":"resolved","alerts":[{"status":"resolved","labels":{"alertname":"DBDown","severity":"critical"},"annotations":{"summary":"recovered"}}]}`)

	t.Run("alert-driven incident auto-resolution emits accepted and incident resolved", func(t *testing.T) {
		var intakeEvents, incidentEvents []string
		svc := NewAlertIntakeService(intSvc, stubAlertIntakeMetricsRepo{
			outcome: IngestAlertTxOutcome{
				Resolved:        true,
				IncidentUpdated: true,
				IncidentKey:     "INC-20261212-0009",
			},
		}, nil, fixedClock{now: now}).
			WithAlertIntakeObserver(func(provider, result string) {
				intakeEvents = append(intakeEvents, provider+":"+result)
			}).
			WithIncidentObserver(func(severity, action string) {
				incidentEvents = append(incidentEvents, severity+":"+action)
			})

		res, err := svc.Ingest(context.Background(), "203.0.113.10", intKey, secret, "", "", resolvedPayload)
		if err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if res.Resolved != 1 {
			t.Fatalf("Resolved = %d, want 1", res.Resolved)
		}
		if !slices.Equal(intakeEvents, []string{"alertmanager:accepted"}) {
			t.Fatalf("intakeEvents = %v, want [alertmanager:accepted]", intakeEvents)
		}
		if !slices.Equal(incidentEvents, []string{"p1:resolved"}) {
			t.Fatalf("incidentEvents = %v, want [p1:resolved]", incidentEvents)
		}
	})

	t.Run("orphan resolved alert without incident does not emit incident resolved", func(t *testing.T) {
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

		if _, err := svc.Ingest(context.Background(), "203.0.113.10", intKey, secret, "", "", resolvedPayload); err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if !slices.Equal(intakeEvents, []string{"alertmanager:accepted"}) {
			t.Fatalf("intakeEvents = %v, want [alertmanager:accepted]", intakeEvents)
		}
		if len(incidentEvents) != 0 {
			t.Fatalf("incidentEvents = %v, want empty", incidentEvents)
		}
	})

	t.Run("IngestAlertTx DB error emits alert_intake rejected", func(t *testing.T) {
		var intakeEvents []string
		dbErr := errors.New("deadlock detected")
		svc := NewAlertIntakeService(intSvc, stubAlertIntakeMetricsRepo{
			txErr: dbErr,
		}, nil, fixedClock{now: now}).
			WithAlertIntakeObserver(func(provider, result string) {
				intakeEvents = append(intakeEvents, provider+":"+result)
			})

		if _, err := svc.Ingest(context.Background(), "203.0.113.10", intKey, secret, "", "", resolvedPayload); !errors.Is(err, dbErr) {
			t.Fatalf("expected dbErr, got %v", err)
		}
		if !slices.Equal(intakeEvents, []string{"alertmanager:rejected"}) {
			t.Fatalf("intakeEvents = %v, want [alertmanager:rejected]", intakeEvents)
		}
	})
}
