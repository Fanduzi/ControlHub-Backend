package service

import (
	"context"
	"errors"
	"net/netip"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

// ErrProbeConfigNotFound indicates a visible resource has no configured probe config.
var ErrProbeConfigNotFound = errors.New("resource probe config not found")

// ProbeConfigRepository persists admin-governed read-only resource probe configs.
type ProbeConfigRepository interface {
	ListProbeConfigs(ctx context.Context, envID *uint64, enabledOnly bool) ([]model.ResourceProbeConfig, error)
	GetProbeConfig(ctx context.Context, resourceID uint64) (*model.ResourceProbeConfig, error)
	UpsertProbeConfigWithAudit(ctx context.Context, actorUserID, resourceID uint64, req model.ResourceProbeConfigUpsertRequest) (model.ResourceProbeConfig, error)
	DeleteProbeConfigWithAudit(ctx context.Context, actorUserID, resourceID uint64) error
}

// ProbeConfigService governs read-only multi-protocol probe configuration access.
// Reads are scope-filtered for visible resources; writes are strictly admin-only
// and atomically audited ([W2-P0-8], [W2-P0-11]).
type ProbeConfigService struct {
	repo ProbeConfigRepository
}

// NewProbeConfigService constructs a ProbeConfigService.
func NewProbeConfigService(repo ProbeConfigRepository) *ProbeConfigService {
	return &ProbeConfigService{repo: repo}
}

// List returns probe configs for visible non-archived resources, optionally
// filtered by environment ID and enabled status (used by operators and health collectors).
func (s *ProbeConfigService) List(ctx context.Context, envID *uint64, enabledOnly bool) ([]model.ResourceProbeConfig, error) {
	if err := validateOptionalPositiveID("environmentId", envID); err != nil {
		return nil, err
	}
	items, err := s.repo.ListProbeConfigs(ctx, envID, enabledOnly)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.ResourceProbeConfig{}, nil
	}
	return items, nil
}

// Get returns the probe configuration for a single visible resource.
func (s *ProbeConfigService) Get(ctx context.Context, resourceID uint64) (model.ResourceProbeConfig, error) {
	if resourceID == 0 {
		return model.ResourceProbeConfig{}, &ValidationError{
			Message: "invalid resource id",
			Fields:  map[string]string{"resourceId": "must be positive"},
		}
	}
	cfg, err := s.repo.GetProbeConfig(ctx, resourceID)
	if err != nil {
		return model.ResourceProbeConfig{}, err
	}
	return *cfg, nil
}

// Upsert validates and writes a resource's probe config (admin-only).
func (s *ProbeConfigService) Upsert(ctx context.Context, actor AuthenticatedUser, resourceID uint64, req model.ResourceProbeConfigUpsertRequest) (model.ResourceProbeConfig, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.ResourceProbeConfig{}, ErrQueryCredentialForbidden
	}
	if resourceID == 0 {
		return model.ResourceProbeConfig{}, &ValidationError{
			Message: "invalid resource id",
			Fields:  map[string]string{"resourceId": "must be positive"},
		}
	}
	normalized, err := normalizeAndValidateProbeConfigUpsert(req)
	if err != nil {
		return model.ResourceProbeConfig{}, err
	}
	return s.repo.UpsertProbeConfigWithAudit(ctx, actor.ID, resourceID, normalized)
}

// Delete removes a resource's probe config (admin-only).
func (s *ProbeConfigService) Delete(ctx context.Context, actor AuthenticatedUser, resourceID uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if resourceID == 0 {
		return &ValidationError{
			Message: "invalid resource id",
			Fields:  map[string]string{"resourceId": "must be positive"},
		}
	}
	return s.repo.DeleteProbeConfigWithAudit(ctx, actor.ID, resourceID)
}

func normalizeAndValidateProbeConfigUpsert(req model.ResourceProbeConfigUpsertRequest) (model.ResourceProbeConfigUpsertRequest, error) {
	fields := make(map[string]string)

	proto := model.ProbeProtocol(strings.ToLower(strings.TrimSpace(string(req.Protocol))))
	if err := proto.Validate(); err != nil {
		fields["protocol"] = err.Error()
	}

	var port *int
	if req.Port != nil {
		v := *req.Port
		if proto == model.ProbeProtocolDNS {
			fields["port"] = "port is not supported for dns probes"
		} else if v < 1 || v > 65535 {
			fields["port"] = "port must be between 1 and 65535"
		} else {
			port = &v
		}
	}

	var path *string
	if req.Path != nil {
		rawPath := *req.Path
		if proto != model.ProbeProtocolHTTP && proto != model.ProbeProtocolHTTPS {
			fields["path"] = "path is only supported for http and https probes"
		} else if err := model.ValidateProbePath(rawPath); err != nil {
			fields["path"] = err.Error()
		} else {
			path = &rawPath
		}
	}

	var expectedStatus *int
	if req.ExpectedStatus != nil {
		v := *req.ExpectedStatus
		if proto != model.ProbeProtocolHTTP && proto != model.ProbeProtocolHTTPS {
			fields["expectedStatus"] = "expectedStatus is only supported for http and https probes"
		} else if v < 100 || v > 599 {
			fields["expectedStatus"] = "expectedStatus must be between 100 and 599"
		} else {
			expectedStatus = &v
		}
	}

	var tlsServerName *string
	if req.TLSServerName != nil {
		trimmed := strings.TrimSpace(*req.TLSServerName)
		if proto != model.ProbeProtocolHTTPS && proto != model.ProbeProtocolTLS {
			fields["tlsServerName"] = "tlsServerName is only supported for https and tls probes"
		} else if err := model.ValidateProbeTLSServerName(trimmed); err != nil {
			fields["tlsServerName"] = err.Error()
		} else {
			tlsServerName = &trimmed
		}
	}

	var targetHost *string
	if req.TargetHost != nil {
		validatedHost, err := model.ValidateProbeTargetHost(*req.TargetHost)
		if err != nil {
			fields["targetHost"] = err.Error()
		} else if addr, parseErr := netip.ParseAddr(validatedHost); parseErr == nil && netprobe.IsAlwaysDeniedAddr(addr) {
			fields["targetHost"] = "targetHost IP address is forbidden by SSRF policy"
		} else if parseErr != nil && netprobe.IsDeniedHostname(validatedHost) {
			fields["targetHost"] = "targetHost hostname is forbidden by SSRF policy"
		} else {
			targetHost = &validatedHost
		}
	}

	if len(fields) > 0 {
		return model.ResourceProbeConfigUpsertRequest{}, &ValidationError{
			Message: "invalid resource probe configuration",
			Fields:  fields,
		}
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	return model.ResourceProbeConfigUpsertRequest{
		Protocol:       proto,
		Port:           port,
		Path:           path,
		ExpectedStatus: expectedStatus,
		TLSServerName:  tlsServerName,
		TargetHost:     targetHost,
		Enabled:        &enabled,
	}, nil
}
