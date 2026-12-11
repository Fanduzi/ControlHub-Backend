package service

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/webhook"
)

const runbookTargetSecretAADPrefix = "runbook-target-auth:"

var gitlabProjectIDRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// RunbookTargetRepository persists admin-governed safe runbook execution targets.
type RunbookTargetRepository interface {
	ListRunbookTargets(ctx context.Context) ([]model.RunbookTarget, error)
	GetRunbookTargetByID(ctx context.Context, id uint64) (*model.RunbookTargetRecord, error)
	CreateRunbookTargetWithAudit(ctx context.Context, actorUserID uint64, rec model.RunbookTargetRecord, now time.Time) (model.RunbookTarget, error)
	UpdateRunbookTargetWithAudit(ctx context.Context, actorUserID uint64, rec model.RunbookTargetRecord, expectedVersion uint64, now time.Time) (model.RunbookTarget, error)
	DeleteRunbookTargetWithAudit(ctx context.Context, actorUserID, id uint64) error
	RewrapRunbookTargetSecretsWithAudit(
		ctx context.Context,
		primaryKeyID string,
		actorUserID uint64,
		rewrapFn func(secretRef, keyID, ciphertext string) (newKeyID, newCiphertext string, changed bool, err error),
	) (model.QueryCredentialSecretRewrapResult, error)
}

// RunbookTargetService governs the admin-only registry of safe execution
// targets (webhook, k8s_api, ci_pipeline — strict zero raw SSH) with Vault-sealed
// credentials and monotonic anti-TOCTOU versioning ([W1-P0-7], [W1-P0-8]).
type RunbookTargetService struct {
	repo                 RunbookTargetRepository
	keyring              *credvault.Keyring
	allowPrivateWebhooks bool
	clock                Clock
}

// NewRunbookTargetService constructs a RunbookTargetService.
func NewRunbookTargetService(repo RunbookTargetRepository, keyring *credvault.Keyring, allowPrivateWebhooks bool, clock Clock) *RunbookTargetService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &RunbookTargetService{
		repo:                 repo,
		keyring:              keyring,
		allowPrivateWebhooks: allowPrivateWebhooks,
		clock:                clock,
	}
}

func (s *RunbookTargetService) List(ctx context.Context, actor AuthenticatedUser) ([]model.RunbookTarget, error) {
	if !isAdmin(actor) {
		return nil, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListRunbookTargets(ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.RunbookTarget{}, nil
	}
	return items, nil
}

func (s *RunbookTargetService) Get(ctx context.Context, actor AuthenticatedUser, id uint64) (model.RunbookTarget, error) {
	if !isAdmin(actor) {
		return model.RunbookTarget{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.RunbookTarget{}, fmt.Errorf("%w: target id must be positive", ErrValidationFailed)
	}
	rec, err := s.repo.GetRunbookTargetByID(ctx, id)
	if err != nil {
		return model.RunbookTarget{}, err
	}
	return rec.RunbookTarget, nil
}

func (s *RunbookTargetService) Create(ctx context.Context, actor AuthenticatedUser, req model.RunbookTargetCreateRequest) (model.RunbookTarget, error) {
	if !isAdmin(actor) {
		return model.RunbookTarget{}, ErrQueryCredentialForbidden
	}
	name, err := model.ValidateGovernanceText("name", req.Name, 1, model.MaxRunbookTargetNameRunes, false)
	if err != nil {
		return model.RunbookTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	desc, err := model.ValidateGovernanceText("description", req.Description, 0, model.MaxRunbookTargetDescRunes, true)
	if err != nil {
		return model.RunbookTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	targetType, err := model.ValidateRunbookTargetType(req.TargetType)
	if err != nil {
		return model.RunbookTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.RunbookTarget{}, err
	}

	secret := strings.TrimSpace(req.AuthSecret)
	cleanCfg, err := s.validateTargetConfig(targetType, req.Config, secret != "")
	if err != nil {
		return model.RunbookTarget{}, err
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	rec := model.RunbookTargetRecord{
		RunbookTarget: model.RunbookTarget{
			Name:               name,
			TargetType:         targetType,
			Description:        desc,
			ScopeEnvironmentID: req.ScopeEnvironmentID,
			Config:             cleanCfg,
			HasSecret:          secret != "",
			Enabled:            enabled,
		},
	}
	if secret != "" {
		ref, ct, keyID, encErr := s.sealTargetSecret("", secret)
		if encErr != nil {
			return model.RunbookTarget{}, encErr
		}
		rec.SecretRef = ref
		rec.SecretCiphertext = ct
		rec.SecretKeyID = keyID
	}

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.repo.CreateRunbookTargetWithAudit(ctx, actor.ID, rec, now)
}

func (s *RunbookTargetService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, req model.RunbookTargetUpdateRequest) (model.RunbookTarget, error) {
	if !isAdmin(actor) {
		return model.RunbookTarget{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.RunbookTarget{}, fmt.Errorf("%w: target id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.Description == nil && req.ScopeEnvironmentID == nil && !req.ClearScopeEnvironment && req.Config == nil && req.AuthSecret == nil && !req.ClearSecret && req.Enabled == nil {
		return model.RunbookTarget{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}
	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.RunbookTarget{}, err
	}
	cur, err := s.repo.GetRunbookTargetByID(ctx, id)
	if err != nil {
		return model.RunbookTarget{}, err
	}

	next := *cur
	if req.ClearScopeEnvironment {
		next.ScopeEnvironmentID = nil
	} else if req.ScopeEnvironmentID != nil {
		envCopy := *req.ScopeEnvironmentID
		next.ScopeEnvironmentID = &envCopy
	}
	if req.Name != nil {
		v, vErr := model.ValidateGovernanceText("name", *req.Name, 1, model.MaxRunbookTargetNameRunes, false)
		if vErr != nil {
			return model.RunbookTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		next.Name = v
	}
	if req.Description != nil {
		v, vErr := model.ValidateGovernanceText("description", *req.Description, 0, model.MaxRunbookTargetDescRunes, true)
		if vErr != nil {
			return model.RunbookTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		next.Description = v
	}
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}

	hasSecret := next.HasSecret
	if req.ClearSecret {
		next.SecretRef = ""
		next.SecretCiphertext = ""
		next.SecretKeyID = ""
		next.HasSecret = false
		hasSecret = false
	} else if req.AuthSecret != nil {
		secret := strings.TrimSpace(*req.AuthSecret)
		if secret == "" {
			return model.RunbookTarget{}, fmt.Errorf("%w: authSecret cannot be empty; set clearSecret=true to remove it", ErrValidationFailed)
		}
		ref, ct, keyID, encErr := s.sealTargetSecret(next.SecretRef, secret)
		if encErr != nil {
			return model.RunbookTarget{}, encErr
		}
		next.SecretRef = ref
		next.SecretCiphertext = ct
		next.SecretKeyID = keyID
		next.HasSecret = true
		hasSecret = true
	}

	cfgToValidate := next.Config
	if req.Config != nil {
		cfgToValidate = *req.Config
	}
	cleanCfg, err := s.validateTargetConfig(next.TargetType, cfgToValidate, hasSecret)
	if err != nil {
		return model.RunbookTarget{}, err
	}
	next.Config = cleanCfg

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.repo.UpdateRunbookTargetWithAudit(ctx, actor.ID, next, cur.Version, now)
}

func (s *RunbookTargetService) Delete(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: target id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteRunbookTargetWithAudit(ctx, actor.ID, id)
}

// RewrapAll re-encrypts all legacy-keyed runbook_targets auth ciphertexts under
// the active primary vault key without bumping target.version and records a
// counts-only runbook.target.vault_rewrapped audit event atomically (W2-8).
func (s *RunbookTargetService) RewrapAll(ctx context.Context, actor AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	if !isAdmin(actor) || actor.ID == 0 {
		return model.QueryCredentialSecretRewrapResult{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.QueryCredentialSecretRewrapResult{}, errors.New("credential vault keyring is not configured")
	}
	primaryKeyID := s.keyring.PrimaryKeyID()
	return s.repo.RewrapRunbookTargetSecretsWithAudit(ctx, primaryKeyID, actor.ID, func(secretRef, keyID, ciphertext string) (string, string, bool, error) {
		aad := runbookTargetSecretAADPrefix + secretRef
		newCT, rewrapped, err := s.keyring.Rewrap(aad, ciphertext)
		if err != nil {
			return "", "", false, fmt.Errorf("rewrap runbook target secret %q: failed to decrypt or re-encrypt", secretRef)
		}
		if !rewrapped && keyID == primaryKeyID {
			return primaryKeyID, ciphertext, false, nil
		}
		return primaryKeyID, newCT, true, nil
	})
}

func (s *RunbookTargetService) sealTargetSecret(existingRef, plaintext string) (string, string, string, error) {
	if s.keyring == nil {
		return "", "", "", errors.New("credential vault keyring is not configured")
	}
	ref := existingRef
	if ref == "" {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", "", "", fmt.Errorf("generate runbook target secret ref: %w", err)
		}
		ref = hex.EncodeToString(b[:])
	}
	ct, keyID, err := s.keyring.Encrypt(runbookTargetSecretAADPrefix+ref, plaintext)
	if err != nil {
		return "", "", "", fmt.Errorf("encrypt runbook target secret: %w", err)
	}
	return ref, ct, keyID, nil
}

func (s *RunbookTargetService) validateTargetConfig(targetType string, cfg model.RunbookTargetConfig, hasSecret bool) (model.RunbookTargetConfig, error) {
	switch targetType {
	case model.RunbookTargetTypeWebhook:
		if cfg.Webhook == nil || cfg.K8sAPI != nil || cfg.CIPipeline != nil {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: webhook target requires config.webhook only", ErrValidationFailed)
		}
		w := *cfg.Webhook
		w.URL = strings.TrimSpace(w.URL)
		if _, err := webhook.ValidateURL(w.URL, s.allowPrivateWebhooks); err != nil {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: %v", ErrWebhookURLForbidden, err)
		}
		method := strings.ToUpper(strings.TrimSpace(w.Method))
		if method == "" {
			method = "POST"
		}
		switch method {
		case "POST", "PUT", "PATCH":
		default:
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: webhook method must be POST, PUT, or PATCH", ErrValidationFailed)
		}
		authMode := strings.ToLower(strings.TrimSpace(w.AuthMode))
		if authMode == "" {
			authMode = model.RunbookWebhookAuthNone
		}
		switch authMode {
		case model.RunbookWebhookAuthNone:
		case model.RunbookWebhookAuthBearer, model.RunbookWebhookAuthHMACSHA256:
			if !hasSecret {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: authSecret is required when authMode is %s", ErrValidationFailed, authMode)
			}
		default:
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: webhook authMode must be none, bearer, or hmac_sha256", ErrValidationFailed)
		}
		w.Method = method
		w.AuthMode = authMode
		w.TimeoutSeconds = normalizeTargetTimeout(w.TimeoutSeconds)
		return model.RunbookTargetConfig{Webhook: &w}, nil

	case model.RunbookTargetTypeK8sAPI:
		if cfg.K8sAPI == nil || cfg.Webhook != nil || cfg.CIPipeline != nil {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: k8s_api target requires config.k8sApi only", ErrValidationFailed)
		}
		k := *cfg.K8sAPI
		k.ServerURL = strings.TrimRight(strings.TrimSpace(k.ServerURL), "/")
		if err := validateHTTPSInternalSafeURL("serverUrl", k.ServerURL, s.allowPrivateWebhooks); err != nil {
			return model.RunbookTargetConfig{}, err
		}
		k.CACertPEM = strings.TrimSpace(k.CACertPEM)
		if k.CACertPEM == "" {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: k8s_api requires a pinned caCertPem", ErrValidationFailed)
		}
		if !x509.NewCertPool().AppendCertsFromPEM([]byte(k.CACertPEM)) {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: caCertPem does not contain valid PEM certificates", ErrValidationFailed)
		}
		if len(k.AllowedNamespaces) == 0 || len(k.AllowedNamespaces) > model.MaxRunbookAllowedNamespaces {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: allowedNamespaces must contain 1..%d DNS-1123 namespace names", ErrValidationFailed, model.MaxRunbookAllowedNamespaces)
		}
		cleanNS := make([]string, 0, len(k.AllowedNamespaces))
		for _, rawNS := range k.AllowedNamespaces {
			ns := strings.TrimSpace(rawNS)
			if !model.K8sDNSLabelRegexp.MatchString(ns) {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: invalid Kubernetes namespace %q", ErrValidationFailed, rawNS)
			}
			cleanNS = append(cleanNS, ns)
		}
		k.AllowedNamespaces = model.DedupStrings(cleanNS)
		k.TimeoutSeconds = normalizeTargetTimeout(k.TimeoutSeconds)
		return model.RunbookTargetConfig{K8sAPI: &k}, nil

	case model.RunbookTargetTypeCIPipeline:
		if cfg.CIPipeline == nil || cfg.Webhook != nil || cfg.K8sAPI != nil {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: ci_pipeline target requires config.ciPipeline only", ErrValidationFailed)
		}
		c := *cfg.CIPipeline
		c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
		c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
		c.CACertPEM = strings.TrimSpace(c.CACertPEM)
		if c.CACertPEM != "" {
			if !x509.NewCertPool().AppendCertsFromPEM([]byte(c.CACertPEM)) {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: caCertPem does not contain valid PEM certificates", ErrValidationFailed)
			}
			if err := validateHTTPSInternalSafeURL("baseUrl", c.BaseURL, s.allowPrivateWebhooks); err != nil {
				return model.RunbookTargetConfig{}, err
			}
		} else {
			if _, err := webhook.ValidateURL(c.BaseURL, s.allowPrivateWebhooks); err != nil {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: %v", ErrWebhookURLForbidden, err)
			}
			if !strings.HasPrefix(strings.ToLower(c.BaseURL), "https://") {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: ci_pipeline baseUrl must use https://", ErrWebhookURLForbidden)
			}
		}
		if !hasSecret {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: ci_pipeline requires an authSecret token", ErrValidationFailed)
		}
		switch c.Provider {
		case model.RunbookCIProviderGitHubActions:
			c.Owner = strings.TrimSpace(c.Owner)
			c.Repo = strings.TrimSpace(c.Repo)
			if !validSafeSegment(c.Owner) || !validSafeSegment(c.Repo) {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: github_actions requires valid owner and repo segments", ErrValidationFailed)
			}
			c.ProjectID = ""
		case model.RunbookCIProviderGitLabCI:
			c.ProjectID = strings.TrimSpace(c.ProjectID)
			if !gitlabProjectIDRegexp.MatchString(c.ProjectID) || strings.Contains(c.ProjectID, "..") {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: gitlab_ci requires a valid projectId", ErrValidationFailed)
			}
			c.Owner = ""
			c.Repo = ""
		default:
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: ci_pipeline provider must be github_actions or gitlab_ci", ErrValidationFailed)
		}
		if len(c.AllowedWorkflows) > model.MaxRunbookAllowedWorkflows {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: allowedWorkflows cannot exceed %d entries", ErrValidationFailed, model.MaxRunbookAllowedWorkflows)
		}
		for i, wf := range c.AllowedWorkflows {
			wf = strings.TrimSpace(wf)
			if !validSafeSegment(wf) {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: invalid workflow identifier %q", ErrValidationFailed, wf)
			}
			c.AllowedWorkflows[i] = wf
		}
		if len(c.AllowedRefs) > model.MaxRunbookAllowedRefs {
			return model.RunbookTargetConfig{}, fmt.Errorf("%w: allowedRefs cannot exceed %d entries", ErrValidationFailed, model.MaxRunbookAllowedRefs)
		}
		for i, ref := range c.AllowedRefs {
			ref = strings.TrimSpace(ref)
			if !validGitRefValue(ref) {
				return model.RunbookTargetConfig{}, fmt.Errorf("%w: invalid allowed ref %q", ErrValidationFailed, ref)
			}
			c.AllowedRefs[i] = ref
		}
		c.TimeoutSeconds = normalizeTargetTimeout(c.TimeoutSeconds)
		return model.RunbookTargetConfig{CIPipeline: &c}, nil
	default:
		return model.RunbookTargetConfig{}, fmt.Errorf("%w: unsupported targetType", ErrValidationFailed)
	}
}

func validateHTTPSInternalSafeURL(field, raw string, allowLoopbackForDev bool) error {
	if raw == "" || len(raw) > 512 {
		return fmt.Errorf("%w: %s must be a non-empty HTTPS URL", ErrWebhookURLForbidden, field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: malformed %s", ErrWebhookURLForbidden, field)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: %s must use https://", ErrWebhookURLForbidden, field)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: %s must not contain credentials, query parameters, or fragments", ErrWebhookURLForbidden, field)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" || strings.Contains(host, "%") {
		return fmt.Errorf("%w: %s has an invalid host", ErrWebhookURLForbidden, field)
	}
	if webhook.IsDeniedMetadataHostname(host) {
		return fmt.Errorf("%w: %s points to a forbidden metadata host", ErrWebhookURLForbidden, field)
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if allowLoopbackForDev && addr.IsLoopback() && addr.Zone() == "" {
			return nil
		}
		if webhook.IsAlwaysDeniedInternalAddr(addr) {
			return fmt.Errorf("%w: %s resolves to a forbidden address", ErrWebhookURLForbidden, field)
		}
	}
	return nil
}

func normalizeTargetTimeout(sec int) int {
	if sec <= 0 {
		return model.DefaultRunbookTargetTimeoutSecs
	}
	if sec > model.MaxRunbookTargetTimeoutSeconds {
		return model.MaxRunbookTargetTimeoutSeconds
	}
	return sec
}

func validSafeSegment(s string) bool {
	return s != "" && model.RunbookAlnumSlugRegexp.MatchString(s) && !strings.Contains(s, "..") && !strings.Contains(s, "/") && !strings.Contains(s, `\`)
}

func validGitRefValue(s string) bool {
	if !model.RunbookGitRefRegexp.MatchString(s) {
		return false
	}
	if strings.Contains(s, "..") || strings.Contains(s, "//") || strings.Contains(s, "@{") ||
		strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".") {
		return false
	}
	return true
}
