package dbdiag

import (
	"context"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// MultiEngineCollector dispatches read-only credential probes, overview
// collections (including optional BinlogServer & TiCDC HTTP integrations), and
// governed session remediation across MySQL/Percona/MariaDB, PostgreSQL 14-17,
// and TiDB v7.5+/v8.5+.
type MultiEngineCollector struct {
	mysql *MySQLCollector
	pg    *PGCollector
	tidb  *TiDBCollector
}

// NewMultiEngineCollector constructs the production multi-engine diagnostics
// collector and remediator.
func NewMultiEngineCollector() *MultiEngineCollector {
	return &MultiEngineCollector{
		mysql: NewMySQLCollector(),
		pg:    NewPGCollector(),
		tidb:  NewTiDBCollector(),
	}
}

// ProbeCredential probes a diagnostic_ro or remediation_kill credential for
// mysql, postgresql, or tidb.
func (m *MultiEngineCollector) ProbeCredential(
	ctx context.Context,
	engine, rawDSN, credKind string,
	policy DSNPolicy,
) (ProbeResult, error) {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBDiagEngineMySQL:
		return m.mysql.ProbeCredential(ctx, rawDSN, credKind, policy)
	case model.DBDiagEnginePostgreSQL:
		return m.pg.ProbeCredential(ctx, rawDSN, credKind, policy)
	case model.DBDiagEngineTiDB:
		return m.tidb.ProbeCredential(ctx, rawDSN, credKind, policy)
	default:
		return ProbeResult{}, ErrUnsupportedEngine
	}
}

// CollectOverview collects a live read-only diagnostics overview for mysql,
// postgresql, or tidb, enriching MySQL/MariaDB targets with optional
// BinlogServer status and TiDB targets with optional TiCDC lag.
func (m *MultiEngineCollector) CollectOverview(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	thresholds model.DBDiagThresholds,
	opts CollectOptions,
) (OverviewResult, error) {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBDiagEngineMySQL:
		res, err := m.mysql.CollectOverview(ctx, rawDSN, policy, pin, thresholds)
		if err != nil {
			return OverviewResult{}, err
		}
		if len(opts.BinlogServerConfig) > 0 {
			bs := CollectBinlogServerBackup(ctx, opts.BinlogServerConfig, pin, policy, opts.BinlogServerAuthToken, opts.BinlogServerAuthHeader)
			res.BinlogBackup = bs
			res.Capabilities.BinlogBackup = bs.Status
			res.Status = EvaluateOverviewStatusFull(res.Locks, res.Replication, res.Deadlocks, nil, bs, thresholds)
		}
		return res, nil
	case model.DBDiagEnginePostgreSQL:
		return m.pg.CollectOverview(ctx, rawDSN, policy, pin, thresholds)
	case model.DBDiagEngineTiDB:
		return m.tidb.CollectOverview(ctx, rawDSN, policy, pin, thresholds, opts)
	default:
		return OverviewResult{}, ErrUnsupportedEngine
	}
}

// ExecuteRemediation dispatches Phase 2 direct target signaling using a
// dedicated remediation_kill credential connection for mysql, postgresql, or tidb.
func (m *MultiEngineCollector) ExecuteRemediation(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	in RemediationInput,
) (RemediationOutcome, error) {
	switch strings.ToLower(strings.TrimSpace(in.Engine)) {
	case model.DBDiagEngineMySQL:
		return ExecuteMySQLRemediation(ctx, rawDSN, policy, pin, in)
	case model.DBDiagEnginePostgreSQL:
		return ExecutePGRemediation(ctx, rawDSN, policy, pin, in)
	case model.DBDiagEngineTiDB:
		return ExecuteTiDBRemediation(ctx, rawDSN, policy, pin, in)
	default:
		return RemediationOutcome{}, ErrUnsupportedEngine
	}
}
