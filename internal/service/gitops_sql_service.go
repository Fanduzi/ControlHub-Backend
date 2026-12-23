package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/sqllint"
)

// Controlled errors for GitOps SQL integrations, webhook intake, and revision adoption.
var (
	ErrGitOpsIntegrationNotFound       = errors.New("gitops sql integration not found")
	ErrGitOpsIntegrationConflict       = errors.New("gitops sql integration name or version conflict")
	ErrGitOpsIntegrationInUse          = errors.New("gitops sql integration has recorded revisions or deliveries and cannot be deleted; disable it instead")
	ErrGitOpsWebhookUnauthorized       = errors.New("invalid gitops sql webhook credentials or signature")
	ErrGitOpsWebhookRateLimited        = errors.New("gitops sql webhook rate limit exceeded")
	ErrGitOpsWebhookDeliveryConflict   = errors.New("gitops sql webhook deliveryId already recorded with a different payload")
	ErrGitOpsRevisionNotFound          = errors.New("gitops sql revision not found")
	ErrGitOpsRevisionInvalidTransition = errors.New("gitops sql revision cannot transition from its current status")
)

const (
	gitOpsWebhookFailedAuthLimitPerMin = 30
	gitOpsWebhookSuccessLimitPerMin    = 120
)

// GitOpsSQLSecretAAD returns the domain-separated Vault AAD for gitops_sql_integrations.secret_ciphertext.
func GitOpsSQLSecretAAD(integrationKey string) string {
	return "gitops-sql-secret:" + integrationKey
}

// GitOpsSQLStatusTokenAAD returns the domain-separated Vault AAD for gitops_sql_integrations.status_token_ciphertext.
func GitOpsSQLStatusTokenAAD(integrationKey string) string {
	return "gitops-sql-status-token:" + integrationKey
}

// GitOpsSQLRewrapRow carries encrypted secret fields for Vault #10 CAS rewrap.
type GitOpsSQLRewrapRow struct {
	ID                    uint64
	IntegrationKey        string
	SecretCiphertext      string
	SecretKeyID           string
	StatusTokenCiphertext string
	StatusTokenKeyID      string
}

// GitOpsSQLWebhookHeaders carries the inbound signature/delivery headers extracted by the HTTP layer.
type GitOpsSQLWebhookHeaders struct {
	DeliveryID       string
	GitHubSignature  string // X-Hub-Signature-256: sha256=<hex>
	GitLabToken      string // X-Gitlab-Token
	GenericSignature string // X-ControlHub-Signature-256: sha256=<hex>
	Authorization    string // Bearer <secret> (generic fallback)
}

// GitOpsSQLIngestInput carries validated immutable revision data to persist atomically with delivery + outbox.
type GitOpsSQLIngestInput struct {
	Integration   model.GitOpsSQLIntegrationRecord
	DeliveryID    string
	PayloadSHA256 string
	Payload       model.GitOpsSQLWebhookPayload
	SQLSHA256     string
	LintSummary   model.GitOpsSQLLintSummary
	ExternalAudit *model.SQLExecExternalAudit
	Now           time.Time
}

// GitOpsSQLAdoptInput carries validated human adoption parameters.
type GitOpsSQLAdoptInput struct {
	Actor        AuthenticatedUser
	RevisionID   uint64
	PipelineID   uint64
	Title        string
	Description  string
	ChangeType   string
	RiskLevel    string
	RollbackPlan *string
	Now          time.Time
}

// GitOpsSQLRepository persists Vault-sealed gitops_sql_integrations, deliveries, and revisions.
type GitOpsSQLRepository interface {
	ListGitOpsSQLIntegrations(ctx context.Context) ([]model.GitOpsSQLIntegration, error)
	GetGitOpsSQLIntegrationByID(ctx context.Context, id uint64) (*model.GitOpsSQLIntegrationRecord, error)
	GetGitOpsSQLIntegrationByKey(ctx context.Context, key string) (*model.GitOpsSQLIntegrationRecord, error)
	CreateGitOpsSQLIntegrationWithAudit(ctx context.Context, actorUserID uint64, rec model.GitOpsSQLIntegrationRecord, now time.Time) (model.GitOpsSQLIntegration, error)
	UpdateGitOpsSQLIntegrationWithAudit(
		ctx context.Context,
		actorUserID, id uint64,
		req model.GitOpsSQLIntegrationUpdateRequest,
		newStatusTokenCT *string,
		newStatusTokenKeyID *string,
		now time.Time,
	) (model.GitOpsSQLIntegration, error)
	RotateGitOpsSQLSecretWithAudit(
		ctx context.Context,
		actorUserID, id uint64,
		expectedVersion uint32,
		secretSHA256, secretCT, secretKeyID string,
		now time.Time,
	) (model.GitOpsSQLIntegration, error)
	DeleteGitOpsSQLIntegrationWithAudit(ctx context.Context, actorUserID, id uint64) error
	RewrapGitOpsSQLSecretsWithAudit(
		ctx context.Context,
		primaryKeyID string,
		actorUserID uint64,
		rewrapFn func(row GitOpsSQLRewrapRow) (secCT, secKeyID, tokCT, tokKeyID string, changed bool, err error),
	) (model.QueryCredentialSecretRewrapResult, error)
	IngestGitOpsWebhookTx(ctx context.Context, in GitOpsSQLIngestInput) (model.GitOpsSQLRevision, bool, error)
	UpdateGitOpsRevisionWritebackState(ctx context.Context, revisionID uint64, state string) error
	ListGitOpsSQLRevisions(ctx context.Context, status string, integrationID uint64, limit int) ([]model.GitOpsSQLRevision, error)
	GetGitOpsSQLRevisionByID(ctx context.Context, id uint64) (*model.GitOpsSQLRevision, error)
	RejectGitOpsSQLRevisionWithAudit(ctx context.Context, actorUserID, id uint64) (model.GitOpsSQLRevision, error)
	AdoptGitOpsSQLRevisionTx(ctx context.Context, in GitOpsSQLAdoptInput) (model.SQLRolloutRun, error)
}

// GitOpsSQLService manages Vault #10 GitOps SQL integrations, hardened webhook intake,
// optional SSRF-safe commit status writeback, and explicit scoped human adoption.
type GitOpsSQLService struct {
	repo           GitOpsSQLRepository
	rateLimiter    AlertIngestRateLimitStore
	keyring        *credvault.Keyring
	deltaScope     SQLExecDeltaScopeAuditor
	auditRules     SQLAuditRulePolicyResolver
	statusClient   GitOpsCommitStatusClient
	ssrfPolicy     netprobe.SSRFPolicy
	consoleBaseURL string
	allowHTTPTests bool
	clock          Clock
	onWebhook      func(provider, outcome string)
	onRollout      func(outcome string)
}

// NewGitOpsSQLService constructs a GitOpsSQLService.
func NewGitOpsSQLService(
	repo GitOpsSQLRepository,
	rateLimiter AlertIngestRateLimitStore,
	keyring *credvault.Keyring,
	deltaScope SQLExecDeltaScopeAuditor,
	clock Clock,
) *GitOpsSQLService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &GitOpsSQLService{
		repo:         repo,
		rateLimiter:  rateLimiter,
		keyring:      keyring,
		deltaScope:   deltaScope,
		statusClient: NewHardenedGitOpsStatusClient(5 * time.Second),
		clock:        clock,
	}
}

// WithStatusClient overrides commit status writeback for tests.
func (s *GitOpsSQLService) WithStatusClient(c GitOpsCommitStatusClient) *GitOpsSQLService {
	if s != nil && c != nil {
		s.statusClient = c
	}
	return s
}

// WithSSRFPolicy sets the dial-time SSRF policy used for commit status writeback.
func (s *GitOpsSQLService) WithSSRFPolicy(p netprobe.SSRFPolicy, allowHTTPTests bool) *GitOpsSQLService {
	if s != nil {
		s.ssrfPolicy = p
		s.allowHTTPTests = allowHTTPTests
	}
	return s
}

// WithConsoleBaseURL sets the optional Console base URL for commit status deep links.
func (s *GitOpsSQLService) WithConsoleBaseURL(baseURL string) *GitOpsSQLService {
	if s != nil {
		s.consoleBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	}
	return s
}

// WithMetricsObserver attaches a low-cardinality webhook outcome hook.
func (s *GitOpsSQLService) WithMetricsObserver(fn func(provider, outcome string)) *GitOpsSQLService {
	if s != nil {
		s.onWebhook = fn
	}
	return s
}

// WithRolloutMetricsObserver attaches a low-cardinality rollout run outcome hook
// emitted after a GitOps revision is adopted into a new rollout run.
func (s *GitOpsSQLService) WithRolloutMetricsObserver(fn func(outcome string)) *GitOpsSQLService {
	if s != nil {
		s.onRollout = fn
	}
	return s
}

// WithSQLAuditRuleService attaches the live SQL audit rule policy resolver (global scope).
func (s *GitOpsSQLService) WithSQLAuditRuleService(resolver SQLAuditRulePolicyResolver) *GitOpsSQLService {
	if s != nil {
		s.auditRules = resolver
	}
	return s
}

func (s *GitOpsSQLService) ListIntegrations(ctx context.Context, actor AuthenticatedUser) (model.GitOpsSQLIntegrationListResponse, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.GitOpsSQLIntegrationListResponse{}, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListGitOpsSQLIntegrations(ctx)
	if err != nil {
		return model.GitOpsSQLIntegrationListResponse{}, err
	}
	if items == nil {
		items = []model.GitOpsSQLIntegration{}
	}
	return model.GitOpsSQLIntegrationListResponse{Items: items}, nil
}

func (s *GitOpsSQLService) CreateIntegration(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.GitOpsSQLIntegrationCreateRequest,
) (model.GitOpsSQLIntegrationIssueResponse, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.GitOpsSQLIntegrationIssueResponse{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, errors.New("credential encryption keyring is required")
	}
	if err := req.Validate(); err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	repoFull, err := model.ValidateGitOpsRepoFullName(req.RepoFullName)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	rawPrefix := req.SQLPathPrefix
	if strings.TrimSpace(rawPrefix) == "" {
		rawPrefix = "migrations/"
	}
	normPrefix, err := model.ValidateGitOpsSQLPrefix(rawPrefix)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	var baseURLPtr *string
	if req.AllowedStatusAPIBaseURL != nil && strings.TrimSpace(*req.AllowedStatusAPIBaseURL) != "" {
		normURL, uErr := model.ValidateGitOpsStatusAPIBaseURL(*req.AllowedStatusAPIBaseURL)
		if uErr != nil {
			return model.GitOpsSQLIntegrationIssueResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, uErr)
		}
		baseURLPtr = &normURL
	}

	key, err := randomHexPrefixed("gitops_", 16)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, err
	}
	plainSecret, err := randomHexPrefixed("chgo_", 32)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, err
	}
	secSum := sha256.Sum256([]byte(plainSecret))
	secSHA := hex.EncodeToString(secSum[:])
	secCT, primaryKeyID, err := s.keyring.EncryptContext(ctx, GitOpsSQLSecretAAD(key), plainSecret)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, fmt.Errorf("encrypt gitops secret: %w", err)
	}

	var statusTokenCT *string
	var statusTokenKeyID string
	if req.StatusToken != nil && strings.TrimSpace(*req.StatusToken) != "" {
		ct, tKeyID, tErr := s.keyring.EncryptContext(ctx, GitOpsSQLStatusTokenAAD(key), strings.TrimSpace(*req.StatusToken))
		if tErr != nil {
			return model.GitOpsSQLIntegrationIssueResponse{}, fmt.Errorf("encrypt gitops status token: %w", tErr)
		}
		statusTokenCT = &ct
		statusTokenKeyID = tKeyID
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	rec := model.GitOpsSQLIntegrationRecord{
		GitOpsSQLIntegration: model.GitOpsSQLIntegration{
			Name:                    strings.TrimSpace(req.Name),
			IntegrationKey:          key,
			WebhookPath:             "/api/v1/gitops-sql-webhooks/" + key,
			Provider:                req.Provider,
			RepoFullName:            repoFull,
			SQLPathPrefix:           normPrefix,
			DefaultPipelineID:       req.DefaultPipelineID,
			DefaultTeamID:           req.DefaultTeamID,
			SecretKeyID:             primaryKeyID,
			HasStatusToken:          statusTokenCT != nil,
			StatusTokenKeyID:        statusTokenKeyID,
			AllowedStatusAPIBaseURL: baseURLPtr,
			Enabled:                 enabled,
			Version:                 1,
			CreatedByUserID:         actor.ID,
			RotatedAt:               now,
			CreatedAt:               now,
			UpdatedAt:               now,
		},
		SecretSHA256:          secSHA,
		SecretCiphertext:      secCT,
		StatusTokenCiphertext: statusTokenCT,
	}
	created, err := s.repo.CreateGitOpsSQLIntegrationWithAudit(ctx, actor.ID, rec, now)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, err
	}
	return model.GitOpsSQLIntegrationIssueResponse{
		Integration:   created,
		WebhookSecret: plainSecret,
	}, nil
}

func (s *GitOpsSQLService) UpdateIntegration(
	ctx context.Context,
	actor AuthenticatedUser,
	id uint64,
	req model.GitOpsSQLIntegrationUpdateRequest,
) (model.GitOpsSQLIntegration, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.GitOpsSQLIntegration{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	if err := req.Validate(); err != nil {
		return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	cur, err := s.repo.GetGitOpsSQLIntegrationByID(ctx, id)
	if err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	if cur.Version != req.ExpectedVersion {
		return model.GitOpsSQLIntegration{}, ErrGitOpsIntegrationConflict
	}
	if req.RepoFullName != nil {
		norm, rErr := model.ValidateGitOpsRepoFullName(*req.RepoFullName)
		if rErr != nil {
			return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, rErr)
		}
		req.RepoFullName = &norm
	}
	if req.SQLPathPrefix != nil {
		norm, pErr := model.ValidateGitOpsSQLPrefix(*req.SQLPathPrefix)
		if pErr != nil {
			return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, pErr)
		}
		req.SQLPathPrefix = &norm
	}
	if req.AllowedStatusAPIBaseURL != nil {
		norm, uErr := model.ValidateGitOpsStatusAPIBaseURL(*req.AllowedStatusAPIBaseURL)
		if uErr != nil {
			return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, uErr)
		}
		req.AllowedStatusAPIBaseURL = &norm
	}

	var newTokenCT, newTokenKeyID *string
	if req.StatusToken != nil && strings.TrimSpace(*req.StatusToken) != "" {
		if s.keyring == nil {
			return model.GitOpsSQLIntegration{}, errors.New("credential encryption keyring is required")
		}
		ct, kid, cErr := s.keyring.EncryptContext(ctx, GitOpsSQLStatusTokenAAD(cur.IntegrationKey), strings.TrimSpace(*req.StatusToken))
		if cErr != nil {
			return model.GitOpsSQLIntegration{}, fmt.Errorf("encrypt gitops status token: %w", cErr)
		}
		newTokenCT = &ct
		newTokenKeyID = &kid
	}
	return s.repo.UpdateGitOpsSQLIntegrationWithAudit(ctx, actor.ID, id, req, newTokenCT, newTokenKeyID, s.clock.Now().UTC().Truncate(time.Microsecond))
}

func (s *GitOpsSQLService) RotateSecret(
	ctx context.Context,
	actor AuthenticatedUser,
	id uint64,
	req model.GitOpsSQLRotateSecretRequest,
) (model.GitOpsSQLIntegrationIssueResponse, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.GitOpsSQLIntegrationIssueResponse{}, ErrQueryCredentialForbidden
	}
	if id == 0 || req.ExpectedVersion == 0 {
		return model.GitOpsSQLIntegrationIssueResponse{}, fmt.Errorf("%w: id and expectedVersion must be positive", ErrValidationFailed)
	}
	if s.keyring == nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, errors.New("credential encryption keyring is required")
	}
	cur, err := s.repo.GetGitOpsSQLIntegrationByID(ctx, id)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, err
	}
	if cur.Version != req.ExpectedVersion {
		return model.GitOpsSQLIntegrationIssueResponse{}, ErrGitOpsIntegrationConflict
	}
	plainSecret, err := randomHexPrefixed("chgo_", 32)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, err
	}
	secSum := sha256.Sum256([]byte(plainSecret))
	secSHA := hex.EncodeToString(secSum[:])
	secCT, secKeyID, err := s.keyring.EncryptContext(ctx, GitOpsSQLSecretAAD(cur.IntegrationKey), plainSecret)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, fmt.Errorf("encrypt rotated gitops secret: %w", err)
	}
	updated, err := s.repo.RotateGitOpsSQLSecretWithAudit(
		ctx, actor.ID, id, req.ExpectedVersion, secSHA, secCT, secKeyID, s.clock.Now().UTC().Truncate(time.Microsecond),
	)
	if err != nil {
		return model.GitOpsSQLIntegrationIssueResponse{}, err
	}
	return model.GitOpsSQLIntegrationIssueResponse{
		Integration:   updated,
		WebhookSecret: plainSecret,
	}, nil
}

func (s *GitOpsSQLService) DeleteIntegration(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteGitOpsSQLIntegrationWithAudit(ctx, actor.ID, id)
}

func (s *GitOpsSQLService) RewrapAll(ctx context.Context, actor AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.QueryCredentialSecretRewrapResult{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.QueryCredentialSecretRewrapResult{}, errors.New("credential encryption keyring is required")
	}
	primaryKeyID := s.keyring.PrimaryKeyID()
	return s.repo.RewrapGitOpsSQLSecretsWithAudit(ctx, primaryKeyID, actor.ID, func(row GitOpsSQLRewrapRow) (string, string, string, string, bool, error) {
		return RewrapGitOpsSQLRowContext(ctx, s.keyring, row)
	})
}

// RewrapGitOpsSQLRowContext re-encrypts both secret_ciphertext and optional status_token_ciphertext onto primaryKeyID.
func RewrapGitOpsSQLRowContext(
	ctx context.Context,
	keyring *credvault.Keyring,
	row GitOpsSQLRewrapRow,
) (secCT, secKeyID, tokCT, tokKeyID string, changed bool, err error) {
	primaryKeyID := keyring.PrimaryKeyID()
	secCT, secKeyID = row.SecretCiphertext, row.SecretKeyID
	tokCT, tokKeyID = row.StatusTokenCiphertext, row.StatusTokenKeyID

	newSec, secRewrapped, sErr := keyring.RewrapContext(ctx, GitOpsSQLSecretAAD(row.IntegrationKey), row.SecretCiphertext)
	if sErr != nil {
		return "", "", "", "", false, fmt.Errorf("rewrap gitops_sql_integrations %d secret: failed to decrypt or re-encrypt", row.ID)
	}
	if secRewrapped || row.SecretKeyID != primaryKeyID {
		secCT = newSec
		secKeyID = primaryKeyID
		changed = true
	}
	if row.StatusTokenCiphertext != "" {
		newTok, tokRewrapped, tErr := keyring.RewrapContext(ctx, GitOpsSQLStatusTokenAAD(row.IntegrationKey), row.StatusTokenCiphertext)
		if tErr != nil {
			return "", "", "", "", false, fmt.Errorf("rewrap gitops_sql_integrations %d status token: failed to decrypt or re-encrypt", row.ID)
		}
		if tokRewrapped || row.StatusTokenKeyID != primaryKeyID {
			tokCT = newTok
			tokKeyID = primaryKeyID
			changed = true
		}
	}
	return secCT, secKeyID, tokCT, tokKeyID, changed, nil
}

// ProcessWebhook verifies constant-time signatures, rate limits, envelope fields,
// runs pure-Go SQL lint (+ optional DeltaScope audit), records delivery + immutable
// revision + sanitized outbox event, and optionally posts commit status writeback.
func (s *GitOpsSQLService) ProcessWebhook(
	ctx context.Context,
	clientIP string,
	integrationKey string,
	headers GitOpsSQLWebhookHeaders,
	rawBody []byte,
) (res model.GitOpsSQLWebhookReceiptResponse, retErr error) {
	provider := model.GitOpsSQLProviderGeneric
	defer func() {
		if s == nil || s.onWebhook == nil {
			return
		}
		switch {
		case retErr == nil:
			if res.Duplicate {
				s.onWebhook(provider, "duplicate")
			} else {
				s.onWebhook(provider, "ingested")
			}
		case errors.Is(retErr, ErrGitOpsWebhookUnauthorized):
			s.onWebhook(provider, "unauthorized")
		case errors.Is(retErr, ErrGitOpsWebhookRateLimited):
			s.onWebhook(provider, "rate_limited")
		case errors.Is(retErr, ErrGitOpsWebhookDeliveryConflict):
			s.onWebhook(provider, "conflict")
		default:
			s.onWebhook(provider, "rejected")
		}
	}()

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	checkFailLimit := func(knownKey bool) error {
		if s.rateLimiter == nil {
			return ErrGitOpsWebhookUnauthorized
		}
		ipKey := prefixedIPRateLimitKey("gitopsfailip:", clientIP)
		if ok, err := s.rateLimiter.CheckAlertIngestBucket(ctx, ipKey, gitOpsWebhookFailedAuthLimitPerMin, time.Minute, now); err == nil && !ok {
			return ErrGitOpsWebhookRateLimited
		}
		if knownKey {
			pairKey := prefixedPairRateLimitKey("gitopsfail:", clientIP, integrationKey)
			if ok, err := s.rateLimiter.CheckAlertIngestBucket(ctx, pairKey, gitOpsWebhookFailedAuthLimitPerMin, time.Minute, now); err == nil && !ok {
				return ErrGitOpsWebhookRateLimited
			}
		}
		return ErrGitOpsWebhookUnauthorized
	}

	trimmedKey := strings.TrimSpace(integrationKey)
	if trimmedKey == "" || len(trimmedKey) > 64 || !isASCIIKeyToken(trimmedKey) {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return res, checkFailLimit(false)
	}
	rec, err := s.repo.GetGitOpsSQLIntegrationByKey(ctx, trimmedKey)
	if err != nil {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		if errors.Is(err, ErrGitOpsIntegrationNotFound) {
			return res, checkFailLimit(false)
		}
		return res, err
	}
	provider = rec.Provider
	if !rec.Enabled || s.keyring == nil {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return res, checkFailLimit(true)
	}
	plainSecret, err := s.keyring.DecryptContext(ctx, GitOpsSQLSecretAAD(rec.IntegrationKey), rec.SecretCiphertext)
	if err != nil || plainSecret == "" {
		return res, ErrGitOpsWebhookUnauthorized
	}
	if !verifyGitOpsWebhookAuth(rec.Provider, plainSecret, headers, rawBody) {
		return res, checkFailLimit(true)
	}

	if s.rateLimiter != nil {
		okKey := fmt.Sprintf("gitopsok:%d", rec.ID)
		if ok, rlErr := s.rateLimiter.CheckAlertIngestBucket(ctx, okKey, gitOpsWebhookSuccessLimitPerMin, time.Minute, now); rlErr == nil && !ok {
			return res, ErrGitOpsWebhookRateLimited
		}
	}

	deliveryID := strings.TrimSpace(headers.DeliveryID)
	if deliveryID == "" || len(deliveryID) > 128 || !isPrintableASCIINoSpace(deliveryID) {
		return res, fmt.Errorf("%w: X-GitOps-Delivery / X-GitHub-Delivery header must be 1..128 printable ASCII characters", ErrValidationFailed)
	}

	var payload model.GitOpsSQLWebhookPayload
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		return res, fmt.Errorf("%w: invalid JSON payload", ErrValidationFailed)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return res, fmt.Errorf("%w: trailing JSON data", ErrValidationFailed)
	}
	if err := payload.Validate(rec.RepoFullName, rec.SQLPathPrefix); err != nil {
		return res, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	payload.CommitSHA = strings.ToLower(strings.TrimSpace(payload.CommitSHA))

	// Always compute canonical SQL SHA-256 server-side and reject caller mismatch.
	sqlSum := sha256.Sum256([]byte(payload.SQL))
	sqlSHA := hex.EncodeToString(sqlSum[:])
	if payload.SQLSHA256 != "" && !strings.EqualFold(payload.SQLSHA256, sqlSHA) {
		return res, fmt.Errorf("%w: sqlSha256 does not match submitted sql bytes", ErrValidationFailed)
	}

	bodySum := sha256.Sum256(rawBody)
	payloadSHA := hex.EncodeToString(bodySum[:])

	// Pure-Go deterministic SQL lint (using live global SQL audit rules when wired) + optional DeltaScope Server audit (zero DB writes).
	policy := sqllint.DefaultEffectivePolicy()
	if s.auditRules != nil {
		if resolvedPolicy, pErr := s.auditRules.ResolveEffectivePolicy(ctx, 0); pErr == nil {
			policy = resolvedPolicy
		} else {
			return res, pErr
		}
	}
	lintRes, lErr := sqllint.LintWithPolicy(payload.SQLDialect, payload.SQL, policy)
	summary := model.GitOpsSQLLintSummary{
		Dialect: payload.SQLDialect,
	}
	if lErr != nil {
		summary.HasErrors = true
	} else {
		summary.StatementCount = lintRes.StatementCount
		if len(lintRes.Findings) > 0 {
			capFindings := len(lintRes.Findings)
			if capFindings > sqllint.MaxSQLPrecheckFindings {
				capFindings = sqllint.MaxSQLPrecheckFindings
			}
			summary.Findings = make([]model.GitOpsSQLLintFinding, 0, capFindings)
		}
		for i, f := range lintRes.Findings {
			if f.RuleCode == sqllint.RuleSQLParseError {
				summary.HasErrors = true
			}
			switch f.Severity {
			case sqllint.SeverityCritical:
				summary.CriticalCount++
			case sqllint.SeverityHigh, sqllint.SeverityMedium:
				summary.WarningCount++
			default:
				summary.InfoCount++
			}
			if i < sqllint.MaxSQLPrecheckFindings {
				summary.Findings = append(summary.Findings, model.GitOpsSQLLintFinding{
					RuleCode:       f.RuleCode,
					Severity:       f.Severity,
					StatementIndex: f.StatementIndex,
					Message:        f.Message,
					Suggestion:     f.Suggestion,
				})
			}
		}
		if lintRes.HasCriticalFindings || summary.CriticalCount > 0 || summary.StatementCount == 0 {
			summary.HasErrors = true
		}
	}
	var extAudit *model.SQLExecExternalAudit
	if s.deltaScope != nil {
		extAudit = s.deltaScope.Audit(ctx, payload.SQL, payload.SQLDialect, "", "")
		if extAudit != nil && extAudit.Verdict == "reject" {
			summary.HasErrors = true
		}
	}

	rev, duplicate, err := s.repo.IngestGitOpsWebhookTx(ctx, GitOpsSQLIngestInput{
		Integration:   *rec,
		DeliveryID:    deliveryID,
		PayloadSHA256: payloadSHA,
		Payload:       payload,
		SQLSHA256:     sqlSHA,
		LintSummary:   summary,
		ExternalAudit: extAudit,
		Now:           now,
	})
	if err != nil {
		return res, err
	}

	writebackState := rev.StatusWritebackState
	if !duplicate && rec.StatusTokenCiphertext != nil && strings.TrimSpace(*rec.StatusTokenCiphertext) != "" && s.statusClient != nil {
		tok, tErr := s.keyring.DecryptContext(ctx, GitOpsSQLStatusTokenAAD(rec.IntegrationKey), *rec.StatusTokenCiphertext)
		if tErr == nil && tok != "" {
			stateStr := "success"
			if summary.HasErrors {
				stateStr = "failure"
			}
			desc := fmt.Sprintf("ControlHub SQL lint: %d statements, %d critical, %d warnings", summary.StatementCount, summary.CriticalCount, summary.WarningCount)
			targetURL := ""
			if s.consoleBaseURL != "" {
				targetURL = fmt.Sprintf("%s/settings/gitops-sql?revisionId=%d", s.consoleBaseURL, rev.ID)
			}
			baseURL := ""
			if rec.AllowedStatusAPIBaseURL != nil {
				baseURL = *rec.AllowedStatusAPIBaseURL
			}
			wbErr := s.statusClient.PostCommitStatus(ctx, GitOpsCommitStatusInput{
				Provider:       rec.Provider,
				BaseURL:        baseURL,
				StatusToken:    tok,
				RepoFullName:   rev.GitRepo,
				CommitSHA:      rev.GitCommitSHA,
				State:          stateStr,
				Description:    desc,
				TargetURL:      targetURL,
				ContextLabel:   "controlhub/sql-lint",
				SSRFPolicy:     s.ssrfPolicy,
				AllowHTTPTests: s.allowHTTPTests,
			})
			if wbErr != nil {
				writebackState = model.GitOpsStatusWritebackFailed
			} else {
				writebackState = model.GitOpsStatusWritebackSucceeded
			}
			_ = s.repo.UpdateGitOpsRevisionWritebackState(ctx, rev.ID, writebackState)
		}
	}

	return model.GitOpsSQLWebhookReceiptResponse{
		RevisionID:           rev.ID,
		RevisionKey:          rev.RevisionKey,
		Duplicate:            duplicate,
		SQLSHA256:            rev.SQLSHA256,
		LintSummary:          rev.LintSummary,
		StatusWritebackState: writebackState,
		ConsolePath:          fmt.Sprintf("/settings/gitops-sql?revisionId=%d", rev.ID),
	}, nil
}

func verifyGitOpsWebhookAuth(provider, secret string, h GitOpsSQLWebhookHeaders, rawBody []byte) bool {
	switch provider {
	case model.GitOpsSQLProviderGitHubActions:
		return verifyHMACSHA256Header(secret, h.GitHubSignature, rawBody)
	case model.GitOpsSQLProviderGitLabCI:
		return subtle.ConstantTimeCompare([]byte(h.GitLabToken), []byte(secret)) == 1
	case model.GitOpsSQLProviderGeneric:
		if strings.TrimSpace(h.GenericSignature) != "" {
			return verifyHMACSHA256Header(secret, h.GenericSignature, rawBody)
		}
		if strings.HasPrefix(h.Authorization, "Bearer ") {
			tok := strings.TrimSpace(strings.TrimPrefix(h.Authorization, "Bearer "))
			return subtle.ConstantTimeCompare([]byte(tok), []byte(secret)) == 1
		}
		return false
	default:
		return false
	}
}

func verifyHMACSHA256Header(secret, header string, rawBody []byte) bool {
	trimmed := strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(trimmed), "sha256=") {
		return false
	}
	sigHex := strings.ToLower(strings.TrimSpace(trimmed[len("sha256="):]))
	sigBytes, err := hex.DecodeString(sigHex)
	if err != nil || len(sigBytes) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(rawBody)
	expected := mac.Sum(nil)
	return subtle.ConstantTimeCompare(sigBytes, expected) == 1
}

func (s *GitOpsSQLService) ListRevisions(ctx context.Context, actor AuthenticatedUser, status string, integrationID uint64, limit int) (model.GitOpsSQLRevisionListResponse, error) {
	if actor.ID == 0 {
		return model.GitOpsSQLRevisionListResponse{}, ErrQueryCredentialForbidden
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	items, err := s.repo.ListGitOpsSQLRevisions(ctx, strings.TrimSpace(status), integrationID, limit)
	if err != nil {
		return model.GitOpsSQLRevisionListResponse{}, err
	}
	if items == nil {
		items = []model.GitOpsSQLRevision{}
	}
	return model.GitOpsSQLRevisionListResponse{Items: items}, nil
}

func (s *GitOpsSQLService) GetRevision(ctx context.Context, actor AuthenticatedUser, id uint64) (model.GitOpsSQLRevision, error) {
	if actor.ID == 0 {
		return model.GitOpsSQLRevision{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.GitOpsSQLRevision{}, fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	rev, err := s.repo.GetGitOpsSQLRevisionByID(ctx, id)
	if err != nil {
		return model.GitOpsSQLRevision{}, err
	}
	return *rev, nil
}

func (s *GitOpsSQLService) RejectRevision(ctx context.Context, actor AuthenticatedUser, id uint64) (model.GitOpsSQLRevision, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.GitOpsSQLRevision{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.GitOpsSQLRevision{}, fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	return s.repo.RejectGitOpsSQLRevisionWithAudit(ctx, actor.ID, id)
}

func (s *GitOpsSQLService) AdoptRevision(
	ctx context.Context,
	actor AuthenticatedUser,
	id uint64,
	req model.GitOpsSQLAdoptRequest,
) (model.SQLRolloutRun, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	if err := req.Validate(); err != nil {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	rev, err := s.repo.GetGitOpsSQLRevisionByID(ctx, id)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if rev.Status != model.GitOpsSQLRevisionPendingAdoption {
		return model.SQLRolloutRun{}, ErrGitOpsRevisionInvalidTransition
	}
	var pipelineID uint64
	if req.PipelineID != nil {
		pipelineID = *req.PipelineID
	} else if rev.DefaultPipelineID != nil {
		pipelineID = *rev.DefaultPipelineID
	} else {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: pipelineId is required when revision has no defaultPipelineId", ErrValidationFailed)
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("GitOps %s (%s)", rev.GitFilePath, rev.GitCommitSHA[:8])
		if rs := []rune(title); len(rs) > model.MaxSQLRolloutTitleRunes {
			title = string(rs[:model.MaxSQLRolloutTitleRunes])
		}
	}
	desc := strings.TrimSpace(req.Description)
	if desc == "" {
		desc = fmt.Sprintf("Adopted from GitOps revision %s (%s@%s)", rev.RevisionKey, rev.GitRepo, rev.GitCommitSHA[:8])
	}
	risk := strings.TrimSpace(req.RiskLevel)
	if risk == "" {
		risk = model.ChangeRiskMedium
	}
	run, err := s.repo.AdoptGitOpsSQLRevisionTx(ctx, GitOpsSQLAdoptInput{
		Actor:        actor,
		RevisionID:   id,
		PipelineID:   pipelineID,
		Title:        title,
		Description:  desc,
		ChangeType:   req.ChangeType,
		RiskLevel:    risk,
		RollbackPlan: req.RollbackPlan,
		Now:          s.clock.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if s.onRollout != nil {
		s.onRollout("created")
	}
	return run, nil
}

func isPrintableASCIINoSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7E {
			return false
		}
	}
	return true
}

func isASCIIKeyToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func randomHexPrefixed(prefix string, numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random bytes: %w", err)
	}
	return prefix + hex.EncodeToString(b), nil
}
