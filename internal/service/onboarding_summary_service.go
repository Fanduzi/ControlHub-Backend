package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/version"
)

// DefaultOnboardingServerVersion is reported when no release ldflags version
// (or a placeholder "dev" build string) is stamped on the server binary.
var DefaultOnboardingServerVersion = version.Tag()

// OnboardingSummaryStore provides read-only aggregate counts from the control
// plane database without exposing secrets, DSNs, URLs, or hostnames.
type OnboardingSummaryStore interface {
	GetOnboardingAssetSummary(ctx context.Context) (model.OnboardingAssetSummary, error)
	ListEnabledSQLQueryTargetBindings(ctx context.Context) ([]model.OnboardingSQLTargetBinding, error)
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
	store    OnboardingSummaryStore
	resolver QueryCredentialResolver
	cfg      OnboardingSummaryConfig
	clock    Clock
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

// WithCredentialResolver attaches the live credential resolver used to verify
// that enabled SQL query target bindings actually resolve and bind to a valid
// secret (matching the workbench readiness contract) without disclosing DSNs.
func (s *OnboardingSummaryService) WithCredentialResolver(resolver QueryCredentialResolver) *OnboardingSummaryService {
	if s == nil {
		return nil
	}
	s.resolver = resolver
	return s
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
	readySQLTargets, err := s.countReadySQLQueryTargets(ctx)
	if err != nil {
		return model.OnboardingSummaryResponse{}, err
	}
	assets.ReadySQLQueryTargets = readySQLTargets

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

func (s *OnboardingSummaryService) countReadySQLQueryTargets(ctx context.Context) (int, error) {
	if s.resolver == nil {
		return 0, nil
	}
	bindings, err := s.store.ListEnabledSQLQueryTargetBindings(ctx)
	if err != nil {
		return 0, err
	}
	readyResourceIDs := make(map[uint64]struct{}, len(bindings))
	for i := range bindings {
		b := bindings[i]
		if b.Target.ResourceID == 0 {
			continue
		}
		if _, already := readyResourceIDs[b.Target.ResourceID]; already {
			continue
		}
		engine := strings.ToLower(strings.TrimSpace(b.Target.ConnectionContext.Engine))
		if !isCredentialManagedEngine(engine) {
			continue
		}
		if isPGEngine(engine) && !s.cfg.RuntimeFlags.PGHTTPEntries {
			continue
		}
		cred := b.Credential
		if InspectCredentialRuntime(ctx, s.resolver, b.Target, &cred) == model.QueryCredentialRuntimeSecretResolved {
			readyResourceIDs[b.Target.ResourceID] = struct{}{}
		}
	}
	return len(readyResourceIDs), nil
}
