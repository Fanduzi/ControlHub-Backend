package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// AlertCorrelation holds the deterministic, integration-scope-constrained CMDB
// resolution and denormalized immutable scope snapshot for one alert.
type AlertCorrelation struct {
	ResourceID                 *uint64
	ResourceDisplayName        string
	ScopeEnvironmentID         *uint64
	ScopeOwnerID               *uint64
	EnvironmentSlug            string
	EnvironmentTier            string
	OwningTeamID               *uint64
	OwningTeamSlug             string
	CorrelationSnapshotVersion uint64
}

// IngestAlertTxInput carries one normalized, correlated alert ready for atomic
// READ COMMITTED persistence with partial-unique dedupe and storm capping.
type IngestAlertTxInput struct {
	IntegrationID    uint64
	Provider         string
	Alert            NormalizedAlert
	Correlation      AlertCorrelation
	IncidentSeverity string
	WebhookTitle     string
	GroupKeySHA256   [32]byte
	StormGroupSHA256 [32]byte
	SuppressionKind  string
	SuppressedByID   *uint64
	Now              time.Time
}

// IngestAlertTxOutcome reports the atomic outcome of persisting one alert.
type IngestAlertTxOutcome struct {
	Suppressed        bool
	Resolved          bool
	IncidentCreated   bool
	IncidentUpdated   bool
	IncidentEscalated bool
	IncidentMitigated bool
	IncidentSeverity  string
	StormCapped       bool
	IncidentKey       string
	IncidentID        uint64
	AlertID           uint64
}

// AlertIngestRateLimitStore backs multi-replica shared rate limiting for both
// failed authentication (ip+integrationKey) and authenticated intake (integration_id).
type AlertIngestRateLimitStore interface {
	CheckAlertIngestBucket(ctx context.Context, scopeKey string, limit int, window time.Duration, now time.Time) (bool, error)
}

// AlertIntakeRepository persists batched correlated alerts, evaluates silences,
// and manages scoped silence CRUD.
type AlertIntakeRepository interface {
	CorrelateAlertBatch(ctx context.Context, integration model.AlertIntegrationRecord, alerts []NormalizedAlert) ([]AlertCorrelation, error)
	ListActiveSilencesAt(ctx context.Context, now time.Time) ([]model.AlertSilence, error)
	IngestAlertTx(ctx context.Context, in IngestAlertTxInput) (IngestAlertTxOutcome, error)
	ListAlertSilences(ctx context.Context, includeExpired bool, now time.Time) ([]model.AlertSilence, error)
	CreateAlertSilenceWithAudit(ctx context.Context, actorUserID uint64, req model.AlertSilenceCreateRequest, now time.Time) (model.AlertSilence, error)
	ExpireAlertSilenceWithAudit(ctx context.Context, actorUserID, id uint64, now time.Time) error
}

// ActiveMaintenanceWindowReader loads active maintenance_window rows eligible
// to suppress alert paging during Ingest (explicitly excluding change_freeze).
type ActiveMaintenanceWindowReader interface {
	ListActiveMaintenanceWindowsAt(ctx context.Context, now time.Time) ([]model.GovernanceWindow, error)
}

// AlertIntakeService orchestrates secret-authenticated inbound alert ingestion,
// shared MySQL rate limiting, batched exact CMDB correlation, PagingGate
// suppression evaluation, incident storm protection, and scoped silence CRUD.
type AlertIntakeService struct {
	integrations     *AlertIntegrationService
	repo             AlertIntakeRepository
	maintWindows     ActiveMaintenanceWindowReader
	rateLimiter      AlertIngestRateLimitStore
	pagingGate       PagingGate
	clock            Clock
	onAlertIntake    func(provider, result string)
	onIncident       func(severity, action string)
	forensicsTrigger func(ForensicsCaptureJob)
}

// NewAlertIntakeService constructs an AlertIntakeService.
func NewAlertIntakeService(
	integrations *AlertIntegrationService,
	repo AlertIntakeRepository,
	rateLimiter AlertIngestRateLimitStore,
	clock Clock,
) *AlertIntakeService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &AlertIntakeService{
		integrations: integrations,
		repo:         repo,
		rateLimiter:  rateLimiter,
		pagingGate:   DefaultPagingGate{},
		clock:        clock,
	}
}

// WithPagingGate overrides the paging decision seam (used in tests and v1.3.0 change freeze).
func (s *AlertIntakeService) WithPagingGate(gate PagingGate) *AlertIntakeService {
	if s != nil && gate != nil {
		s.pagingGate = gate
	}
	return s
}

// WithMaintenanceWindowReader attaches active maintenance-window lookup to Ingest.
func (s *AlertIntakeService) WithMaintenanceWindowReader(reader ActiveMaintenanceWindowReader) *AlertIntakeService {
	if s != nil && reader != nil {
		s.maintWindows = reader
	}
	return s
}

// WithAlertIntakeObserver attaches a low-cardinality metric hook for inbound alert intake outcomes.
func (s *AlertIntakeService) WithAlertIntakeObserver(fn func(provider, result string)) *AlertIntakeService {
	if s != nil {
		s.onAlertIntake = fn
	}
	return s
}

// WithIncidentObserver attaches a low-cardinality metric hook for alert-created incidents.
func (s *AlertIntakeService) WithIncidentObserver(fn func(severity, action string)) *AlertIntakeService {
	if s != nil {
		s.onIncident = fn
	}
	return s
}

// WithForensicsTrigger attaches a non-blocking post-commit auto-forensics hook
// triggered strictly after IngestAlertTx commits when an incident is created
// or escalated for a correlated CI resource.
func (s *AlertIntakeService) WithForensicsTrigger(fn func(ForensicsCaptureJob)) *AlertIntakeService {
	if s != nil {
		s.forensicsTrigger = fn
	}
	return s
}

func (s *AlertIntakeService) recordIntake(provider, result string) {
	if s != nil && s.onAlertIntake != nil {
		s.onAlertIntake(provider, result)
	}
}

type realSystemClock struct{}

func (realSystemClock) Now() time.Time { return time.Now() }

// Ingest authenticates, rate-limits (failed auth by ip+key; authenticated by
// integration_id), parses, batch-correlates, runs PagingGate, and atomically
// persists one inbound alert webhook batch.
func (s *AlertIntakeService) Ingest(
	ctx context.Context,
	clientIP string,
	integrationKey string,
	bearerSecret string,
	timestampHeader string,
	signatureHeader string,
	rawBody []byte,
) (model.AlertIngestResult, error) {
	now := s.clock.Now().UTC().Truncate(time.Microsecond)

	// Rate-limit store errors fail open intentionally so transient MySQL hiccups
	// do not silently drop valid production alert pages while still enforcing
	// IP-level and per-integration caps during normal operation.
	rec, knownKey, authErr := s.integrations.verifySecretDetailed(ctx, integrationKey, bearerSecret, timestampHeader, signatureHeader, rawBody)
	if authErr != nil {
		if errors.Is(authErr, ErrAlertIngestUnauthorized) && s.rateLimiter != nil {
			// Always enforce an IP-only failed-auth bucket first so an attacker
			// spraying random integrationKey values hits 429 and cannot cause
			// unbounded row growth in alert_ingest_rate_limits.
			ipFailKey := failedAuthIPRateLimitKey(clientIP)
			ipAllowed, ipErr := s.rateLimiter.CheckAlertIngestBucket(ctx, ipFailKey, model.AlertIngestFailedAuthLimitPerMin, time.Minute, now)
			if ipErr == nil && !ipAllowed {
				s.recordIntake("generic", "rate_limited")
				return model.AlertIngestResult{}, ErrAlertIngestRateLimited
			}
			// Only track per-(ip, key) buckets for existing integration keys.
			if knownKey {
				failKey := failedAuthRateLimitKey(clientIP, integrationKey)
				allowed, rlErr := s.rateLimiter.CheckAlertIngestBucket(ctx, failKey, model.AlertIngestFailedAuthLimitPerMin, time.Minute, now)
				if rlErr == nil && !allowed {
					s.recordIntake("generic", "rate_limited")
					return model.AlertIngestResult{}, ErrAlertIngestRateLimited
				}
			}
		}
		if errors.Is(authErr, ErrAlertIngestUnauthorized) {
			s.recordIntake("generic", "unauthorized")
		} else {
			s.recordIntake("generic", "rejected")
		}
		return model.AlertIngestResult{}, authErr
	}

	if s.rateLimiter != nil {
		authKey := fmt.Sprintf("int:%d", rec.ID)
		allowed, rlErr := s.rateLimiter.CheckAlertIngestBucket(ctx, authKey, model.AlertIngestRateLimitPerMin, time.Minute, now)
		if rlErr == nil && !allowed {
			s.recordIntake(rec.Provider, "rate_limited")
			return model.AlertIngestResult{}, ErrAlertIngestRateLimited
		}
	}

	alerts, err := ParseAlertPayload(rec.Provider, rawBody, now)
	if err != nil {
		s.recordIntake(rec.Provider, "rejected")
		return model.AlertIngestResult{}, err
	}

	// Single batched correlation pass + single active-silences query per request ([W1-P0-6]).
	correlations, err := s.repo.CorrelateAlertBatch(ctx, *rec, alerts)
	if err != nil {
		s.recordIntake(rec.Provider, "rejected")
		return model.AlertIngestResult{}, err
	}
	activeSilences, err := s.repo.ListActiveSilencesAt(ctx, now)
	if err != nil {
		s.recordIntake(rec.Provider, "rejected")
		return model.AlertIngestResult{}, err
	}
	var activeMaintWindows []model.GovernanceWindow
	if s.maintWindows != nil {
		activeMaintWindows, err = s.maintWindows.ListActiveMaintenanceWindowsAt(ctx, now)
		if err != nil {
			s.recordIntake(rec.Provider, "rejected")
			return model.AlertIngestResult{}, err
		}
	}

	result := model.AlertIngestResult{
		Provider:     rec.Provider,
		Received:     len(alerts),
		IncidentKeys: []string{},
	}
	seenKeys := make(map[string]struct{})

	for i, alert := range alerts {
		var corr AlertCorrelation
		if i < len(correlations) {
			corr = correlations[i]
		}
		derivedSev := model.DeriveIncidentSeverity(corr.EnvironmentTier, alert.Severity)
		cappedSev := model.CapIncidentSeverity(derivedSev, rec.MaxPriority)

		var suppressionKind string
		var suppressedByID *uint64
		if alert.Status == model.AlertStatusFiring {
			decision, gateErr := s.pagingGate.Decide(ctx, PagingDecisionInput{
				ScopeEnvironmentID:       corr.ScopeEnvironmentID,
				ScopeOwnerID:             corr.ScopeOwnerID,
				OwningTeamID:             corr.OwningTeamID,
				ResourceID:               corr.ResourceID,
				AlertSeverity:            alert.Severity,
				Labels:                   alert.Labels,
				ActiveSilences:           activeSilences,
				ActiveMaintenanceWindows: activeMaintWindows,
			})
			if gateErr != nil {
				s.recordIntake(rec.Provider, "rejected")
				return model.AlertIngestResult{}, gateErr
			}
			if !decision.Page {
				suppressionKind = decision.SuppressionKind
				suppressedByID = decision.SuppressedByID
			}
		}

		outcome, txErr := s.repo.IngestAlertTx(ctx, IngestAlertTxInput{
			IntegrationID:    rec.ID,
			Provider:         rec.Provider,
			Alert:            alert,
			Correlation:      corr,
			IncidentSeverity: cappedSev,
			WebhookTitle:     buildSafeAlertWebhookTitle(alert.RuleName, corr.ResourceDisplayName),
			GroupKeySHA256:   computeIncidentGroupKeySHA256(rec.ID, corr, alert),
			StormGroupSHA256: computeStormGroupSHA256(rec.ID, corr),
			SuppressionKind:  suppressionKind,
			SuppressedByID:   suppressedByID,
			Now:              now,
		})
		if txErr != nil {
			s.recordIntake(rec.Provider, "rejected")
			return model.AlertIngestResult{}, txErr
		}
		result.Processed++
		if outcome.Suppressed {
			result.Suppressed++
			s.recordIntake(rec.Provider, "suppressed")
		} else if outcome.IncidentCreated {
			s.recordIntake(rec.Provider, "accepted")
			if s.onIncident != nil {
				s.onIncident(cappedSev, "created")
			}
		} else if outcome.Resolved {
			s.recordIntake(rec.Provider, "accepted")
		} else if outcome.IncidentUpdated || outcome.StormCapped {
			s.recordIntake(rec.Provider, "deduplicated")
		} else {
			s.recordIntake(rec.Provider, "accepted")
		}
		if outcome.Resolved {
			result.Resolved++
		}
		// [W1-P1-2]: alerts never auto-resolve incidents; only emit mitigated when
		// the final linked firing alert clears and transitions the incident.
		if outcome.IncidentMitigated && s.onIncident != nil {
			sev := outcome.IncidentSeverity
			if sev == "" {
				sev = cappedSev
			}
			s.onIncident(sev, "mitigated")
		}
		if outcome.IncidentCreated {
			result.IncidentsCreated++
		}
		if outcome.IncidentUpdated {
			result.IncidentsUpdated++
		}
		if outcome.StormCapped {
			result.StormCapped++
		}
		// Trigger non-blocking alert auto-forensics strictly AFTER IngestAlertTx
		// has committed when a correlated resource incident was created or escalated.
		if s.forensicsTrigger != nil && !outcome.StormCapped && corr.ResourceID != nil && *corr.ResourceID > 0 && outcome.IncidentID > 0 {
			triggerSource := ""
			if outcome.IncidentCreated {
				triggerSource = model.ForensicsTriggerAlertCreated
			} else if outcome.IncidentEscalated {
				triggerSource = model.ForensicsTriggerAlertEscalated
			}
			if triggerSource != "" {
				var alertIDPtr *uint64
				if outcome.AlertID > 0 {
					v := outcome.AlertID
					alertIDPtr = &v
				}
				s.forensicsTrigger(ForensicsCaptureJob{
					IncidentID:    outcome.IncidentID,
					AlertID:       alertIDPtr,
					ResourceID:    *corr.ResourceID,
					TriggerSource: triggerSource,
				})
			}
		}
		if outcome.IncidentKey != "" {
			if _, ok := seenKeys[outcome.IncidentKey]; !ok {
				seenKeys[outcome.IncidentKey] = struct{}{}
				result.IncidentKeys = append(result.IncidentKeys, outcome.IncidentKey)
			}
		}
	}

	return result, nil
}

// ListSilences lists silences visible under the caller's live AccessScope.
func (s *AlertIntakeService) ListSilences(ctx context.Context, includeExpired bool) ([]model.AlertSilence, error) {
	items, err := s.repo.ListAlertSilences(ctx, includeExpired, s.clock.Now().UTC())
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.AlertSilence{}, nil
	}
	return items, nil
}

// CreateSilence validates and persists a scoped, <= 7-day suppression window.
// Global silences (no scope columns) are strictly admin-only ([W1-P0-13]).
func (s *AlertIntakeService) CreateSilence(ctx context.Context, actor AuthenticatedUser, req model.AlertSilenceCreateRequest) (model.AlertSilence, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.AlertSilence{}, ErrQueryCredentialForbidden
	}
	name, err := model.ValidateAlertDisplayName(req.Name)
	if err != nil {
		return model.AlertSilence{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	reason, err := model.ValidateAlertSilenceReason(req.Reason)
	if err != nil {
		return model.AlertSilence{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	matchers, err := model.ValidateAlertSilenceMatchers(req.Matchers)
	if err != nil {
		return model.AlertSilence{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.AlertSilence{}, err
	}
	if err := validateOptionalPositiveID("scopeOwnerId", req.ScopeOwnerID); err != nil {
		return model.AlertSilence{}, err
	}
	if err := validateOptionalPositiveID("teamId", req.TeamID); err != nil {
		return model.AlertSilence{}, err
	}
	if err := validateOptionalPositiveID("resourceId", req.ResourceID); err != nil {
		return model.AlertSilence{}, err
	}
	if req.Severity != nil {
		sev, sevErr := model.ValidateAlertSeverity(*req.Severity)
		if sevErr != nil {
			return model.AlertSilence{}, fmt.Errorf("%w: %v", ErrValidationFailed, sevErr)
		}
		req.Severity = &sev
	}
	if req.ScopeEnvironmentID == nil && req.ScopeOwnerID == nil && req.TeamID == nil && req.ResourceID == nil && req.Severity == nil && len(matchers) == 0 {
		return model.AlertSilence{}, fmt.Errorf("%w: silence must specify at least one targeting filter", ErrValidationFailed)
	}

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	startsAt := now
	if req.StartsAt != nil && !req.StartsAt.IsZero() {
		startsAt = req.StartsAt.UTC().Truncate(time.Microsecond)
	}
	if req.EndsAt.IsZero() {
		return model.AlertSilence{}, fmt.Errorf("%w: endsAt is required", ErrValidationFailed)
	}
	endsAt := req.EndsAt.UTC().Truncate(time.Microsecond)
	if !endsAt.After(startsAt) {
		return model.AlertSilence{}, fmt.Errorf("%w: endsAt must be after startsAt", ErrValidationFailed)
	}
	if endsAt.Sub(startsAt) > model.MaxAlertSilenceDuration {
		return model.AlertSilence{}, fmt.Errorf("%w: silence duration cannot exceed 7 days", ErrValidationFailed)
	}
	if startsAt.Year() < 2000 || endsAt.Year() > 2100 {
		return model.AlertSilence{}, fmt.Errorf("%w: silence timestamps out of supported range", ErrValidationFailed)
	}

	// Global silences (no scope bound) are admin-only ([W1-P0-13]).
	hasScopeBound := req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil || req.TeamID != nil || req.ResourceID != nil
	if !hasScopeBound && !isAdmin(actor) {
		return model.AlertSilence{}, ErrQueryCredentialForbidden
	}

	// Scoped users must only create silences within their permitted scope ([W1-P0-3]).
	// NEVER skip env/owner rule validation when teamId or resourceId is present.
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		if req.TeamID != nil && !scope.HasTeam(*req.TeamID) {
			return model.AlertSilence{}, ErrAlertSilenceNotFound
		}
		if req.ResourceID == nil && req.TeamID == nil {
			if !scope.AllowsExplicitScopeDimensions(req.ScopeEnvironmentID, req.ScopeOwnerID) {
				return model.AlertSilence{}, ErrAlertSilenceNotFound
			}
		} else if req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil {
			if !scope.MayAllowScopeDimensions(req.ScopeEnvironmentID, req.ScopeOwnerID) {
				return model.AlertSilence{}, ErrAlertSilenceNotFound
			}
		}
	}

	req.Name = name
	req.Reason = reason
	req.Matchers = matchers
	req.StartsAt = &startsAt
	req.EndsAt = endsAt
	return s.repo.CreateAlertSilenceWithAudit(ctx, actor.ID, req, now)
}

// ExpireSilence immediately marks an in-scope silence expired (404 if out of scope).
func (s *AlertIntakeService) ExpireSilence(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || actor.Role == "viewer" {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: silence id must be positive", ErrValidationFailed)
	}
	return s.repo.ExpireAlertSilenceWithAudit(ctx, actor.ID, id, s.clock.Now().UTC().Truncate(time.Microsecond))
}

func silenceScopeAllowedByRules(scope model.AccessScope, envID, ownerID *uint64) bool {
	return scope.AllowsExplicitScopeDimensions(envID, ownerID)
}

// buildSafeAlertWebhookTitle constructs an allowlist-only webhook title strictly
// from ruleName + correlated CI display name (NEVER raw alert annotations, [W1-P0-18]).
func buildSafeAlertWebhookTitle(ruleName, resourceDisplayName string) string {
	rn := model.CleanAlertText(ruleName, 96, false)
	if rn == "" {
		rn = "Alert"
	}
	res := model.CleanAlertText(resourceDisplayName, 64, false)
	if res == "" {
		return rn
	}
	return model.CleanAlertText(rn+" on "+res, 160, false)
}

// computeIncidentGroupKeySHA256 always mixes the correlated operational scope
// (integration, environment, owner, team, resource) BEFORE any provider-supplied
// group seed, rule key, or fingerprint so alerts belonging to different teams,
// environments, or CIs never merge into a single incident or leak across scopes.
func computeIncidentGroupKeySHA256(integrationID uint64, corr AlertCorrelation, alert NormalizedAlert) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(fmt.Sprintf("int:%d\x00env:%d\x00own:%d\x00team:%d\x00res:%d",
		integrationID,
		derefUint64(corr.ScopeEnvironmentID),
		derefUint64(corr.ScopeOwnerID),
		derefUint64(corr.OwningTeamID),
		derefUint64(corr.ResourceID),
	)))
	if seed := strings.TrimSpace(alert.GroupKeySeed); seed != "" {
		_, _ = h.Write([]byte("\x00grp:"))
		_, _ = h.Write([]byte(seed))
	} else if corr.ResourceID != nil && *corr.ResourceID > 0 {
		_, _ = h.Write([]byte("\x00rule:"))
		_, _ = h.Write(alert.RuleKey)
	} else {
		_, _ = h.Write([]byte("\x00fp:"))
		_, _ = h.Write(alert.FingerprintSHA256[:])
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// computeStormGroupSHA256 partitions storm overflow incidents by integration
// plus correlated owning team, environment, and owner scope so one team's alert
// storm never mixes into or obscures another team's incidents.
func computeStormGroupSHA256(integrationID uint64, corr AlertCorrelation) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("controlhub:storm:%d:%d:%d:%d",
		integrationID,
		derefUint64(corr.OwningTeamID),
		derefUint64(corr.ScopeEnvironmentID),
		derefUint64(corr.ScopeOwnerID),
	)))
}

func derefUint64(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

// normalizeRateLimitClientIP canonicalizes clientIP for shared rate-limit
// buckets: strips port if present, unmaps IPv4-mapped IPv6, and groups IPv6
// addresses by /64 prefix so rotating addresses within a single /64 allocation
// cannot bypass rate limits or cause unbounded bucket row growth.
func normalizeRateLimitClientIP(clientIP string) string {
	raw := strings.TrimSpace(clientIP)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return raw
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

func failedAuthIPRateLimitKey(clientIP string) string {
	sum := sha256.Sum256([]byte(normalizeRateLimitClientIP(clientIP)))
	return "failip:" + hex.EncodeToString(sum[:])[:48]
}

func failedAuthRateLimitKey(clientIP, integrationKey string) string {
	sum := sha256.Sum256([]byte(normalizeRateLimitClientIP(clientIP) + "\x00" + strings.TrimSpace(integrationKey)))
	return "fail:" + hex.EncodeToString(sum[:])[:48]
}
