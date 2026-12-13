package dbdiag

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// PGCollector collects safe-by-construction diagnostics from PostgreSQL 14-17
// targets strictly without selecting pg_stat_activity.query or
// pg_stat_statements.query.
type PGCollector struct {
	openConn func(ctx context.Context, rawDSN string, policy DSNPolicy, pin *TargetPin, readOnly bool) (*pgx.Conn, error)
	now      func() time.Time
}

// NewPGCollector constructs a hardened PostgreSQL diagnostics collector.
func NewPGCollector() *PGCollector {
	return &PGCollector{
		openConn: openHardenedPGConn,
		now:      time.Now,
	}
}

// ProbeCredential opens one short-lived read-only PostgreSQL connection, checks
// role flags and non-catalog write privileges, and probes all PG panels.
func (c *PGCollector) ProbeCredential(
	ctx context.Context,
	rawDSN, credKind string,
	policy DSNPolicy,
) (ProbeResult, error) {
	conn, err := c.openConn(ctx, rawDSN, policy, nil, credKind == model.DBDiagCredKindDiagnosticRO)
	if err != nil {
		return ProbeResult{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	info, err := DetectPGServerInfo(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return ProbeResult{}, ErrTargetUnreachable
	}
	res, err := ProbePGCapabilities(ctx, conn, info, credKind)
	if err != nil || ctx.Err() != nil {
		return ProbeResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction && (res.Overprivileged || res.Indeterminate) {
		return res, ErrCredentialOverprivileged
	}
	return res, nil
}

// CollectOverview opens one host/port-pinned read-only PostgreSQL connection
// and gathers safe sessions/blocking tree, replication/slots, deadlocks, bloat
// & dual-denominator XID age, and queryid-only slow digests.
func (c *PGCollector) CollectOverview(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	thresholds model.DBDiagThresholds,
) (OverviewResult, error) {
	now := c.now().UTC()
	conn, err := c.openConn(ctx, rawDSN, policy, &pin, true)
	if err != nil {
		return OverviewResult{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	info, err := DetectPGServerInfo(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	privs, err := InspectPGPrivileges(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction {
		assessment := EvaluatePGPrivilegeAssessment(privs, model.DBDiagCredKindDiagnosticRO)
		if assessment.Overprivileged || assessment.Indeterminate {
			return OverviewResult{}, ErrCredentialOverprivileged
		}
	}
	hasStatsRole := privs.HasReadAllStats || privs.HasMonitor || privs.RolSuper

	locks, sessionsCap, err := CollectPGLocks(ctx, conn, hasStatsRole)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	replication, slotsCap, err := CollectPGReplication(ctx, conn, hasStatsRole)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	deadlocks, err := CollectPGDeadlocks(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	bloatXID, err := CollectPGBloatAndXID(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	slowDigests, err := CollectPGSlowDigests(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}

	caps := model.DBDiagCapabilities{
		Sessions:    sessionsCap,
		Locks:       locks.Status,
		Replication: replication.Status,
		Deadlocks:   deadlocks.Status,
		SlowDigests: slowDigests.Status,
		Galera:      model.DBDiagCapUnsupported,
		Slots:       slotsCap,
		Bloat:       bloatXID.Status,
	}

	status := EvaluateOverviewStatusFull(locks, replication, deadlocks, bloatXID, nil, thresholds)
	return OverviewResult{
		Server:        info,
		Status:        status,
		CapturedAt:    now,
		Capabilities:  caps,
		Locks:         locks,
		Replication:   replication,
		Deadlocks:     deadlocks,
		SlowDigests:   slowDigests,
		PGBloatAndXID: bloatXID,
	}, nil
}
