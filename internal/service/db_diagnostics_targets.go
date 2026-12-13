package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

const dbDiagMeasuredAtLayout = "2006-01-02T15:04:05.000000Z"

// FormatDBDiagMeasuredAt encodes a measurement timestamp in fixed-width
// 27-character UTC microsecond RFC3339 format so lexicographical SQL and Go
// ordering strictly match chronological order.
func FormatDBDiagMeasuredAt(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(dbDiagMeasuredAtLayout)
}

// ListTargets returns all configured database diagnostic targets for global admins.
func (s *DBDiagnosticsService) ListTargets(ctx context.Context, actor AuthenticatedUser) (model.DBDiagTargetListResponse, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDiagTargetListResponse{}, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListTargets(ctx)
	if err != nil {
		return model.DBDiagTargetListResponse{}, err
	}
	if items == nil {
		items = []model.DBDiagTarget{}
	}
	return model.DBDiagTargetListResponse{Items: items}, nil
}

// CreateTarget binds an active CMDB database_instance CI to an isolated
// diagnostic credential, pinning its live profile (host, port) and verifying
// exact DSN host/port equality before committing.
func (s *DBDiagnosticsService) CreateTarget(ctx context.Context, actor AuthenticatedUser, req model.DBDiagTargetCreateRequest) (model.DBDiagTarget, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDiagTarget{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.DBDiagTarget{}, errors.New("credential vault keyring is not configured")
	}
	if req.ResourceID == 0 || req.DiagCredentialID == 0 {
		return model.DBDiagTarget{}, fmt.Errorf("%w: resourceId and diagCredentialId are required", ErrValidationFailed)
	}
	engine, err := model.ValidateDBDiagEngine(req.Engine)
	if err != nil {
		return model.DBDiagTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	live, err := s.validateActiveDBResource(ctx, req.ResourceID)
	if err != nil {
		return model.DBDiagTarget{}, err
	}
	if err := s.verifyTargetCredentials(ctx, engine, req.DiagCredentialID, req.RemediationCredentialID, live.ProfileHost, live.ProfilePort); err != nil {
		return model.DBDiagTarget{}, err
	}

	replicas, err := s.validateReplicaResourceIDs(ctx, req.ResourceID, req.MonitoredReplicaResourceIDs)
	if err != nil {
		return model.DBDiagTarget{}, err
	}
	ticdcCfg, err := dbdiag.ValidateAndCanonicalizeTiCDCConfig(req.TiCDCConfig, s.dsnPolicy(dbDiagProdTimeout))
	if err != nil {
		return model.DBDiagTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	binlogCfg, err := dbdiag.ValidateAndCanonicalizeBinlogServerConfig(req.BinlogServerConfig, s.dsnPolicy(dbDiagProdTimeout))
	if err != nil {
		return model.DBDiagTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	thresholds := model.DefaultDBDiagThresholds()
	if req.ThresholdsSet || req.Thresholds != nil {
		if req.Thresholds == nil {
			return model.DBDiagTarget{}, fmt.Errorf("%w: thresholds must be an object containing all required fields", ErrValidationFailed)
		}
		parsed, tErr := req.Thresholds.ToThresholds()
		if tErr != nil {
			return model.DBDiagTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, tErr)
		}
		thresholds = parsed
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	rec := model.DBDiagTarget{
		ResourceID:                  req.ResourceID,
		Engine:                      engine,
		BoundHost:                   live.ProfileHost,
		BoundPort:                   live.ProfilePort,
		DiagCredentialID:            req.DiagCredentialID,
		RemediationCredentialID:     req.RemediationCredentialID,
		MonitoredReplicaResourceIDs: replicas,
		TiCDCConfig:                 ticdcCfg,
		BinlogServerConfig:          binlogCfg,
		Thresholds:                  thresholds,
		AutoIncidentEnabled:         req.AutoIncidentEnabled,
		Enabled:                     enabled,
		CreatedByUserID:             actor.ID,
	}
	return s.repo.CreateTargetWithAudit(ctx, actor.ID, rec, s.clock.Now().UTC())
}

// UpdateTarget mutates a diagnostic target binding, incrementing
// targetGeneration whenever endpoint pinning or diagnostic credential identity
// changes so historical snapshots stay isolated across rebinds.
func (s *DBDiagnosticsService) UpdateTarget(ctx context.Context, actor AuthenticatedUser, id uint64, req model.DBDiagTargetUpdateRequest) (model.DBDiagTarget, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDiagTarget{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.DBDiagTarget{}, errors.New("credential vault keyring is not configured")
	}
	if id == 0 {
		return model.DBDiagTarget{}, fmt.Errorf("%w: target id must be positive", ErrValidationFailed)
	}
	cur, err := s.repo.GetTargetByID(ctx, id)
	if err != nil {
		return model.DBDiagTarget{}, err
	}
	if req.ExpectedVersion != nil && cur.Version != *req.ExpectedVersion {
		return model.DBDiagTarget{}, ErrDBDiagTargetConflict
	}
	live, err := s.validateActiveDBResource(ctx, cur.ResourceID)
	if err != nil {
		return model.DBDiagTarget{}, err
	}

	next := *cur
	endpointDrifted := !strings.EqualFold(live.ProfileHost, cur.BoundHost) || live.ProfilePort != cur.BoundPort
	if endpointDrifted && !req.RebindEndpoint {
		return model.DBDiagTarget{}, ErrDBDiagTargetDrift
	}
	bumpGeneration := false
	if req.RebindEndpoint && endpointDrifted {
		next.BoundHost = live.ProfileHost
		next.BoundPort = live.ProfilePort
		bumpGeneration = true
	}
	if req.DiagCredentialID != nil {
		if *req.DiagCredentialID == 0 {
			return model.DBDiagTarget{}, fmt.Errorf("%w: diagCredentialId must be positive", ErrValidationFailed)
		}
		if *req.DiagCredentialID != cur.DiagCredentialID {
			next.DiagCredentialID = *req.DiagCredentialID
			bumpGeneration = true
		}
	}
	if req.ClearRemediationCredential {
		next.RemediationCredentialID = nil
	} else if req.RemediationCredentialID != nil {
		if *req.RemediationCredentialID == 0 {
			return model.DBDiagTarget{}, fmt.Errorf("%w: remediationCredentialId must be positive", ErrValidationFailed)
		}
		v := *req.RemediationCredentialID
		next.RemediationCredentialID = &v
	}

	if err := s.verifyTargetCredentials(ctx, next.Engine, next.DiagCredentialID, next.RemediationCredentialID, next.BoundHost, next.BoundPort); err != nil {
		return model.DBDiagTarget{}, err
	}

	if req.MonitoredReplicaResourceIDsSet {
		replicas, rErr := s.validateReplicaResourceIDs(ctx, next.ResourceID, req.MonitoredReplicaResourceIDs)
		if rErr != nil {
			return model.DBDiagTarget{}, rErr
		}
		next.MonitoredReplicaResourceIDs = replicas
	}
	if req.TiCDCConfigSet {
		cfg, cErr := dbdiag.ValidateAndCanonicalizeTiCDCConfig(req.TiCDCConfig, s.dsnPolicy(dbDiagProdTimeout))
		if cErr != nil {
			return model.DBDiagTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, cErr)
		}
		next.TiCDCConfig = cfg
	}
	if req.BinlogServerConfigSet {
		cfg, cErr := dbdiag.ValidateAndCanonicalizeBinlogServerConfig(req.BinlogServerConfig, s.dsnPolicy(dbDiagProdTimeout))
		if cErr != nil {
			return model.DBDiagTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, cErr)
		}
		next.BinlogServerConfig = cfg
	}
	if req.ThresholdsSet || req.Thresholds != nil {
		if req.Thresholds == nil {
			return model.DBDiagTarget{}, fmt.Errorf("%w: thresholds must be an object containing all required fields", ErrValidationFailed)
		}
		parsed, tErr := req.Thresholds.ToThresholds()
		if tErr != nil {
			return model.DBDiagTarget{}, fmt.Errorf("%w: %v", ErrValidationFailed, tErr)
		}
		next.Thresholds = parsed
	}
	if req.AutoIncidentEnabled != nil {
		next.AutoIncidentEnabled = *req.AutoIncidentEnabled
	}
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}

	return s.repo.UpdateTargetWithAudit(ctx, actor.ID, next, bumpGeneration, cur.Version, req.ExpectedVersion, s.clock.Now().UTC())
}

// DeleteTarget removes a diagnostic target binding with audit.
func (s *DBDiagnosticsService) DeleteTarget(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if !isGlobalAdminUser(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: target id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteTargetWithAudit(ctx, actor.ID, id)
}

func (s *DBDiagnosticsService) validateActiveDBResource(ctx context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error) {
	live, err := s.repo.GetLiveResourceInfo(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if live == nil {
		return nil, ErrResourceNotFound
	}
	if live.Archived {
		return nil, ErrResourceArchived
	}
	if live.ResourceType != "database_instance" {
		return nil, fmt.Errorf("%w: resource must have type database_instance", ErrDBDiagTargetUnsupported)
	}
	if strings.TrimSpace(live.ProfileHost) == "" || live.ProfilePort < 1 || live.ProfilePort > 65535 {
		return nil, fmt.Errorf("%w: database_instance profile requires valid host and port", ErrValidationFailed)
	}
	return live, nil
}

func (s *DBDiagnosticsService) verifyTargetCredentials(
	ctx context.Context,
	engine string,
	diagCredID uint64,
	remCredID *uint64,
	host string,
	port int,
) error {
	diagCred, err := s.repo.GetCredentialByID(ctx, diagCredID)
	if err != nil {
		return err
	}
	if diagCred.Engine != engine {
		return fmt.Errorf("%w: diagCredentialId engine does not match target engine", ErrValidationFailed)
	}
	if diagCred.CredentialKind != model.DBDiagCredKindDiagnosticRO {
		return fmt.Errorf("%w: diagCredentialId must have credentialKind diagnostic_ro", ErrValidationFailed)
	}
	diagDSN, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(diagCred.CredentialKind, diagCred.SecretRef), diagCred.DSNCiphertext)
	if err != nil {
		return errors.New("failed to decrypt diagnostic credential")
	}
	pin := &dbdiag.TargetPin{Host: host, Port: port}
	if err := dbdiag.ValidateDiagnosticDSN(engine, diagDSN, s.dsnPolicy(dbDiagProdTimeout), pin); err != nil {
		if errors.Is(err, dbdiag.ErrDSNHostPortMismatch) {
			return ErrDBDiagTargetDrift
		}
		return mapDSNValidationError(err)
	}

	if remCredID != nil {
		remCred, err := s.repo.GetCredentialByID(ctx, *remCredID)
		if err != nil {
			return err
		}
		if remCred.Engine != engine {
			return fmt.Errorf("%w: remediationCredentialId engine does not match target engine", ErrValidationFailed)
		}
		if remCred.CredentialKind != model.DBDiagCredKindRemediationKill {
			return fmt.Errorf("%w: remediationCredentialId must have credentialKind remediation_kill", ErrValidationFailed)
		}
		remDSN, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(remCred.CredentialKind, remCred.SecretRef), remCred.DSNCiphertext)
		if err != nil {
			return errors.New("failed to decrypt remediation credential")
		}
		if err := dbdiag.ValidateDiagnosticDSN(engine, remDSN, s.dsnPolicy(dbDiagProdTimeout), pin); err != nil {
			if errors.Is(err, dbdiag.ErrDSNHostPortMismatch) {
				return ErrDBDiagTargetDrift
			}
			return mapDSNValidationError(err)
		}
	}
	return nil
}

func (s *DBDiagnosticsService) validateReplicaResourceIDs(ctx context.Context, primaryID uint64, ids []uint64) ([]uint64, error) {
	if len(ids) == 0 {
		return []uint64{}, nil
	}
	if len(ids) > model.MaxDBDiagReplicaIDs {
		return nil, fmt.Errorf("%w: monitoredReplicaResourceIds exceeds max %d", ErrValidationFailed, model.MaxDBDiagReplicaIDs)
	}
	seen := make(map[uint64]struct{}, len(ids))
	out := make([]uint64, 0, len(ids))
	for _, rid := range ids {
		if rid == 0 || rid == primaryID {
			return nil, fmt.Errorf("%w: monitoredReplicaResourceIds must contain distinct positive database_instance IDs different from resourceId", ErrValidationFailed)
		}
		if _, dup := seen[rid]; dup {
			continue
		}
		seen[rid] = struct{}{}
		if _, err := s.validateActiveDBResource(ctx, rid); err != nil {
			return nil, err
		}
		out = append(out, rid)
	}
	return out, nil
}

type safeSnapshotSummary struct {
	Status               string                   `json:"status"`
	ReplicationRole      string                   `json:"replicationRole"`
	ChannelCount         int                      `json:"channelCount"`
	RootBlockerCount     *uint64                  `json:"rootBlockerCount,omitempty"`
	DeadlockTotal        *uint64                  `json:"deadlockTotal,omitempty"`
	DeadlockMeasuredAt   string                   `json:"deadlockMeasuredAt,omitempty"`
	DeadlockStatsResetAt string                   `json:"deadlockStatsResetAt,omitempty"`
	GaleraActive         bool                     `json:"galeraActive"`
	Capabilities         model.DBDiagCapabilities `json:"capabilities"`
}

func buildSafeSnapshotSummaryJSON(ov dbdiag.OverviewResult) string {
	var measuredAtStr, statsResetStr string
	if ov.Deadlocks.TotalCount != nil {
		if ov.Deadlocks.MeasuredAt != nil && !ov.Deadlocks.MeasuredAt.IsZero() {
			measuredAtStr = FormatDBDiagMeasuredAt(*ov.Deadlocks.MeasuredAt)
		} else if !ov.CapturedAt.IsZero() {
			measuredAtStr = FormatDBDiagMeasuredAt(ov.CapturedAt)
		}
	}
	if ov.Deadlocks.StatsResetAt != nil && !ov.Deadlocks.StatsResetAt.IsZero() {
		statsResetStr = FormatDBDiagMeasuredAt(*ov.Deadlocks.StatsResetAt)
	}
	s := safeSnapshotSummary{
		Status:               ov.Status,
		ReplicationRole:      ov.Replication.Role,
		ChannelCount:         len(ov.Replication.Channels),
		RootBlockerCount:     ov.Locks.RootBlockerCount,
		DeadlockTotal:        ov.Deadlocks.TotalCount,
		DeadlockMeasuredAt:   measuredAtStr,
		DeadlockStatsResetAt: statsResetStr,
		GaleraActive:         ov.Server.GaleraActive,
		Capabilities:         ov.Capabilities,
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return `{"status":"unknown"}`
	}
	return string(raw)
}

// ExtractDeadlockMeasurementFromSummary parses the sanitized deadlockTotal and
// fixed-width UTC deadlockMeasuredAt stored inside db_diagnostic_snapshots.summary_json.
func ExtractDeadlockMeasurementFromSummary(raw json.RawMessage) (uint64, string, bool) {
	if len(raw) == 0 {
		return 0, "", false
	}
	var s safeSnapshotSummary
	if err := json.Unmarshal(raw, &s); err != nil || s.DeadlockTotal == nil || s.DeadlockMeasuredAt == "" {
		return 0, "", false
	}
	return *s.DeadlockTotal, s.DeadlockMeasuredAt, true
}

// ExtractDeadlockStatsResetAtFromSummary parses the optional PostgreSQL
// stats_reset timestamp recorded inside db_diagnostic_snapshots.summary_json.
func ExtractDeadlockStatsResetAtFromSummary(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s safeSnapshotSummary
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s.DeadlockStatsResetAt
}

// ExtractDeadlockTotalFromSummary parses the sanitized deadlockTotal field
// stored inside db_diagnostic_snapshots.summary_json.
func ExtractDeadlockTotalFromSummary(raw json.RawMessage) (uint64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var s safeSnapshotSummary
	if err := json.Unmarshal(raw, &s); err != nil || s.DeadlockTotal == nil {
		return 0, false
	}
	return *s.DeadlockTotal, true
}
