package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

// DBDDLRunnerService manages pull-based external DDL runner registrations
// (Operator Session + Global Admin ONLY) and authenticates/orchestrates the
// pull-mode /ddl-runner/... protocol (strictly isolated from Operator JWT and chmp_*).
type DBDDLRunnerService struct {
	repo                   DBDDLRunnerRepository
	keyring                *credvault.Keyring
	clock                  Clock
	leaseTTL               time.Duration
	binlogServerAuthToken  string
	binlogServerAuthHeader string
	metrics                SQLExecMetricsObserver
}

// NewDBDDLRunnerService constructs a DBDDLRunnerService.
func NewDBDDLRunnerService(
	repo DBDDLRunnerRepository,
	keyring *credvault.Keyring,
	clock Clock,
) *DBDDLRunnerService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &DBDDLRunnerService{
		repo:     repo,
		keyring:  keyring,
		clock:    clock,
		leaseTTL: defaultSQLExecLeaseTTL,
	}
}

// WithBinlogServerAuth wires server-side-only BinlogServer credentials delivered
// ephemerally to authorized claiming runners for purged-binlog flashback fallback.
func (s *DBDDLRunnerService) WithBinlogServerAuth(token, header string) *DBDDLRunnerService {
	if s != nil {
		s.binlogServerAuthToken = strings.TrimSpace(token)
		s.binlogServerAuthHeader = strings.TrimSpace(header)
		if s.binlogServerAuthHeader == "" {
			s.binlogServerAuthHeader = "Authorization"
		}
	}
	return s
}

// WithLeaseTTL overrides the default 90s runner lease TTL for tests.
func (s *DBDDLRunnerService) WithLeaseTTL(d time.Duration) *DBDDLRunnerService {
	if s != nil && d > 0 {
		s.leaseTTL = d
	}
	return s
}

// WithMetricsObserver wires zero-DB-scrape DDL runner & execution metrics observation.
func (s *DBDDLRunnerService) WithMetricsObserver(obs SQLExecMetricsObserver) *DBDDLRunnerService {
	if s != nil {
		s.metrics = obs
	}
	return s
}

// ListRunners returns non-secret metadata for all registered DDL runners (Global Admin only).
func (s *DBDDLRunnerService) ListRunners(ctx context.Context, actor AuthenticatedUser) (model.DBDDLRunnerListResponse, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDDLRunnerListResponse{}, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListRunners(ctx)
	if err != nil {
		return model.DBDDLRunnerListResponse{}, err
	}
	if items == nil {
		items = []model.DBDDLRunner{}
	}
	return model.DBDDLRunnerListResponse{Items: items}, nil
}

// CreateRunner registers a pull-mode DDL runner and returns its chdr_<64-hex>
// bearer token ONCE. Only the SHA-256 hash is persisted.
func (s *DBDDLRunnerService) CreateRunner(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.DBDDLRunnerCreateRequest,
) (model.DBDDLRunnerIssueResponse, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDDLRunnerIssueResponse{}, ErrQueryCredentialForbidden
	}
	name, err := model.ValidatePlainTextInput("name", req.Name, 1, model.MaxDDLRunnerNameLen, false)
	if err != nil {
		return model.DBDDLRunnerIssueResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if req.ScopeEnvironmentID != nil && *req.ScopeEnvironmentID == 0 {
		return model.DBDDLRunnerIssueResponse{}, fmt.Errorf("%w: scopeEnvironmentId must be positive", ErrValidationFailed)
	}
	resourceIDs, err := model.ValidateDDLRunnerAllowedResourceIDs(req.AllowedResourceIDs)
	if err != nil {
		return model.DBDDLRunnerIssueResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	modes, err := model.ValidateDDLRunnerAllowedModes(req.AllowedModes)
	if err != nil {
		return model.DBDDLRunnerIssueResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	digest, err := model.ValidateDDLRunnerImageDigest(req.PinnedImageDigest)
	if err != nil {
		return model.DBDDLRunnerIssueResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := s.repo.VerifyRunnerScopeAndResources(ctx, req.ScopeEnvironmentID, resourceIDs); err != nil {
		return model.DBDDLRunnerIssueResponse{}, err
	}

	rawToken, tokenHash, err := generateDDLRunnerToken()
	if err != nil {
		return model.DBDDLRunnerIssueResponse{}, errors.New("failed to generate DDL runner bearer token")
	}

	rec := model.DBDDLRunnerRecord{
		DBDDLRunner: model.DBDDLRunner{
			Name:               name,
			ScopeEnvironmentID: req.ScopeEnvironmentID,
			AllowedResourceIDs: resourceIDs,
			AllowedModes:       modes,
			PinnedImageDigest:  digest,
			Status:             model.DDLRunnerStatusActive,
			CreatedByUserID:    actor.ID,
		},
		TokenHash: tokenHash,
	}
	created, err := s.repo.CreateRunnerWithAudit(ctx, actor.ID, rec, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return model.DBDDLRunnerIssueResponse{}, err
	}
	return model.DBDDLRunnerIssueResponse{
		Runner: created,
		Token:  rawToken,
	}, nil
}

// UpdateRunner updates runner status, allowlists, or pinned image digest under optimistic version control.
func (s *DBDDLRunnerService) UpdateRunner(
	ctx context.Context,
	actor AuthenticatedUser,
	id uint64,
	req model.DBDDLRunnerUpdateRequest,
) (model.DBDDLRunner, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDDLRunner{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DBDDLRunner{}, fmt.Errorf("%w: runner id must be positive", ErrValidationFailed)
	}
	if req.Status == nil && req.AllowedResourceIDs == nil && req.AllowedModes == nil && req.PinnedImageDigest == nil {
		return model.DBDDLRunner{}, fmt.Errorf("%w: at least one updatable field must be provided", ErrValidationFailed)
	}

	cur, err := s.repo.GetRunnerByID(ctx, id)
	if err != nil {
		return model.DBDDLRunner{}, err
	}

	status := cur.Status
	if req.Status != nil {
		v, vErr := model.ValidateDDLRunnerStatus(*req.Status)
		if vErr != nil {
			return model.DBDDLRunner{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		status = v
	}

	resourceIDs := cur.AllowedResourceIDs
	if req.AllowedResourceIDs != nil {
		v, vErr := model.ValidateDDLRunnerAllowedResourceIDs(*req.AllowedResourceIDs)
		if vErr != nil {
			return model.DBDDLRunner{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		if err := s.repo.VerifyRunnerScopeAndResources(ctx, cur.ScopeEnvironmentID, v); err != nil {
			return model.DBDDLRunner{}, err
		}
		resourceIDs = v
	}

	modes := cur.AllowedModes
	if req.AllowedModes != nil {
		v, vErr := model.ValidateDDLRunnerAllowedModes(*req.AllowedModes)
		if vErr != nil {
			return model.DBDDLRunner{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		modes = v
	}

	digest := cur.PinnedImageDigest
	if req.PinnedImageDigest != nil {
		v, vErr := model.ValidateDDLRunnerImageDigest(*req.PinnedImageDigest)
		if vErr != nil {
			return model.DBDDLRunner{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		digest = v
	}

	return s.repo.UpdateRunnerWithAudit(ctx, actor.ID, id, DBDDLRunnerUpdateInput{
		Status:             status,
		AllowedResourceIDs: resourceIDs,
		AllowedModes:       modes,
		PinnedImageDigest:  digest,
		LoadedVersion:      cur.Version,
		ExpectedVersion:    req.ExpectedVersion,
		Now:                s.clock.Now().UTC().Truncate(time.Microsecond),
	})
}

// RotateToken rotates a runner's chdr_<64-hex> token, moving the prior hash to
// previous_token_hash for a bounded grace window (1..60 minutes, default 15).
func (s *DBDDLRunnerService) RotateToken(
	ctx context.Context,
	actor AuthenticatedUser,
	id uint64,
	req model.DBDDLRunnerRotateTokenRequest,
) (model.DBDDLRunnerIssueResponse, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDDLRunnerIssueResponse{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DBDDLRunnerIssueResponse{}, fmt.Errorf("%w: runner id must be positive", ErrValidationFailed)
	}
	grace := model.DefaultDDLRunnerTokenGraceMinutes
	if req.GraceMinutes != nil {
		if *req.GraceMinutes < model.MinDDLRunnerTokenGraceMinutes || *req.GraceMinutes > model.MaxDDLRunnerTokenGraceMinutes {
			return model.DBDDLRunnerIssueResponse{}, fmt.Errorf("%w: graceMinutes must be between %d and %d", ErrValidationFailed, model.MinDDLRunnerTokenGraceMinutes, model.MaxDDLRunnerTokenGraceMinutes)
		}
		grace = *req.GraceMinutes
	}

	rawToken, tokenHash, err := generateDDLRunnerToken()
	if err != nil {
		return model.DBDDLRunnerIssueResponse{}, errors.New("failed to generate DDL runner bearer token")
	}

	updated, prevExp, err := s.repo.RotateRunnerTokenWithAudit(ctx, actor.ID, id, tokenHash, grace, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return model.DBDDLRunnerIssueResponse{}, err
	}
	return model.DBDDLRunnerIssueResponse{
		Runner:                 updated,
		Token:                  rawToken,
		PreviousTokenExpiresAt: prevExp,
	}, nil
}

// DeleteRunner deletes an unreferenced runner (409 db_ddl_runner_in_use if referenced).
func (s *DBDDLRunnerService) DeleteRunner(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if !isGlobalAdminUser(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: runner id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteRunnerWithAudit(ctx, actor.ID, id)
}

// AuthenticateRunner verifies a chdr_<64-hex> bearer token via constant-time
// SHA-256 comparison against active token_hash or non-expired previous_token_hash,
// rejects revoked runners, and enforces pinned_image_digest matching when set.
func (s *DBDDLRunnerService) AuthenticateRunner(ctx context.Context, rawToken, presentedDigest string) (model.DBDDLRunner, error) {
	token := strings.TrimSpace(rawToken)
	if !model.IsValidDDLRunnerToken(token) {
		return model.DBDDLRunner{}, ErrDDLRunnerUnauthorized
	}
	tokenHash := hashDDLRunnerToken(token)
	rec, err := s.repo.AuthenticateRunnerTokenHash(ctx, tokenHash)
	if err != nil || rec == nil {
		return model.DBDDLRunner{}, ErrDDLRunnerUnauthorized
	}
	if rec.Status == model.DDLRunnerStatusRevoked {
		return model.DBDDLRunner{}, ErrDDLRunnerUnauthorized
	}

	// Defense-in-depth constant-time verification in Go over active/previous hash.
	matchedActive := subtle.ConstantTimeCompare([]byte(rec.TokenHash), []byte(tokenHash)) == 1
	matchedPrev := false
	if rec.PreviousTokenHash != nil && rec.PreviousTokenExpiresAt != nil && rec.PreviousTokenExpiresAt.After(s.clock.Now().UTC()) {
		matchedPrev = subtle.ConstantTimeCompare([]byte(*rec.PreviousTokenHash), []byte(tokenHash)) == 1
	}
	if !matchedActive && !matchedPrev {
		return model.DBDDLRunner{}, ErrDDLRunnerUnauthorized
	}

	if pinned := strings.TrimSpace(rec.PinnedImageDigest); pinned != "" {
		if subtle.ConstantTimeCompare([]byte(pinned), []byte(strings.TrimSpace(presentedDigest))) != 1 {
			return model.DBDDLRunner{}, ErrDDLRunnerDigestMismatch
		}
	}
	return rec.DBDDLRunner, nil
}

// RecordHeartbeat updates last_heartbeat_at and sanitized tool versions for an authenticated runner.
func (s *DBDDLRunnerService) RecordHeartbeat(
	ctx context.Context,
	runner model.DBDDLRunner,
	req model.DDLRunnerHeartbeatRequest,
) (model.DDLRunnerHeartbeatResponse, error) {
	tv := model.DBDDLRunnerToolVersions{
		RunnerVersion:    sanitizeRunnerShortASCII(req.RunnerVersion, 64),
		GhOstVersion:     sanitizeRunnerShortASCII(req.GhOstVersion, 64),
		BinlogVizVersion: sanitizeRunnerShortASCII(req.BinlogVizVersion, 64),
		PgRepackVersion:  sanitizeRunnerShortASCII(req.PgRepackVersion, 64),
		ImageDigest:      sanitizeRunnerShortASCII(req.ImageDigest, model.MaxDDLRunnerImageDigestLen),
	}
	raw, err := json.Marshal(tv)
	if err != nil {
		return model.DDLRunnerHeartbeatResponse{}, err
	}
	resp, err := s.repo.RecordRunnerHeartbeat(ctx, runner.ID, raw)
	if err != nil {
		if s.metrics != nil {
			if errors.Is(err, ErrDDLRunnerUnauthorized) || errors.Is(err, ErrDDLRunnerDigestMismatch) {
				s.metrics.RecordDDLRunnerHeartbeat("rejected")
			} else {
				s.metrics.RecordDDLRunnerHeartbeat("error")
			}
		}
		return model.DDLRunnerHeartbeatResponse{}, err
	}
	if s.metrics != nil {
		s.metrics.RecordDDLRunnerHeartbeat("ok")
	}
	return resp, nil
}

// ClaimJob claims at most one eligible queued job for an active runner and
// unseals the target execution DSN strictly in-memory for the response.
func (s *DBDDLRunnerService) ClaimJob(ctx context.Context, runner model.DBDDLRunner) (model.DDLRunnerClaimedJob, error) {
	if runner.Status != model.DDLRunnerStatusActive {
		if s.metrics != nil {
			s.metrics.RecordDDLRunnerClaim("none", "empty")
		}
		return model.DDLRunnerClaimedJob{Claimed: false}, nil
	}
	if s.keyring == nil {
		if s.metrics != nil {
			s.metrics.RecordDDLRunnerClaim("none", "rejected")
		}
		return model.DDLRunnerClaimedJob{}, errors.New("credential vault keyring is not configured")
	}

	claimed, err := s.repo.ClaimNextRunnerJob(ctx, runner, s.leaseTTL)
	if err != nil {
		if s.metrics != nil {
			s.metrics.RecordDDLRunnerClaim("none", "rejected")
		}
		return model.DDLRunnerClaimedJob{}, err
	}
	if claimed == nil {
		if s.metrics != nil {
			s.metrics.RecordDDLRunnerClaim("none", "empty")
		}
		return model.DDLRunnerClaimedJob{Claimed: false}, nil
	}

	rawDSN, err := s.keyring.DecryptContext(ctx, DBExecCredentialAAD(claimed.CredentialSecretRef), claimed.CredentialDSNCiphertext)
	if err != nil {
		if s.metrics != nil {
			s.metrics.RecordDDLRunnerClaim(claimed.JobKind, "rejected")
		}
		return model.DDLRunnerClaimedJob{}, errors.New("failed to unseal target execution credential")
	}

	stepCopy := claimed.Step
	boundsCopy := claimed.Bounds
	expCopy := claimed.LeaseExpiresAt.UTC()
	out := model.DDLRunnerClaimedJob{
		Claimed:                     true,
		JobKind:                     claimed.JobKind,
		ExecutionID:                 claimed.ExecutionID,
		ExecutionKey:                claimed.ExecutionKey,
		ChangeRequestID:             claimed.ChangeRequestID,
		LeaseToken:                  claimed.LeaseToken,
		AttemptEpoch:                claimed.AttemptEpoch,
		LeaseExpiresAt:              &expCopy,
		TargetResourceID:            claimed.TargetResourceID,
		TargetEnvironmentTier:       claimed.TargetEnvironmentTier,
		Engine:                      claimed.Engine,
		ServerFlavor:                claimed.ServerFlavor,
		DatabaseName:                claimed.DatabaseName,
		SchemaName:                  claimed.SchemaName,
		TableName:                   claimed.TableName,
		TargetHost:                  claimed.TargetHost,
		TargetPort:                  claimed.TargetPort,
		TargetDSN:                   rawDSN,
		Step:                        &stepCopy,
		Bounds:                      &boundsCopy,
		RecoveryCoords:              claimed.RecoveryCoords,
		ExpectedFlashbackPlanSHA256: claimed.ExpectedFlashbackPlanSHA256,
		SignalSeq:                   claimed.SignalSeq,
		ControlSignal:               claimed.ControlSignal,
	}

	// P1 #10: Attach BinlogServer archive bundle ONLY for flashback jobs (NEVER mysql_ghost).
	if (claimed.JobKind == model.DDLRunnerJobKindFlashbackPlan || claimed.JobKind == model.DDLRunnerJobKindFlashbackApply) &&
		len(claimed.BinlogServerConfigJSON) > 0 && string(claimed.BinlogServerConfigJSON) != "null" {
		var bs struct {
			BaseURL    string `json:"baseUrl"`
			TaskID     string `json:"taskId"`
			LookupHost string `json:"lookupHost"`
			LookupPort int    `json:"lookupPort"`
		}
		if json.Unmarshal(claimed.BinlogServerConfigJSON, &bs) == nil && strings.TrimSpace(bs.BaseURL) != "" {
			lookupHost := strings.TrimSpace(bs.LookupHost)
			if lookupHost == "" {
				lookupHost = strings.TrimSpace(claimed.TargetHost)
			}
			lookupPort := bs.LookupPort
			if lookupPort <= 0 {
				lookupPort = claimed.TargetPort
			}
			out.BinlogServer = &model.DDLRunnerBinlogServerBundle{
				BaseURL:    strings.TrimSpace(bs.BaseURL),
				TaskID:     strings.TrimSpace(bs.TaskID),
				LookupHost: lookupHost,
				LookupPort: lookupPort,
				AuthHeader: s.binlogServerAuthHeader,
				AuthToken:  s.binlogServerAuthToken,
			}
		}
	}
	if s.metrics != nil {
		s.metrics.RecordDDLRunnerClaim(claimed.JobKind, "claimed")
	}
	return out, nil
}

// RenewLease renews a leased runner execution, persists progress/status/throttle
// telemetry, and returns pending control signals and live freeze state.
func (s *DBDDLRunnerService) RenewLease(
	ctx context.Context,
	runner model.DBDDLRunner,
	execID uint64,
	req model.DDLRunnerLeaseRequest,
) (model.DDLRunnerLeaseResponse, error) {
	if execID == 0 || strings.TrimSpace(req.LeaseToken) == "" || req.AttemptEpoch == 0 {
		return model.DDLRunnerLeaseResponse{}, fmt.Errorf("%w: execution id, leaseToken, and attemptEpoch are required", ErrValidationFailed)
	}
	if req.Status != "" {
		switch req.Status {
		case model.SQLExecStatusRunning, model.SQLExecStatusAwaitingCutover, model.SQLExecStatusPaused:
		default:
			return model.DDLRunnerLeaseResponse{}, fmt.Errorf("%w: invalid lease status transition %q", ErrValidationFailed, req.Status)
		}
	}
	if req.ProgressPercent != nil && (*req.ProgressPercent < 0 || *req.ProgressPercent > 100) {
		return model.DDLRunnerLeaseResponse{}, fmt.Errorf("%w: progressPercent must be between 0 and 100", ErrValidationFailed)
	}
	req.ExternalJobRef = sanitizeRunnerShortASCII(req.ExternalJobRef, 128)
	return s.repo.RenewRunnerLeaseAndPoll(ctx, runner.ID, execID, req, s.leaseTTL)
}

// CompleteJob atomically settles a leased runner job under strict fencing.
func (s *DBDDLRunnerService) CompleteJob(
	ctx context.Context,
	runner model.DBDDLRunner,
	execID uint64,
	req model.DDLRunnerCompleteRequest,
) (model.DDLRunnerCompleteResponse, error) {
	if execID == 0 || strings.TrimSpace(req.LeaseToken) == "" || req.AttemptEpoch == 0 {
		return model.DDLRunnerCompleteResponse{}, fmt.Errorf("%w: execution id, leaseToken, and attemptEpoch are required", ErrValidationFailed)
	}
	switch req.Outcome {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusFailed, model.SQLExecStatusCancelled,
		model.SQLExecStatusUnknown, model.SQLExecStatusRolledBack:
	default:
		return model.DDLRunnerCompleteResponse{}, fmt.Errorf("%w: invalid completion outcome %q", ErrValidationFailed, req.Outcome)
	}
	req.ExternalJobRef = sanitizeRunnerShortASCII(req.ExternalJobRef, 128)
	req.ErrorCode = sanitizeRunnerShortASCII(req.ErrorCode, 64)
	req.ErrorSummary = sanitizeRunnerBoundedText(req.ErrorSummary, 1000)
	if req.FlashbackPlan != nil {
		// Recompute deterministic sanitized plan SHA-256 server-side so runner cannot spoof it.
		sanitized := sanitizeFlashbackPlanSummary(*req.FlashbackPlan)
		req.FlashbackPlan = &sanitized
	}
	if req.OrphanGuidance != nil {
		g := sanitizeOrphanGuidance(*req.OrphanGuidance)
		req.OrphanGuidance = &g
	}
	resp, err := s.repo.CompleteRunnerJobWithAudit(ctx, runner.ID, execID, req)
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	if s.metrics != nil {
		jobKind := resp.JobKind
		if jobKind == "" {
			jobKind = req.JobKind
		}
		if jobKind == "" {
			jobKind = model.DDLRunnerJobKindMySQLGhost
		}
		eng := resp.Engine
		if eng == "" {
			if jobKind == model.DDLRunnerJobKindPGRepack {
				eng = model.DBExecEnginePostgreSQL
			} else {
				eng = model.DBExecEngineMySQL
			}
		}
		mode := resp.ExecutionMode
		if mode == "" {
			switch jobKind {
			case model.DDLRunnerJobKindMySQLGhost:
				mode = model.SQLExecModeMySQLGhost
			case model.DDLRunnerJobKindPGRepack:
				mode = model.SQLExecModePGRepack
			}
		}
		switch jobKind {
		case model.DDLRunnerJobKindFlashbackPlan:
			// Read-only preview; does not complete an execution or rollback.
		case model.DDLRunnerJobKindFlashbackApply:
			switch resp.Status {
			case model.SQLExecStatusRolledBack:
				s.metrics.RecordSQLExecRollback(eng, "succeeded")
			case model.SQLExecStatusUnknown:
				s.metrics.RecordSQLExecRollback(eng, "unknown")
			default:
				s.metrics.RecordSQLExecRollback(eng, "failed")
			}
		default:
			if mode != "" {
				s.metrics.RecordSQLExecCompleted(eng, mode, resp.Status, resp.Duration)
			}
		}
	}
	return resp, nil
}

func generateDDLRunnerToken() (rawToken, tokenHash string, err error) {
	var buf [32]byte
	if _, err = rand.Read(buf[:]); err != nil {
		return "", "", err
	}
	rawToken = model.DDLRunnerTokenPrefix + hex.EncodeToString(buf[:])
	tokenHash = hashDDLRunnerToken(rawToken)
	return rawToken, tokenHash, nil
}

func hashDDLRunnerToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func sanitizeRunnerShortASCII(raw string, maxLen int) string {
	var b strings.Builder
	for i := 0; i < len(raw) && b.Len() < maxLen; i++ {
		c := raw[i]
		if c >= 0x20 && c <= 0x7e {
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}

func sanitizeRunnerBoundedText(raw string, maxLen int) string {
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 && r != '\n' && r != '\t' {
			continue
		}
		if r == 0x7f {
			continue
		}
		if b.Len() >= maxLen {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func sanitizeFlashbackPlanSummary(in model.SQLExecFlashbackPlanSummary) model.SQLExecFlashbackPlanSummary {
	artifactSHA := strings.ToLower(strings.TrimSpace(in.ArtifactSHA256))
	if !model.IsValidLowerHex64(artifactSHA) {
		artifactSHA = ""
	}
	gtids := make([]string, 0, len(in.CommittedGTIDs))
	for i, g := range in.CommittedGTIDs {
		if i >= 2048 {
			break
		}
		if clean := sanitizeRunnerShortASCII(g, 128); clean != "" {
			gtids = append(gtids, clean)
		}
	}
	out := model.SQLExecFlashbackPlanSummary{
		PlanVersion:       in.PlanVersion,
		ArtifactSHA256:    artifactSHA,
		DatabaseName:      sanitizeRunnerShortASCII(in.DatabaseName, 128),
		TableName:         sanitizeRunnerShortASCII(in.TableName, 128),
		CommittedGTIDs:    gtids,
		Transactions:      max(in.Transactions, 0),
		EstimatedRows:     max(in.EstimatedRows, 0),
		DMLCounts:         in.DMLCounts,
		ConflictMode:      sanitizeRunnerShortASCII(in.ConflictMode, 32),
		ConflictCount:     max(in.ConflictCount, 0),
		GuardedStatements: max(in.GuardedStatements, 0),
		WouldRefuse:       in.WouldRefuse,
		RefusalReason:     sanitizeRunnerShortASCII(in.RefusalReason, 64),
		SourceType:        sanitizeRunnerShortASCII(in.SourceType, 32),
		GeneratedAtUTC:    sanitizeRunnerShortASCII(in.GeneratedAtUTC, 64),
		Tables:            make([]model.SQLExecFlashbackPlanTable, 0, len(in.Tables)),
		Warnings:          make([]model.SQLExecFlashbackPlanWarning, 0, len(in.Warnings)),
	}
	if out.ConflictMode == "" {
		out.ConflictMode = "guard"
	}
	if out.SourceType != model.FlashbackSourceBinlogServer {
		out.SourceType = model.FlashbackSourceLiveBinlog
	}
	for i, tbl := range in.Tables {
		if i >= 64 {
			break
		}
		out.Tables = append(out.Tables, model.SQLExecFlashbackPlanTable{
			Table:  sanitizeRunnerShortASCII(tbl.Table, 256),
			Insert: max(tbl.Insert, 0),
			Update: max(tbl.Update, 0),
			Delete: max(tbl.Delete, 0),
		})
	}
	for i, w := range in.Warnings {
		if i >= 32 {
			break
		}
		out.Warnings = append(out.Warnings, model.SQLExecFlashbackPlanWarning{
			Code:    sanitizeRunnerShortASCII(w.Code, 64),
			Message: sanitizeRunnerBoundedText(w.Message, 256),
		})
	}
	out.PlanSHA256 = model.ComputeFlashbackPlanSHA256(out)
	return out
}

func sanitizeOrphanGuidance(in model.SQLExecOrphanTableGuidance) model.SQLExecOrphanTableGuidance {
	return model.SQLExecOrphanTableGuidance{
		GhostTable:     sanitizeRunnerShortASCII(in.GhostTable, 128),
		ChangelogTable: sanitizeRunnerShortASCII(in.ChangelogTable, 128),
		OldTable:       sanitizeRunnerShortASCII(in.OldTable, 128),
		InspectionHint: sanitizeRunnerBoundedText(in.InspectionHint, 512),
	}
}
