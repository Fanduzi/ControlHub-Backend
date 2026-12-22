package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// DefaultOnboardingServerVersion is reported when no release ldflags version
// (or a placeholder "dev" build string) is stamped on the server binary.
const DefaultOnboardingServerVersion = "v1.20.0"

// OnboardingSummaryStore provides read-only aggregate counts from the control
// plane database without exposing secrets, DSNs, URLs, or hostnames.
type OnboardingSummaryStore interface {
	GetOnboardingAssetSummary(ctx context.Context) (model.OnboardingAssetSummary, error)
	GetOnboardingIntegrationSummary(ctx context.Context, nowUTC time.Time) (model.OnboardingIntegrationSummary, error)
}

// OnboardingSummaryConfig captures static process-level runtime metadata and
// boolean feature flags surfaced by GET /admin/onboarding/summary.
type OnboardingSummaryConfig struct {
	ServerVersion   string
	EnvironmentMode string
	RuntimeFlags    model.OnboardingRuntimeFlags
}

// OnboardingSummaryService aggregates non-secret version, runtime capability
// flags, asset counts, and integration readiness for the admin onboarding hub.
type OnboardingSummaryService struct {
	store OnboardingSummaryStore
	cfg   OnboardingSummaryConfig
	clock Clock
}

// NewOnboardingSummaryService constructs an OnboardingSummaryService with
// normalized static metadata and a UTC clock fallback.
func NewOnboardingSummaryService(store OnboardingSummaryStore, cfg OnboardingSummaryConfig, clock Clock) *OnboardingSummaryService {
	ver := strings.TrimSpace(cfg.ServerVersion)
	if ver == "" || strings.EqualFold(ver, "dev") {
		ver = DefaultOnboardingServerVersion
	}
	envMode := model.EnvironmentModeProduction
	if strings.TrimSpace(cfg.EnvironmentMode) == model.EnvironmentModeNonProduction {
		envMode = model.EnvironmentModeNonProduction
	}
	if clock == nil {
		clock = realSystemClock{}
	}
	return &OnboardingSummaryService{
		store: store,
		cfg: OnboardingSummaryConfig{
			ServerVersion:   ver,
			EnvironmentMode: envMode,
			RuntimeFlags:    cfg.RuntimeFlags,
		},
		clock: clock,
	}
}

// GetSummary returns the non-secret workspace onboarding summary.
func (s *OnboardingSummaryService) GetSummary(ctx context.Context) (model.OnboardingSummaryResponse, error) {
	if s == nil || s.store == nil {
		return model.OnboardingSummaryResponse{}, fmt.Errorf("onboarding summary store is unavailable")
	}
	assets, err := s.store.GetOnboardingAssetSummary(ctx)
	if err != nil {
		return model.OnboardingSummaryResponse{}, err
	}
	integrations, err := s.store.GetOnboardingIntegrationSummary(ctx, s.clock.Now().UTC())
	if err != nil {
		return model.OnboardingSummaryResponse{}, err
	}
	return model.OnboardingSummaryResponse{
		ServerVersion:   s.cfg.ServerVersion,
		EnvironmentMode: s.cfg.EnvironmentMode,
		RuntimeFlags:    s.cfg.RuntimeFlags,
		Assets:          assets,
		Integrations:    integrations,
	}, nil
}
