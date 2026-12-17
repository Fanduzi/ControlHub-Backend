package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

// GetPGMaintenanceAdvisor executes strictly read-only PostgreSQL system-catalog
// queries (pg_stat_user_tables, pg_stat_user_indexes, pg_index, pg_class,
// pg_constraint) to report table bloat & autovacuum health, unused
// non-constraint/non-partition-leaf indexes, and sequential-scan hotspots.
//
// Enforces live AccessScope (404 out-of-scope), fail-closed production MFA
// (403 mfa_enrollment_required), PostgreSQL-only engine validation (400
// validation_failed on non-PostgreSQL engines), live CMDB endpoint drift
// refusal (409 db_diag_target_drift), bounded per-target concurrency, and
// whole-instance detail redaction for scoped non-admin operators.
func (s *DBDiagnosticsService) GetPGMaintenanceAdvisor(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
) (model.PGMaintenanceAdvisorResponse, error) {
	if resourceID == 0 {
		return model.PGMaintenanceAdvisorResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if s.keyring == nil {
		return model.PGMaintenanceAdvisorResponse{}, errors.New("credential vault keyring is not configured")
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.PGMaintenanceAdvisorResponse{}, err
	}
	if state == nil || state.OutOfScope || !state.Target.Enabled {
		return model.PGMaintenanceAdvisorResponse{}, ErrDBDiagTargetNotFound
	}

	// Enforce live require_mfa_for_production_access fail-closed (missing tier treated as production).
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.PGMaintenanceAdvisorResponse{}, err
	}

	// PostgreSQL-only advisor endpoint: reject MySQL/TiDB/other engines cleanly with 400 validation_failed.
	engine := strings.ToLower(strings.TrimSpace(state.Target.Engine))
	if engine != model.DBDiagEnginePostgreSQL {
		return model.PGMaintenanceAdvisorResponse{}, fmt.Errorf(
			"%w: postgresql maintenance advisor is only supported for postgresql diagnostic targets",
			ErrValidationFailed,
		)
	}

	// Live target binding re-verification on every advisor call.
	if state.Live.Archived ||
		state.Live.ResourceType != "database_instance" ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort {
		return model.PGMaintenanceAdvisorResponse{}, ErrDBDiagTargetDrift
	}

	collector := s.resolvePGMaintenanceAdvisorCollector()
	if collector == nil {
		return model.PGMaintenanceAdvisorResponse{}, ErrDBDiagTargetUnsupported
	}

	cred := state.DiagCred
	if cred.DSNCiphertext == "" {
		loaded, cErr := s.repo.GetCredentialByID(ctx, state.Target.DiagCredentialID)
		if cErr != nil {
			return model.PGMaintenanceAdvisorResponse{}, cErr
		}
		cred = *loaded
	}
	dsn, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(cred.CredentialKind, cred.SecretRef), cred.DSNCiphertext)
	if err != nil {
		return model.PGMaintenanceAdvisorResponse{}, errors.New("failed to decrypt diagnostic credential")
	}

	release, err := s.acquireTargetSlot(resourceID)
	if err != nil {
		return model.PGMaintenanceAdvisorResponse{}, err
	}
	defer release()

	isProdTarget := tier == "" || strings.EqualFold(tier, model.EnvironmentTierProduction) || s.cfg.IsProduction
	timeout := dbDiagNonProdTimeout
	if isProdTarget {
		timeout = dbDiagProdTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pin := dbdiag.TargetPin{
		Host: state.Live.ProfileHost,
		Port: state.Live.ProfilePort,
	}
	policy := s.dsnPolicy(timeout)
	policy.IsProduction = isProdTarget

	raw, collectErr := collector.CollectPGMaintenanceAdvisor(probeCtx, dsn, policy, pin)
	if collectErr != nil {
		if errors.Is(collectErr, dbdiag.ErrDSNHostPortMismatch) {
			return model.PGMaintenanceAdvisorResponse{}, ErrDBDiagTargetDrift
		}
		if errors.Is(collectErr, dbdiag.ErrUnsupportedEngine) {
			return model.PGMaintenanceAdvisorResponse{}, ErrDBDiagTargetUnsupported
		}
		if errors.Is(collectErr, dbdiag.ErrCredentialOverprivileged) {
			return model.PGMaintenanceAdvisorResponse{}, ErrDBDiagCredentialOverprivileged
		}
		if errors.Is(collectErr, dbdiag.ErrDSNInvalid) ||
			errors.Is(collectErr, dbdiag.ErrDSNTargetBlocked) ||
			errors.Is(collectErr, dbdiag.ErrDSNTLSRequired) {
			return model.PGMaintenanceAdvisorResponse{}, mapDSNValidationError(collectErr)
		}
		return model.PGMaintenanceAdvisorResponse{}, ErrDBDiagUnreachable
	}

	if raw.CollectedAt.IsZero() {
		raw.CollectedAt = s.clock.Now().UTC()
	}

	resp := dbdiag.EvaluatePGMaintenanceAdvisor(state.Target.ResourceID, state.Live.ResourceName, raw)

	// Whole-instance catalog detail protection matching GetOverview / GetSlowQueriesTop:
	// scoped non-admin operators receive summary counts while instance-wide table,
	// index, freeze-age table, and idle-in-transaction session details are redacted.
	if !canViewWholeInstanceSessionDetail(actor) {
		resp.DetailRedactedByScope = true
		resp.Tables = []model.PGTableMaintenanceItem{}
		resp.UnusedIndexes = []model.PGUnusedIndexItem{}
		resp.SeqScanHotspots = []model.PGSeqScanHotspotItem{}
		if resp.XIDHealth != nil {
			cp := *resp.XIDHealth
			cp.TopFreezeAgeTables = []model.DBDiagPGFreezeAgeTableItem{}
			resp.XIDHealth = &cp
		}
		if resp.IdleInTxSummary != nil {
			cp := *resp.IdleInTxSummary
			cp.Sessions = []model.PGIdleInTxSessionItem{}
			resp.IdleInTxSummary = &cp
		}
		return resp, nil
	}

	// Optionally attach fresh observationHandle on actionable idle-in-transaction
	// sessions so operators permitted to run controlled pg_terminate_backend can
	// hand off directly into the existing remediation modal with exact identity.
	if resp.IdleInTxSummary != nil &&
		len(resp.IdleInTxSummary.Sessions) > 0 &&
		state.Target.RemediationCredentialID != nil &&
		canExecuteSoftRemediation(actor) &&
		canExecuteHardRemediation(actor) &&
		s.cfg.AllowHardTerminate {
		now := s.clock.Now().UTC()
		sessions := make([]model.PGIdleInTxSessionItem, len(resp.IdleInTxSummary.Sessions))
		copy(sessions, resp.IdleInTxSummary.Sessions)
		for i := range sessions {
			if sessions[i].PID <= 0 {
				continue
			}
			if strings.TrimSpace(sessions[i].BackendStart) == "" ||
				sessions[i].BackendStartTime == nil ||
				sessions[i].BackendStartTime.IsZero() {
				continue
			}
			bt := strings.TrimSpace(sessions[i].BackendType)
			if bt != "" && !strings.EqualFold(bt, "client backend") {
				continue
			}
			if bt == "" {
				bt = "client backend"
			}
			dbSess := model.DBDiagSessionItem{
				SessionID:    strconv.FormatInt(int64(sessions[i].PID), 10),
				DBUser:       sessions[i].Usename,
				State:        sessions[i].State,
				Actionable:   true,
				DatID:        sessions[i].DatID,
				UseSysID:     sessions[i].UseSysID,
				BackendType:  &bt,
				BackendStart: sessions[i].BackendStartTime,
				XactStart:    sessions[i].XactStart,
				QueryStart:   sessions[i].QueryStart,
			}
			if handle, hErr := sealObservationHandle(ctx, s.keyring, actor.ID, state.Target, model.DBDiagFlavorPostgreSQL, dbSess, now); hErr == nil && handle != "" {
				hCopy := handle
				sessions[i].ObservationHandle = &hCopy
			}
		}
		cp := *resp.IdleInTxSummary
		cp.Sessions = sessions
		resp.IdleInTxSummary = &cp
	}
	return resp, nil
}

func (s *DBDiagnosticsService) resolvePGMaintenanceAdvisorCollector() DBPGMaintenanceAdvisorCollector {
	if s.pgAdvisorCollector != nil {
		return s.pgAdvisorCollector
	}
	if col, ok := s.collector.(DBPGMaintenanceAdvisorCollector); ok {
		return col
	}
	return nil
}
